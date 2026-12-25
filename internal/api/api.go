package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/apitls"
	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/configstore"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/nodeinfo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
	"github.com/turnout-gateway/turnout-gateway/internal/rulesets"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"github.com/turnout-gateway/turnout-gateway/internal/takeover"
	"github.com/turnout-gateway/turnout-gateway/internal/watchdog"
	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

type Deps struct {
	Subscribe  *subscribe.Manager
	Scheduler  *subscribe.Scheduler
	Renderer   Renderer
	Controller *dataplane.Controller
	Cfg        *config.Config
	Store      *configstore.Store
	NodeInfo   *nodeinfo.Reporter
	RuleSets   *rulesets.Manager
	// NodeScorer is non-nil only when NodeQualify.Enabled=true (the
	// default under mihomo). Powers /api/nodes/health and the pool-
	// summary fields in /api/status.
	NodeScorer *nodescorer.Scorer
	// Notifier carries operator-facing alerts (Lark webhook + local
	// JSONL log). Always non-nil — even when notifications.enabled=false,
	// API handlers can read status / recent log entries.
	Notifier *notify.Notifier
	// Asserter backs /healthz with real data-path assertions. Nil when
	// gateway.yaml declares no TPROXY data path (client_subnet empty or
	// tproxy_port 0), in which case /healthz reports liveness only and
	// says so, rather than claiming a path it never checked.
	Asserter *dataplane.Asserter
	// Watchdog is the bypass-role health reporter that drives the firewall's
	// IP-Link signal. Nil when disabled or when watchdog.liveness_ip is
	// unset — /api/watchdog/status then says so explicitly rather than
	// returning a null the console has to interpret.
	Watchdog *watchdog.Watchdog
	// TLS serves the control plane's certificate. Nil only when
	// api.tls.enabled=false, which config.Load allows solely for a
	// loopback api.listen; everywhere else the port speaks HTTPS and
	// plaintext requests are redirected or refused (see tlsmux.go).
	TLS *apitls.Manager
	// Auth holds the bearer token and the setup state (auth.go). Required:
	// a nil Auth fails every /api/* request closed rather than open.
	Auth *Auth
	// XBorder runs the cross-border access log. Nil only in tests that do
	// not exercise /api/xborder-log, which then answers 503.
	XBorder *xborder.Manager
	// XBorderDir is the directory of the always-on local xborder records
	// that /api/observability/user reads. Empty falls back to XBorder's
	// LocalDir (and to no data when that is also empty).
	XBorderDir string
}

// Renderer is the interface internal/mihomo.Renderer satisfies. Kept as
// an interface (rather than collapsing to *mihomo.Renderer directly) so
// API handlers stay decoupled from the rendering package — and so a
// future second engine can slot in without touching every call site.
type Renderer interface {
	// Path returns the on-disk path the next Write produces.
	Path() string
	// Write renders a complete engine config from the given outbounds and
	// writes it to disk. Returns the rendered bytes for inspection.
	Write(outbounds []subscribe.Outbound) ([]byte, error)
	// RenderOnly renders the config and returns the bytes WITHOUT writing to
	// disk. Used by --validate to avoid touching the live production config.
	RenderOnly(outbounds []subscribe.Outbound) ([]byte, error)
	// SetSubscriptions replaces the captured subscription order in place.
	// Used by API handlers that mutate cfg and need a re-render.
	SetSubscriptions(subs []config.SubscriptionEntry)
	// SetWhitelist re-seats the renderer's snapshot of route mode + WL.
	// The renderer holds cfg by value, so the live cfg pointer's
	// mutations don't propagate automatically. Handlers that mutate the
	// whitelist must call this before triggering a re-render — otherwise
	// rendered config is stale (rule-providers / rules drop new tags).
	SetWhitelist(mode string, wl config.WhitelistConfig)
	// SetFakeIPSkip re-seats the DNS intranet skip-suffix list.
	// Synced on every PUT /api/whitelist so the renderer emits the updated
	// nameserver-policy without a separate config reload.
	SetFakeIPSkip(suffixes []string)
	// SetAdBlock re-seats the ad-blocking switch. Synced on every
	// PUT /api/ad-block before the re-render.
	SetAdBlock(enabled bool)
	// SetAdultBlock re-seats the adult-content switch and its exemption
	// list. Synced on every PUT /api/adult-block before the re-render.
	SetAdultBlock(enabled bool, allow []string)
	// SetNode re-seats the node role info (client_subnet, ingress address,
	// egress iface). Synced on every PUT /api/node/network so per-terminal
	// fb-<ip> groups follow the new subnet instead of the one captured at
	// construction.
	SetNode(n config.NodeConfig)
	// AssignmentForIP returns the HRW-ordered routing members assigned to
	// one terminal IP. ([primary, secondary, ...], true) when the IP is
	// inside the configured client_subnet AND the routing pool is non-empty,
	// (nil, false) otherwise. Used by /api/pool/terminal.
	AssignmentForIP(ip string, outbounds []subscribe.Outbound) ([]string, bool)
	// PoolAssignmentForIP returns the same HRW ordering for a named class
	// pool (e.g. ai-pool). (nil, false) when the pool has no rendered
	// members or the IP is outside client_subnet. Used by
	// /api/pool/terminal to report per-class egresses.
	PoolAssignmentForIP(ip, pool string, outbounds []subscribe.Outbound) ([]string, bool)

	// ClassMembers / ClassCandidates expose one class's rendered members and
	// its wider candidate set. Members carry traffic; candidates are what the
	// console offers for pinning. Used by /api/pools/nodes.
	ClassMembers(class string, outbounds []subscribe.Outbound) []string
	ClassCandidates(class string, outbounds []subscribe.Outbound) []string

	// AssignmentForKey resolves one routing unit's [primary, secondary] for a
	// class. Key is the renderer's own unit key (an IP in host mode, "s<addr>"
	// for a suffix bucket), so /api/pool/terminals lists exactly what the
	// rendered rules match. ip is "" for bucket units.
	AssignmentForKey(class, key, ip string, outbounds []subscribe.Outbound) []string

	// SetTerminalPins re-seats the per-IP egress pins after
	// PUT /api/pool/terminal, so the following re-render publishes them.
	SetTerminalPins(pins []config.TerminalPin)

	// HasTag reports whether a node tag is currently rendered. Used to validate
	// a pin before persisting it — an unknown tag makes mihomo reject the whole
	// config.
	HasTag(tag string, outbounds []subscribe.Outbound) bool
}

type Server struct {
	deps   Deps
	srv    *http.Server
	egress *egressCache

	// seenTerminals remembers source addresses observed proxying recently, so
	// the terminal list does not only show flows open at this instant. Fed by
	// sampleTerminals (terminals_active.go / terminal_seen.go).
	seenTerminals *terminalSeen

	// refreshMu guards refreshing, the single-flight flag for
	// POST /api/subscribe/refresh. See handleRefresh for why a second
	// concurrent refresh became reachable at all.
	refreshMu  sync.Mutex
	refreshing bool
}

func (s *Server) takeoverActive() bool {
	if s.deps.Cfg != nil && s.deps.Cfg.Takeover.Enabled {
		return true
	}
	owner, ok := s.deps.Renderer.(interface{ TakeoverStatus() takeover.Status })
	return ok && owner.TakeoverStatus().Enabled
}

func NewServer(deps Deps) *Server {
	mux := http.NewServeMux()
	s := &Server{deps: deps, egress: newEgressCache(), seenTerminals: newTerminalSeen(terminalSeenWindow)}
	mux.HandleFunc("GET /healthz", s.handleHealth)

	// Console authentication (auth.go). state, login and logout must be
	// reachable without a session: they are how a browser gets one.
	if a := deps.Auth; a != nil {
		mux.HandleFunc("GET /api/auth/state", a.handleState)
		mux.HandleFunc("POST /api/auth/login", a.handleLogin)
		mux.HandleFunc("POST /api/auth/logout", a.handleLogout)
	}
	mux.HandleFunc("GET /api/auth/check", s.auth(s.handleAuthCheck))
	mux.HandleFunc("GET /api/auth/me", s.auth(s.handleAuthMe))
	mux.HandleFunc("PUT /api/auth/credentials", s.auth(s.handleAuthCredentials))
	mux.HandleFunc("GET /api/takeover/status", s.auth(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := s.deps.Renderer.(interface{ TakeoverStatus() takeover.Status }); ok {
			writeJSON(w, http.StatusOK, owner.TakeoverStatus())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"enabled": false})
	}))
	// The forwarder's line report as the controller last read it. With the
	// stock engine, or before the first pass, there is none.
	mux.HandleFunc("GET /api/takeover/lines", s.auth(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := s.deps.Renderer.(interface{ TakeoverLines() *linestat.Snapshot }); ok {
			if report := owner.TakeoverLines(); report != nil {
				writeJSON(w, http.StatusOK, report)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]bool{"available": false})
	}))
	mux.HandleFunc("GET /api/watchdog/status", s.auth(s.handleWatchdogStatus))
	mux.HandleFunc("GET /api/status", s.auth(s.handleStatus))
	mux.HandleFunc("GET /api/nodes", s.auth(s.handleNodes))
	mux.HandleFunc("POST /api/subscribe/refresh", s.auth(s.handleRefresh))
	mux.HandleFunc("GET /api/subscribe/refresh-interval", s.auth(s.handleRefreshIntervalGet))
	mux.HandleFunc("PUT /api/subscribe/refresh-interval", s.auth(s.handleRefreshIntervalPut))

	mux.HandleFunc("GET /api/proxies/active", s.auth(s.handleProxiesActive))
	mux.HandleFunc("POST /api/proxies/select", s.auth(s.handleProxiesSelect))

	// Read-only class-pool config (gateway.yaml `pools:`). Live members are
	// in /api/proxies/active's pools[]; the console joins the two by name.
	mux.HandleFunc("GET /api/pools", s.auth(s.handlePoolsGet))
	// Node inventory per class with VIP classification and health — the
	// "what do we have" page. See poolnodes.go.
	mux.HandleFunc("GET /api/pools/nodes", s.auth(s.handlePoolNodes))
	// VIP classification itself: read + edit, persisted to gateway.yaml.
	// Classification only — no re-render follows a write. See pools_vip.go.
	mux.HandleFunc("GET /api/pools/vip", s.auth(s.handlePoolsVIPGet))
	mux.HandleFunc("PUT /api/pools/vip", s.auth(s.handlePoolsVIPPut))

	mux.HandleFunc("GET /api/whitelist", s.auth(s.handleWhitelistGet))
	mux.HandleFunc("PUT /api/whitelist", s.auth(s.handleWhitelistPut))

	mux.HandleFunc("GET /api/rule-sets", s.auth(s.handleRuleSetsGet))

	// Ad blocking — one REJECT rule ahead of the CN-direct line. Toggling
	// hot-reloads mihomo; see adblock.go for why a missing rule-set is a 409
	// rather than a silent no-op.
	mux.HandleFunc("GET /api/ad-block", s.auth(s.handleAdBlockGet))
	mux.HandleFunc("PUT /api/ad-block", s.auth(s.handleAdBlockPut))

	// Adult-content blocking — same shape as ad blocking, plus a per-domain
	// exemption list for false positives. Toggling hot-reloads mihomo.
	mux.HandleFunc("GET /api/adult-block", s.auth(s.handleAdultBlockGet))
	mux.HandleFunc("PUT /api/adult-block", s.auth(s.handleAdultBlockPut))

	// Node network — the diverted office segment. Editing client_subnet
	// escapes this process: it fans out to /etc/turnout/env, nft.conf,
	// turnout-nft.service and the data plane. See network.go.
	mux.HandleFunc("GET /api/node/network", s.auth(s.handleNodeNetworkGet))
	mux.HandleFunc("PUT /api/node/network", s.auth(s.handleNodeNetworkPut))

	// Watchdog knobs — the liveness address the firewall's IP-Link probe
	// watches. Consumed only by the watchdog goroutine, so applying is
	// "persist + restart". See signal.go.
	mux.HandleFunc("GET /api/node/signal", s.auth(s.handleNodeSignalGet))
	mux.HandleFunc("PUT /api/node/signal", s.auth(s.handleNodeSignalPut))

	mux.HandleFunc("GET /api/subscriptions", s.auth(s.handleSubscriptionsGet))
	mux.HandleFunc("POST /api/subscriptions", s.auth(s.handleSubscriptionsPost))
	mux.HandleFunc("PUT /api/subscriptions/{name}", s.auth(s.handleSubscriptionsPut))
	mux.HandleFunc("DELETE /api/subscriptions/{name}", s.auth(s.handleSubscriptionsDelete))

	// Node health scoring — mihomo only, shows per-node RTT stats +
	// passive throughput + qualified/in-pool state.
	mux.HandleFunc("GET /api/nodes/health", s.auth(s.handleNodesHealth))

	// Manual-mode pool surfaces removed: /api/pool/state and
	// /api/pool/clear-emergency assumed pool_mode=manual semantics. With
	// auto mode the canonical entry points are /api/status.pool_sizing
	// (current K), /api/nodes/health (current pool by in_pool:true), and
	// /api/pool/transitions (audit log).
	mux.HandleFunc("GET /api/pool/terminal", s.auth(s.handlePoolTerminal))
	// Whole-subnet enumeration (every routing unit + its AI / non-AI egress)
	// and the per-IP pin write path. See poolnodes.go.
	mux.HandleFunc("GET /api/pool/terminals", s.auth(s.handlePoolTerminals))
	// Same data, terminal-shaped: real addresses the node has evidence about
	// (pins + ARP neighbours + live connection sources), each with its egress.
	// No routing units/buckets reach the console. See terminals_active.go.
	mux.HandleFunc("GET /api/pool/terminals/active", s.auth(s.handlePoolTerminalsActive))
	mux.HandleFunc("PUT /api/pool/terminal", s.auth(s.handlePoolTerminalPut))
	mux.HandleFunc("GET /api/pool/transitions", s.auth(s.handlePoolTransitions))
	mux.HandleFunc("POST /api/pool/rollback", s.auth(s.handlePoolRollback))

	// Notification subsystem — Lark webhook configuration + local log
	// inspection + ad-hoc test send.
	mux.HandleFunc("GET /api/xborder-log", s.auth(s.handleXBorderLogGet))
	mux.HandleFunc("PUT /api/xborder-log", s.auth(s.handleXBorderLogPut))
	mux.HandleFunc("GET /api/observability/user", s.auth(s.handleObservabilityUser))

	mux.HandleFunc("GET /api/notifications/status", s.auth(s.handleNotificationsStatus))
	mux.HandleFunc("POST /api/notifications/lark", s.auth(s.handleNotificationsLark))
	mux.HandleFunc("DELETE /api/notifications/lark", s.auth(s.handleNotificationsLarkDelete))
	mux.HandleFunc("POST /api/notifications/test", s.auth(s.handleNotificationsTest))
	mux.HandleFunc("GET /api/notifications/recent", s.auth(s.handleNotificationsRecent))

	// Web UI at /ui/ — static assets only; all data flows through the
	// authenticated /api/* routes above. See ui.go for why these are not
	// wrapped in s.auth.
	s.registerUI(mux)

	s.srv = &http.Server{
		Addr:              deps.Cfg.API.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	go s.sampleTerminals(ctx, terminalSampleInterval)
	if s.deps.TLS != nil {
		return serveTLS(ctx, s.srv, s.srv.Addr, s.deps.TLS.TLSConfig())
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutdownCtx)
	}()
	if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// auth guards an /api/* handler with the bearer check. There is no
// unauthenticated mode: without a token the node is in setup state and
// every guarded route answers 401 setup_required (see auth.go).
func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	if s.deps.Auth == nil {
		return func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auth not initialised"})
		}
	}
	return s.deps.Auth.wrap(h)
}

// handleHealth reports whether the TPROXY data path actually works.
//
// It used to be `writeJSON(w, 200, {"ok": true})` — a hardcoded constant
// that asserted nothing. On 2026-08-12 proxy traffic was dead for 1h43m
// (the fwmark policy rule had been deleted by a systemd-networkd restart)
// and this endpoint returned 200 the entire time, as did engine_ok, which
// only pings mihomo's clash API and traverses no part of the data path.
// An endpoint that always says 200 is worse than no endpoint: it looks
// like coverage.
//
// 503 when any assertion failed, so an external uptime monitor pointed
// here measures something real. Unauthenticated by design (it is the one
// route outside s.auth) — it exposes check names and states, not secrets.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Asserter == nil {
		// No TPROXY data path declared. Report liveness only, and be
		// explicit that nothing was asserted.
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"scope":  "process-liveness-only",
			"detail": "no data-path asserter configured (client_subnet empty or tproxy_port 0)",
		})
		return
	}
	snap := s.deps.Asserter.Snapshot()
	if snap.At.IsZero() {
		// First assertion round has not completed yet. Do not claim health
		// we have not measured; 503 is the honest answer for the first
		// few seconds after start.
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":     false,
			"detail": "first data-path assertion round has not completed yet",
		})
		return
	}
	code := http.StatusOK
	if !snap.Healthy {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"ok":       snap.Healthy,
		"asserted": snap.At,
		"checks":   snap.Checks,
	})
}

// handleWatchdogStatus reports the bypass-role health reporter's view: the
// verdict, which checks are failing, and whether the liveness address is
// currently held.
//
// This is the endpoint an operator checks when the firewall reports the
// IP-Link as Down — it distinguishes "the node is genuinely unhealthy" from
// "the node thinks it is fine but the signal never got through", which have
// different fixes.
func (s *Server) handleWatchdogStatus(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Watchdog == nil {
		// Not a failure: the watchdog is optional (enabled=false, or
		// liveness_ip unset). Say which, so the console does not render an
		// empty card.
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"detail":  "watchdog not running — set watchdog.enabled and watchdog.liveness_ip in gateway.yaml",
		})
		return
	}
	st := s.deps.Watchdog.Status()
	// 503 only when the verdict is a definitive unhealthy. unknown (before the
	// first round) is reported as 200 with state=unknown: it is a transient
	// startup condition, not a fault.
	code := http.StatusOK
	if st.State == watchdog.StateUnhealthy {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, st)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	results, last := s.deps.Subscribe.Snapshot()
	count := 0
	for _, r := range results {
		count += len(r.Outbounds)
	}
	engineOK := s.deps.Controller.Health(r.Context()) == nil
	resp := map[string]any{
		"last_refresh":  last,
		"node_count":    count,
		"subscriptions": len(results),
		"engine_ok":     engineOK,
	}
	// Expose NodeScorer pool summary when active (engine=mihomo).
	if s.deps.NodeScorer != nil {
		snap := s.deps.NodeScorer.GetSnapshot()
		// Admission/eligibility readout — two honest, distinct numbers:
		//   pool_size     = nodes actually carrying traffic (InPool).
		//   pool_eligible = nodes passing the LIVENESS gate only
		//                   (Tier1Count = len(qualifiedNodes)). It does NOT
		//                   subtract the admission quality gate, which is
		//                   applied separately in computeEligibleSetLocked.
		//
		// So pool_eligible >= pool_size routinely, and NOT because of K: on 92
		// 2026-09-09 it read 12 vs 7 with the 5 extra nodes all refused on
		// fail_rate. An earlier version of this comment claimed the two are
		// "normally equal under eligibility mode" and that the gap comes from
		// legacy K-capping — both wrong, and it cost a diagnosis: the gap is
		// the admission gate, and it is normal. Read pool_eligible as "alive
		// and reachable", not "would be admitted"; the refusals themselves are
		// in the log ("admission refused on quality").
		// (The former "pool_qualified" field is dropped: its name said
		// "qualified" but it counted InPool, conflating the two and
		// misleading the operator about how many nodes actually pass the
		// gate.)
		resp["pool_size"] = snap.Qualified
		resp["pool_eligible"] = snap.PoolSizing.Tier1Count
		resp["pool_total"] = snap.Total
		resp["pool_last_update"] = snap.LastPoolUpdate
		// sizing_mode tells the consumer how to read pool_sizing below:
		//   "legacy"      — k_target is a real K-gating TARGET (pool is
		//                   capped/filled to it); k_current may differ during
		//                   hysteresis.
		//   "eligibility" — there is NO target; k_target is set equal to the
		//                   eligible pool size purely for display, so
		//                   k_target == k_current always. supply_limited then
		//                   means "eligible count fell to the min_pool floor".
		resp["sizing_mode"] = s.deps.Cfg.NodeQualify.SizingMode
		// pool_sizing: K-gating diagnostics. Interpret per sizing_mode above.
		resp["pool_sizing"] = snap.PoolSizing
		// 24h pool churn metric — answers "is the system thrashing?"
		// without scrolling /api/pool/transitions.
		resp["pool_stability_24h"] = s.deps.NodeScorer.GetStability()
	}
	// Static capacity ceiling from the last offline stress test (see
	// scripts/stress.sh + cfg.capacity). Only surfaced when configured —
	// absent block = nobody has stress-tested this deployment yet.
	if c := s.deps.Cfg.Capacity; c.SustainedMaxUsers > 0 || c.DegradedMaxUsers > 0 {
		resp["capacity"] = map[string]any{
			"sustained_max_users": c.SustainedMaxUsers,
			"degraded_max_users":  c.DegradedMaxUsers,
			"measured_at":         c.MeasuredAt,
			"measured_with":       c.MeasuredWith,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNodes(w http.ResponseWriter, _ *http.Request) {
	results, _ := s.deps.Subscribe.Snapshot()
	type nodeView struct {
		Tag    string `json:"tag"`
		Type   string `json:"type"`
		Server string `json:"server"`
		Source string `json:"source"`
	}
	view := []nodeView{}
	for _, r := range results {
		for _, o := range r.Outbounds {
			srv, _ := o["server"].(string)
			view = append(view, nodeView{
				Tag:    o.Tag(),
				Type:   o.Type(),
				Server: srv,
				Source: r.Name,
			})
		}
	}
	writeJSON(w, http.StatusOK, view)
}

// handleRefresh triggers the full subscribe -> render -> reload flow.
//
// CONTEXT: deliberately NOT r.Context(). A refresh has side effects that
// must complete once started — it writes config.yaml and reloads the data
// plane. Binding it to the request means a client disconnect leaves the
// new config on disk while the reload is cancelled, and the systemctl
// fallback inside Controller.Reload is handed the same dead context, so it
// fails instantly too. The engine then keeps serving the OLD config with
// no operator-visible signal. That is exactly what happened on 2026-09-24:
// two refresh rounds died mid-flight, 3 of 6 subscriptions came back
// "context canceled" (213 nodes -> 106), and turnout-mihomo showed
// NRestarts=0 / 23 days uptime — the advertised fallback had never once
// run.
//
// No extra timeout is layered on: the flow is already bounded by
// len(subscriptions) x 2 fetches x subscribe.http_timeout, each fetch
// carrying its own deadline. A fixed cap here would be dead code today
// (~6min natural bound vs any round number above it) and would start
// truncating legitimate refreshes as soon as the subscription list grew
// past it — reintroducing the very bug this fixes.
//
// SINGLE-FLIGHT: a consequence of the fix above, not a pre-existing need.
// Before it, a second refresh could not overlap the first — round one
// always died with the disconnect that prompted the retry, and the UI
// button disables itself on click. Now round one survives a disconnect,
// so "reload the page, click again" genuinely runs two refreshes at once,
// and Renderer.Write stages every render through the same fixed `.tmp`
// sibling with no lock. Concurrent writers would corrupt each other's
// config. 409 rather than queueing: a duplicate refresh buys nothing and
// costs another data-plane reload.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.refreshMu.Lock()
	if s.refreshing {
		s.refreshMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "refresh already in progress",
		})
		return
	}
	s.refreshing = true
	s.refreshMu.Unlock()
	defer func() {
		s.refreshMu.Lock()
		s.refreshing = false
		s.refreshMu.Unlock()
	}()

	if err := RunRefresh(context.WithoutCancel(r.Context()), s.deps.Subscribe, s.deps.Renderer, s.deps.Controller, s.deps.Notifier); err != nil {
		// Log before responding: the client that triggered this may well be
		// gone (that is the failure mode this handler was fixed for), and
		// writeJSON to a dead connection is the only place this error used
		// to go. grep slog.Error internal/api/ was empty before this line.
		slog.Error("refresh failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RunRefresh is the full subscribe → render → reload flow, exposed so main()
// can also trigger it on startup or on a timer.
//
// A partial result can still be published. Each publisher resolves the latest
// inventory under the commit lock; download order is not publication order.
func RunRefresh(ctx context.Context, mgr *subscribe.Manager, r Renderer, c *dataplane.Controller, n *notify.Notifier) error {
	results, err := mgr.Refresh(ctx)
	if errors.Is(err, subscribe.ErrSuperseded) {
		return err
	}
	if err != nil {
		slog.Warn("subscribe refresh had errors", "err", err)
	}
	emitSubscriptionHealth(mgr.LastHealth(), n)
	all := mgr.AllOutbounds()
	if ex := mgr.ExcludedTags(); len(ex) > 0 {
		slog.Info("subscribe: nodes excluded by node_exclude_pattern", "count", len(ex), "nodes", ex)
	}
	if len(results) == 0 {
		slog.Warn("subscribe: no subscription produced nodes",
			"results", len(results), "outbounds", len(all))
	}
	if err := publish(ctx, mgr, r, c); err != nil {
		return err
	}
	slog.Info("subscribe refreshed", "subscriptions", len(results), "nodes", len(all))
	return nil
}

func publish(ctx context.Context, mgr *subscribe.Manager, r Renderer, c *dataplane.Controller) error {
	if owner, ok := r.(interface {
		Publish(context.Context, []subscribe.Outbound) error
	}); ok {
		return owner.Publish(ctx, nil)
	}
	return mgr.WithInventory(func(inv subscribe.Inventory) error {
		if inv.Unavailable || inv.Editing {
			return subscribe.ErrUnavailable
		}
		if _, err := r.Write(inv.Out); err != nil {
			return fmt.Errorf("render: %w", err)
		}
		if err := c.Reload(ctx, r.Path()); err != nil {
			return fmt.Errorf("reload: %w", err)
		}
		return nil
	})
}

// emitSubscriptionHealth turns per-subscription Refresh outcomes into one
// operator event per unhealthy subscription, and a log line for every
// subscription regardless of outcome.
//
// Why per-subscription rather than the pre-existing all-subs-zero check:
// RunRefresh used to warn only when len(results)==0, i.e. when EVERY
// subscription produced nothing. One subscription 403ing out of five was
// invisible at the alerting layer — the entire signal was a single generic
// "subscribe refresh had errors" line carrying only the first error. That is
// how Hutao sat at 0 nodes for 17.5h on 2026-09-08.
//
// Severity is info, not urgent: a subscription failing does not by itself
// break the data plane (the pool keeps serving whatever else qualified), and
// urgent bypasses dedup + rate limiting, which would page on every round of
// a multi-hour outage. The scorer's own supply-collapse events stay the
// urgent channel.
func emitSubscriptionHealth(health []subscribe.SubscriptionHealth, n *notify.Notifier) {
	for _, h := range health {
		emitSubscriptionAdvisories(h, n)
		if h.Outcome == "ok" {
			slog.Info("subscribe: subscription ok", "name", h.Name, "nodes", h.NodeCount,
				"ua", h.EffectiveUA, "types", h.TypeCounts)
			continue
		}
		slog.Warn("subscribe: subscription unhealthy",
			"name", h.Name, "outcome", h.Outcome, "stale_nodes", h.StaleNodes, "err", h.Err)
		if n == nil {
			continue
		}
		effect := "该订阅的节点已从渲染出的 mihomo config 中消失（失败的订阅不进结果集）。"
		if h.StaleNodes > 0 {
			effect = fmt.Sprintf("本轮沿用该订阅上次成功拉取的 %d 个节点，节点列表可能已过期"+
				"（只保存在内存里，进程重启后不再沿用）。", h.StaleNodes)
		}
		n.Emit(notify.Event{
			Severity: notify.SeverityInfo,
			Type:     "subscription_unhealthy",
			Node:     h.Name,
			Subject:  fmt.Sprintf("订阅 %s 异常：%s", h.Name, h.Outcome),
			Body: fmt.Sprintf(
				"订阅 %s 本轮刷新未成功。\noutcome: %s\nerr: %s\n\n%s"+
					"refresh_interval 为 0 时不会自动重试，"+
					"需要 POST /api/subscribe/refresh 或修正 gateway.yaml。",
				h.Name, h.Outcome, h.Err, effect),
			Metadata: map[string]any{
				"subscription": h.Name,
				"outcome":      h.Outcome,
				"err":          h.Err,
				"node_count":   h.NodeCount,
				"stale_nodes":  h.StaleNodes,
			},
		})
	}
}

// emitSubscriptionAdvisories covers the two ways a subscription loses nodes
// while still reporting "ok": its count dropped sharply versus the previous
// round (after UA re-probing already ran), or its explicit user_agent is
// being served fewer nodes than another UA would get. wodi on 2026-11 lost
// 33 hysteria2 nodes to a downgraded CFW response and nothing alerted.
//
// Info severity like subscription_unhealthy: the notifier's per-(node,type)
// dedup stops a persistent condition from re-firing every round, and the
// explicit-UA advisory is itself re-probed only once per day.
func emitSubscriptionAdvisories(h subscribe.SubscriptionHealth, n *notify.Notifier) {
	if h.NodeDrop {
		slog.Warn("subscribe: subscription node count dropped",
			"name", h.Name, "nodes", h.NodeCount, "prev", h.PrevNodeCount,
			"ua", h.EffectiveUA, "types", h.TypeCounts)
		if n != nil {
			n.Emit(notify.Event{
				Severity: notify.SeverityInfo,
				Type:     "subscription_node_drop",
				Node:     h.Name,
				Subject:  fmt.Sprintf("订阅 %s 节点数骤降：%d → %d", h.Name, h.PrevNodeCount, h.NodeCount),
				Body: fmt.Sprintf(
					"订阅 %s 本轮节点数 %d，上一轮 %d（降幅超过 20%%）。\n"+
						"已用候选 UA 重新比对，当前 UA: %s\n协议分布: %v\n\n"+
						"可能是机场下线节点，也可能是按 UA 降级了下发内容。",
					h.Name, h.NodeCount, h.PrevNodeCount, h.EffectiveUA, h.TypeCounts),
				Metadata: map[string]any{
					"subscription": h.Name,
					"node_count":   h.NodeCount,
					"prev_count":   h.PrevNodeCount,
					"ua":           h.EffectiveUA,
					"type_counts":  h.TypeCounts,
				},
			})
		}
	}
	if h.SuggestedUA != "" {
		slog.Warn("subscribe: explicit user_agent gets fewer nodes than an alternative",
			"name", h.Name, "ua", h.EffectiveUA, "nodes", h.NodeCount,
			"suggested_ua", h.SuggestedUA, "suggested_nodes", h.SuggestedNodeCount)
		if n != nil {
			n.Emit(notify.Event{
				Severity: notify.SeverityInfo,
				Type:     "subscription_ua_advisory",
				Node:     h.Name,
				Subject:  fmt.Sprintf("订阅 %s 换用 %s 可多拿到节点", h.Name, h.SuggestedUA),
				Body: fmt.Sprintf(
					"订阅 %s 显式配置了 user_agent=%s，本轮得到 %d 个节点；"+
						"用 %s 可得到 %d 个。\n\n显式 UA 不会被自动替换，"+
						"如需切换请修改 gateway.yaml 中该订阅的 user_agent（或删掉它改用自动择优）。",
					h.Name, h.EffectiveUA, h.NodeCount, h.SuggestedUA, h.SuggestedNodeCount),
				Metadata: map[string]any{
					"subscription":    h.Name,
					"ua":              h.EffectiveUA,
					"node_count":      h.NodeCount,
					"suggested_ua":    h.SuggestedUA,
					"suggested_count": h.SuggestedNodeCount,
				},
			})
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
