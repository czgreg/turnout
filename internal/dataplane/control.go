// Package dataplane manages the proxy data-plane process (mihomo). The
// Controller exposes a small surface — health probe via clash-api, reload
// via clash-api PUT /configs (or systemctl restart as fallback) — used by
// the API package and the subscription scheduler. Engine-agnostic by
// design: future backends (e.g. sing-box, xray) would slot in here, but
// as of 2026-06 mihomo is the only one.
//
// History: this code lived under internal/singbox/ when sing-box was the
// default engine. After the mihomo cutover the sing-box renderer was
// deleted; the controller is engine-neutral and was renamed to
// internal/dataplane/ to reflect that.
package dataplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

// errConfigRejected marks an HTTP 4xx from clash-api: the data plane is up
// and answered, and it refused the config. Restarting it would re-read the
// same file and fail the same way (turnout-mihomo's ExecStartPre runs
// `mihomo -t` on it), so this must never reach the systemctl fallback.
var errConfigRejected = errors.New("data plane rejected the config")

// Loopback HTTP-proxy ports the renderer always emits for turnout-gateway's
// own outbound use:
//
//   - TurnoutInternalProxyPort: rulesets.Manager / subscribe / etc. dial
//     through this so .srs / domain-list fetches transit the airport
//     (raw.githubusercontent and friends are GFW-blocked from inside CN).
//     Behind mihomo's "out" selector → default-pool by default.
//
//   - TurnoutEgressProbePort: pinned to the "out" selector with no rule
//     lookup. Only for measuring the pool's public exit: the internal
//     proxy runs the echo host through the rules, and a non-whitelisted
//     host there goes DIRECT.
//
// TurnoutInternalProxyURL is the http:// URL form, ready to pass to
// http.Transport.Proxy or to turnouthttp.NewClient.
const (
	TurnoutInternalProxyPort = 11080
	TurnoutInternalProxyURL  = "http://127.0.0.1:11080"
	TurnoutEgressProbePort   = 11082
	TurnoutEgressProbeURL    = "http://127.0.0.1:11082"
)

// Controller manages the proxy data-plane process (mihomo). Reload
// hot-reloads via clash-api PUT /configs?force=true (in-process — no
// process restart, so the listeners stay bound and turnout-gateway's own API
// client / in-flight ssh sessions survive).
//
// It does NOT preserve users' established proxied connections. This
// comment claimed it did until 2026-08-12; the claim was wrong and had
// two independent measurements against it:
//   - a reload during a stress run reset the workers' in-flight
//     connections, showing up as a 23.3% ERR spike for that tier
//     (memory/stress-baseline-2026-06-07.md)
//   - each reload rebuilds the LoadBalance consistent-hash ring, which
//     breaks long-lived flows — the ChatGPT SSE stalls that motivated
//     the Plan-A time-scale split
//     (memory/nodescorer-time-scale-split.md)
//
// Treat every reload as user-visible: that is precisely why the scorer
// throttles it (hot_reload_min_interval) and why pool churn is a cost
// to be minimized rather than a free correction.
//
// Falls back to `systemctl restart` only when clash-api is unreachable —
// that path additionally drops the listeners, and on at least one node
// (89, 2026-06-07) leaked out to the host SSH session via turnout-nft's
// PartOf=turnout-mihomo restart chain re-running iproute.sh.
type Controller struct {
	api    config.ClashAPIConfig
	client *http.Client
	// SystemdUnit is the systemd service name to restart on Reload.
	// Defaults to "turnout-mihomo.service".
	SystemdUnit string

	// OnReload, when non-nil, runs after a successful reload (hot reload or
	// systemctl fallback). Set by main to re-warm state the reload clears:
	// mihomo recreates its DNS resolver on every ApplyConfig, so the cache
	// is empty afterwards. Called synchronously; hooks are expected to
	// return quickly (dnspreload.Preloader.Warm spawns its own goroutine).
	OnReload func()
}

func NewController(api config.ClashAPIConfig) *Controller {
	return &Controller{
		api:         api,
		client:      &http.Client{Timeout: 10 * time.Second},
		SystemdUnit: "turnout-mihomo.service",
	}
}

// Reload tells the data-plane to re-read its config file at configPath.
// Tries clash-api PUT /configs?force=true first (in-process, no
// connection churn). Falls back to systemctl restart if the API is
// unreachable (cold-boot, mid-restart, etc.). configPath="" forces the
// systemctl path — used when the caller doesn't have a renderer handy.
func (c *Controller) Reload(ctx context.Context, configPath string) error {
	if configPath != "" && c.api.ExternalController != "" {
		err := c.hotReload(ctx, configPath)
		if err == nil {
			c.notifyReload()
			return nil
		}
		// 4xx = the engine is reachable and rejected the config. A restart
		// cannot help: it re-reads the same file, and ExecStartPre's
		// `mihomo -t` keeps the unit down. Keep serving the config already
		// in memory and report the error instead.
		if errors.Is(err, errConfigRejected) {
			slog.Error("dataplane: config rejected — keeping the running config",
				"err", err, "path", configPath)
			return err
		}
		slog.Warn("dataplane: clash-api hot-reload failed, falling back to systemctl restart",
			"err", err, "path", configPath)
	}
	// The fallback deliberately does NOT inherit ctx. A cancelled context
	// disables hot-reload and its own fallback simultaneously, so the single
	// recovery path is dead precisely when it is needed — exec.CommandContext
	// on an already-cancelled ctx fails before systemctl is even spawned, and
	// the engine silently stays on its previous config while the new one sits
	// on disk. Verified 2026-09-24: two "falling back to systemctl restart"
	// warnings, turnout-mihomo NRestarts=0 and 23 days of uptime.
	//
	// No timeout wrapper either: systemd self-bounds this. turnout-mihomo has
	// TimeoutStartUSec=1min30s plus an ExecStartPre config check, so a
	// legitimate restart can exceed any short cap we would pick here.
	cmd := exec.Command("systemctl", "restart", c.SystemdUnit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart %s: %w: %s", c.SystemdUnit, err, string(out))
	}
	// Logged because the warning above plus silence is indistinguishable in
	// the journal from the warning above plus a fallback that never ran.
	slog.Info("dataplane: restarted via systemctl fallback", "unit", c.SystemdUnit)
	c.notifyReload()
	return nil
}

// notifyReload invokes the reload hook, if any. A restart drops more state
// than a hot reload (listeners, DNS, connection pools), so the hook is at
// least as relevant on this path.
func (c *Controller) notifyReload() {
	if c.OnReload != nil {
		c.OnReload()
	}
}

// Apply never restarts the engine on an ambiguous write. The publisher must
// read the applied generation back before committing its state.
func (c *Controller) Apply(ctx context.Context, path string) error {
	if err := c.hotReload(ctx, path); err != nil {
		return err
	}
	c.notifyReload()
	return nil
}

func (c *Controller) hotReload(ctx context.Context, configPath string) error {
	body, _ := json.Marshal(map[string]string{"path": configPath})
	url := "http://" + c.api.ExternalController + "/configs?force=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.api.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.api.Secret)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		// 4xx is a verdict on the config, not a broken engine: classify it
		// so Reload does not turn a rejected render into a restart loop.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return fmt.Errorf("%w: status %d: %s", errConfigRejected, resp.StatusCode, b)
		}
		return fmt.Errorf("clash-api PUT /configs status %d: %s", resp.StatusCode, b)
	}
	return nil
}

// Health pings the data plane's clash API; useful for early failure
// detection. Surfaces as `engine_ok` in /api/status.
func (c *Controller) Health(ctx context.Context) error {
	url := fmt.Sprintf("http://%s/version", c.api.ExternalController)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if c.api.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.api.Secret)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("clash api status %d", resp.StatusCode)
	}
	return nil
}
