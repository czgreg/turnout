package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/api"
	"github.com/turnout-gateway/turnout-gateway/internal/apitls"
	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/configstore"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/dnspreload"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodeinfo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
	"github.com/turnout-gateway/turnout-gateway/internal/rulesets"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"github.com/turnout-gateway/turnout-gateway/internal/takeover"
	"github.com/turnout-gateway/turnout-gateway/internal/watchdog"
	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

// Version is set at build time via -ldflags="-X main.Version=...". Defaults
// to "dev" for local builds.
var Version = "dev"

// engineName is the active data-plane name — only "mihomo" is supported as
// of 2026-06. Surfaced via /api/proxies/active.turnout.engine for ops.
const engineName = "mihomo"

func main() {
	cfgPath := flag.String("config", "/etc/turnout/gateway.yaml", "config file path")
	renderOnce := flag.Bool("render-once", false, "render bootstrap mihomo config and exit (used by install.sh to avoid first-boot fail-restart)")
	validate := flag.Bool("validate", false, "render config, run mihomo -t syntax check, validate constraints, then exit")
	printEnv := flag.Bool("print-env", false, "print shell-sourceable env vars from gateway.yaml for use by iproute.sh / install.sh, then exit")
	tlsInfo := flag.Bool("tls-info", false, "print the API certificate's fingerprint, SPKI pin, SANs and expiry, then exit")
	resetAdmin := flag.Bool("reset-admin", false, "delete the console credentials file so the next start recreates the default account (turnout/turnout), then exit")
	rotateTLSKey := flag.Bool("rotate-tls-key", false, "delete the auto-managed API key + certificate so the next start mints a new pair (every pinned caller must then be updated), then exit")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}

	// --print-env: emit shell-sourceable variables consumed by iproute.sh
	// and install.sh. Avoids fragile grep/awk YAML parsing in shell scripts
	// for values that must be exact (client_subnet, tproxy_port, api port).
	if *printEnv {
		apiPort := cfg.API.Listen
		if idx := len(apiPort) - 1; idx >= 0 {
			for i := len(apiPort) - 1; i >= 0; i-- {
				if apiPort[i] == ':' {
					apiPort = apiPort[i+1:]
					break
				}
			}
		}
		fmt.Printf("export TURNOUT_CLIENT_SUBNET=%q\n", cfg.Node.ClientSubnet)
		fmt.Printf("export TURNOUT_TPROXY_PORT=%d\n", cfg.DataPlane.TProxyPort)
		fmt.Printf("export TURNOUT_INGRESS_IFACE=%q\n", cfg.Node.IngressIface)
		fmt.Printf("export TURNOUT_INGRESS_IP=%q\n", cfg.Node.IngressIP)
		fmt.Printf("export TURNOUT_EGRESS_IFACE=%q\n", cfg.Node.EgressIface)
		fmt.Printf("export TURNOUT_RETURN_GATEWAY=%q\n", cfg.Node.Return.GatewayIP)
		// Interface the default route is pinned to. Without this install.sh
		// emits `ip route replace default via <gw>` with no dev, and the
		// kernel picks the device by its own route lookup — which on a
		// multi-NIC box can be a different one than the firewall-facing NIC.
		fmt.Printf("export TURNOUT_RETURN_IFACE=%q\n", cfg.Node.Return.Iface)
		fmt.Printf("export TURNOUT_RETURN_MTU=%d\n", cfg.Node.Return.EffectiveMTU())
		fmt.Printf("export TURNOUT_API_PORT=%q\n", apiPort)
		// DNS hijack: iproute.sh DNATs diverted dport-53 traffic to
		// INGRESS_IP:53 when 1. See DNSConfig.Hijack.
		dnsHijack := 0
		if cfg.DataPlane.DNS.HijackEnabled() {
			dnsHijack = 1
		}
		fmt.Printf("export TURNOUT_DNS_HIJACK=%d\n", dnsHijack)
		// Space-separated source CIDRs allowed to reach the API port, for
		// nft.conf's input chain. Empty → loopback only (install.sh emits
		// no saddr accept rule, so only the `iif lo` rule matches).
		fmt.Printf("export TURNOUT_API_ALLOW_FROM=%q\n", strings.Join(cfg.API.AllowFrom, " "))
		// Scheme + certificate path, so on-node scripts can curl the API
		// with --cacert instead of hardcoding http://.
		scheme, certFile := "http", ""
		if cfg.API.TLS.IsEnabled() {
			scheme = "https"
			certFile, _ = cfg.API.TLS.Paths()
		}
		fmt.Printf("export TURNOUT_API_SCHEME=%q\n", scheme)
		fmt.Printf("export TURNOUT_API_TLS_CERT=%q\n", certFile)
		return
	}

	if *resetAdmin {
		if err := api.ResetCredentials(cfg); err != nil {
			slog.Error("reset-admin", "err", err)
			os.Exit(1)
		}
		fmt.Printf("Admin credentials removed (%s). Restart turnout-gateway: it recreates the default account turnout/turnout.\n",
			cfg.API.CredentialsPath())
		return
	}

	if *tlsInfo {
		// Load only: an info command must not mint a key as a side effect.
		if !cfg.API.TLS.IsEnabled() {
			printTLSInfo(nil)
			return
		}
		certFile, keyFile := cfg.API.TLS.Paths()
		m, err := apitls.New(apitls.Options{CertFile: certFile, KeyFile: keyFile})
		if err != nil {
			slog.Error("api tls: no certificate yet — it is generated on the first start of turnout-gateway", "err", err)
			os.Exit(1)
		}
		printTLSInfo(m)
		return
	}

	if *rotateTLSKey {
		if err := rotateAPITLSKey(cfg); err != nil {
			slog.Error("rotate-tls-key", "err", err)
			os.Exit(1)
		}
		return
	}

	// Wire fetcher through mihomo's loopback HTTP inbound so subscription
	// fetches egress through the pool instead of dialing overseas hosts
	// directly into the GFW (where they time out). mihomo resolves the
	// host and routes the CONNECT correctly.
	mgr := subscribe.NewManagerWithFetchAndProxy(
		cfg.Subscriptions, cfg.Subscribe.HTTPTimeout, cfg.Subscribe.UserAgent,
		dataplane.TurnoutInternalProxyURL)
	if _, err := mgr.WithNodeExclude(cfg.DataPlane.URLTest.NodeExcludePattern); err != nil {
		slog.Error("subscribe: invalid data_plane.url_test.node_exclude_pattern", "err", err)
		os.Exit(1)
	}

	mihomoRenderer := mihomo.NewRenderer(cfg.DataPlane).
		WithNode(cfg.Node).
		WithSubscriptions(cfg.Subscriptions).
		WithPools(cfg.Pools).
		WithTerminalPins(cfg.TerminalPins).
		WithLoadBalance(cfg.LoadBalance.PerTerminal).
		WithHedge(cfg.Takeover.Hedge)
	// Manual mode: pin the per-terminal routing set to the operator-owned
	// PoolMembers list before any render runs. This protects against the
	// 10s warmup window where a subscription refresh could otherwise
	// render with the full qualified set as routing target.
	if cfg.NodeQualify.PoolMode == "manual" && len(cfg.NodeQualify.PoolMembers) > 0 {
		mihomoRenderer = mihomoRenderer.WithRoutingMembers(cfg.NodeQualify.PoolMembers)
	}
	var renderer api.Renderer = mihomoRenderer

	dpCtl := dataplane.NewController(cfg.DataPlane.ClashAPI)
	dpCtl.SystemdUnit = "turnout-mihomo.service"

	// DNS preloader: keeps overseas-bound DNS records warm in mihomo's
	// DNS cache so the first office client to access claude.ai (or any
	// configured domain) doesn't pay the ~400ms cross-border DoH cold-
	// resolve cost. Disabled when preload_domains is empty.
	//
	// Constructed before the scorer/controller so it can be installed as
	// their reload hook: every PUT /configs rebuilds mihomo's resolver with
	// an empty cache, so a periodic sweep alone can leave a multi-minute
	// window in which the first lookup of every domain is cold.
	var dnsPre *dnspreload.Preloader
	if dnsAddr := dnsListenAddr(cfg); dnsAddr != "" {
		dnsPre = dnspreload.New(dnsAddr, cfg.DataPlane.DNS.PreloadDomains, cfg.DataPlane.DNS.PreloadInterval)
	}
	if dnsPre != nil {
		dpCtl.OnReload = dnsPre.Warm
	}

	store := configstore.New(*cfgPath)

	// UA auto-discovery fires when a subscription returns 5xx or 0 nodes on
	// the global UA and the alternate family (Clash↔sing-box) yields nodes.
	// We intentionally do NOT persist the discovered UA back to yaml:
	// subscriptions[] is operator-owned (see CLAUDE.md), and auto-writing it
	// caused a production incident where a transient error on the working UA
	// triggered a permanent flip to a broken one with no self-healing path.
	// The discovery still rescues the current refresh round; the log line
	// below is the signal for the operator to fix the yaml explicitly.
	mgr.WithUADiscoveryCallback(func(name, ua string) {
		slog.Info("subscribe: discovered working ua — update gateway.yaml manually if you want to persist it",
			"subscription", name, "working_ua", ua)
	})

	ni := nodeinfo.New(cfg.Node, Version, engineName)

	ruleMgr, err := rulesets.New(cfg.DataPlane.RuleSetsDir, cfg.Subscribe.HTTPTimeout, dataplane.TurnoutInternalProxyURL)
	if err != nil {
		slog.Error("rulesets: load embedded catalog", "err", err)
		os.Exit(1)
	}
	ruleMgr.WithEngine(engineName)

	// NodeScorer: dynamic pool management. Scores every node on its probe
	// history + passive /connections throughput; keeps only qualified nodes
	// in default-pool; hot-reloads mihomo via PUT /configs when the set changes
	// (no systemctl restart).
	var nodeScorer *nodescorer.Scorer
	if cfg.NodeQualify.Enabled {
		ns := nodescorer.New(
			cfg.NodeQualify,
			cfg.Pools,
			cfg.DataPlane.ClashAPI.ExternalController,
			cfg.DataPlane.ClashAPI.Secret,
			cfg.DataPlane.URLTest.ProbeURL,
			cfg.DataPlane.URLTest.NodePattern,
			mihomoRenderer,
			mgr.AllOutbounds,
		)
		ns.SetInventory(mgr)
		nodeScorer = ns
		slog.Info("nodescorer: enabled",
			"interval", cfg.NodeQualify.ScoringInterval,
			"max_rtt_p50", cfg.NodeQualify.MaxRTTP50Ms,
		)
		if dnsPre != nil {
			// The scorer reloads through its own clash-api client, not
			// dpCtl, so its hot reload needs the hook too.
			ns.SetReloadHook(dnsPre.Warm)
		}
	}

	// Notification subsystem (Lark webhook + local JSONL audit log).
	// Always constructed so API handlers can interact with it; only
	// actually fires webhooks when cfg.Notifications.Enabled and a URL
	// is set. Secret loaded from disk if present (set via API earlier).
	larkSecret := loadLarkSecret(cfg.Notifications.Lark.SecretFile)
	notifier := notify.New(cfg.Notifications, larkSecret)
	if nodeScorer != nil {
		nodeScorer.SetEventHook(func(ev nodescorer.EmergencyEvent) {
			notifier.Emit(emergencyToNotifyEvent(ev))
		})
		nodeScorer.SetTransitionHook(func(t nodescorer.PoolTransition) {
			notifier.Emit(transitionToNotifyEvent(t))
		})
	}

	var owner *takeover.Controller
	var retiring *takeover.Retirement
	if cfg.Takeover.Enabled && (*validate || *renderOnce) {
		renderer = &takeover.Controller{Renderer: mihomoRenderer}
	} else if cfg.Takeover.Enabled {
		owner, err = takeover.New(mihomoRenderer, cfg.Takeover, cfg.DataPlane.ClashAPI, mgr, dpCtl.Apply, nodeScorer, notifier.Emit)
		if err != nil {
			slog.Error("takeover initialization failed", "err", err)
			os.Exit(1)
		}
		renderer = owner
		if !cfg.Notifications.Enabled || cfg.Notifications.Lark.WebhookURL == "" {
			slog.Warn("takeover: local events only; notification webhook not configured")
		}
	} else if !*validate && !*renderOnce {
		retiring = takeover.RetireIfNeeded(mihomoRenderer, mgr, dpCtl, cfg.DataPlane.ClashAPI, cfg.Takeover)
		if retiring != nil {
			renderer = retiring
		}
	}
	refresh := func(ctx context.Context) error {
		err := api.RunRefresh(ctx, mgr, renderer, dpCtl, notifier)
		if retiring != nil && err != nil && retiring.TakeoverStatus().Enabled {
			mgr.RequestRetry()
		}
		return err
	}
	sched := subscribe.NewScheduler(cfg.Subscribe.RefreshInterval, refresh)

	// --validate must run BEFORE any write to the production config so it
	// never clobbers the live config.yaml. It renders to a temp dir, runs
	// mihomo -t there, checks constraints, then exits.
	if *validate {
		if err := runValidate(cfg, renderer); err != nil {
			slog.Error("validation failed", "err", err)
			os.Exit(1)
		}
		slog.Info("validation passed")
		return
	}

	// Bootstrap: write an initial mihomo config so the data plane can start
	// before the first subscription refresh completes.
	//
	// ONLY write if the config file does not yet exist. On subsequent
	// restarts the file already contains a valid config (last-known-good
	// state from the previous run); overwriting it with an empty-pool
	// bootstrap would:
	//   - briefly break traffic for clients already using the proxy
	//   - leave the node in a degraded state if the subscription refresh
	//     fails (e.g. airport temporarily unreachable)
	//
	// --render-once bypasses this check: it is used by install.sh on first
	// deploy when no config exists yet, and always needs a fresh write.
	if _, statErr := os.Stat(renderer.Path()); os.IsNotExist(statErr) || *renderOnce {
		if _, err := renderer.Write(nil); err != nil {
			slog.Error("write bootstrap mihomo config", "err", err)
			os.Exit(1)
		}
		slog.Info("bootstrap mihomo config written", "path", renderer.Path())
	} else {
		slog.Info("mihomo config exists — skipping bootstrap write", "path", renderer.Path())
	}

	if *renderOnce {
		return
	}

	// API TLS. After --validate / --render-once: those also run on the
	// operator's laptop (scripts/deploy.sh), where minting a key under
	// /var/lib/turnout would fail — or worse, succeed and leave one behind.
	apiTLS, err := newAPITLS(cfg)
	if err != nil {
		slog.Error("api tls", "err", err)
		os.Exit(1)
	}
	if apiTLS != nil {
		// Browsers that trusted the previous certificate will prompt again
		// after a renewal; tell the operator before they notice. Pinned
		// callers are unaffected (same key), and the message says so.
		apiTLS.OnRenewed = func(fp string, notAfter time.Time) {
			notifier.Emit(notify.Event{
				Time:     time.Now(),
				Severity: notify.SeverityInfo,
				Type:     "api_tls_renewed",
				Subject:  "控制面证书已续期",
				Body: "新指纹 SHA-256: " + fp + "\n到期: " + notAfter.Format("2006-01-02") +
					"\n浏览器需要重新确认一次；SPKI pin 不变，healthwatch / Makefile 不受影响。",
			})
		}
		apiTLS.OnExpiring = func(notAfter time.Time) {
			notifier.Emit(notify.Event{
				Time:     time.Now(),
				Severity: notify.SeverityUrgent,
				Type:     "api_tls_expiring",
				Subject:  "控制面证书即将到期（运维自备证书，不会自动续期）",
				Body:     "到期: " + notAfter.Format("2006-01-02") + "，请更换 api.tls.cert_file / key_file 后重启 turnout-gateway。",
			})
		}
	}

	// Data-path asserter. Nil when there is no TPROXY path to assert
	// (client_subnet empty or tproxy_port 0) — /healthz then reports
	// process liveness only and labels itself as such.
	//
	// The interface MUST come from config: iproute.sh installs the jump with
	// `-i <ingress_iface>`, and the asserter matches that same argument. A
	// hardcoded value here would make the check report the jump as missing
	// forever, which in turn marks the node unhealthy and — with
	// auto_failover — withdraws the liveness address for no real fault.
	asserter := dataplane.NewAsserter(
		cfg.Node.ClientSubnet, cfg.Node.IngressIface, cfg.DataPlane.TProxyPort,
		cfg.DataPlane.DNS.HijackEnabled())
	if asserter != nil {
		asserter.ConfigureOutboundMTU(
			cfg.Node.Return.GatewayIP, cfg.Node.Return.Iface, cfg.Node.Return.EffectiveMTU())
		asserter.Emit = func(subject, body string, urgent bool) {
			sev := notify.SeverityInfo
			if urgent {
				sev = notify.SeverityUrgent
			}
			notifier.Emit(notify.Event{
				Time:     time.Now(),
				Severity: sev,
				Type:     "dataplane_assert",
				Subject:  subject,
				Body:     body,
			})
		}
	}

	// Watchdog: the bypass role's health reporter. It decides whether the
	// liveness address the firewall's IP-Link probe watches should be up, so
	// that "machine alive" and "data path works" stop being the same signal.
	// See internal/watchdog's package doc for why the firewall cannot tell
	// those apart on its own.
	//
	// Built after the asserter because it consumes the asserter's verdict
	// rather than re-running the rule checks — the division of labour is
	// "assert repairs, watchdog reports".
	watchdogIface := cfg.Watchdog.LivenessIface
	if watchdogIface == "" {
		watchdogIface = "lo"
	}
	var checkers []watchdog.Checker
	if cfg.Watchdog.Checks.CheckEngineAlive() {
		checkers = append(checkers, watchdog.NewEngineChecker(cfg.DataPlane.ClashAPI))
	}
	if cfg.Watchdog.Checks.CheckDataplaneRules() {
		// Asserter may be nil (no TPROXY path declared); the checker treats
		// a nil source as "skipped", not "failed".
		if asserter != nil {
			checkers = append(checkers, watchdog.NewRulesChecker(asserter))
		} else {
			checkers = append(checkers, watchdog.NewRulesChecker(nil))
		}
	}
	if min := cfg.Watchdog.Checks.EffectivePoolHealthyMin(); min > 0 {
		if owner != nil {
			checkers = append(checkers, owner)
		} else {
			var legacy watchdog.Checker = watchdog.NewPoolChecker(nil, min)
			if nodeScorer != nil {
				legacy = watchdog.NewPoolChecker(scorerPoolAdapter{nodeScorer}, min)
			}
			if retiring != nil {
				legacy = retiring.PoolCheck(legacy)
			}
			checkers = append(checkers, legacy)
		}
	}
	if cfg.Watchdog.Checks.EgressProbe {
		checkers = append(checkers, watchdog.NewEgressChecker(
			dataplane.TurnoutInternalProxyURL,
			cfg.Watchdog.Checks.EgressProbeURL,
			cfg.Watchdog.Checks.EgressProbeTimeout))
	}
	// DNS resolution through this node's own listener. The other checks can
	// all be green while every whitelisted lookup fails (2026-10-24): the
	// engine, TPROXY rules and node pool know nothing about DNS. A skipped
	// result (no listener address) is configuration, not a fault — the
	// checker reports Skipped.
	if cfg.Watchdog.Checks.CheckDNSProbe() {
		if dnsAddr := dnsListenAddr(cfg); dnsAddr != "" {
			checkers = append(checkers, watchdog.NewDNSChecker(
				dnsAddr,
				cfg.Watchdog.Checks.DNSProbeDomain,
				cfg.Watchdog.Checks.DNSProbeTimeout))
		}
	}
	wd := watchdog.New(
		cfg.Watchdog,
		checkers,
		watchdog.NewIPAddrManager(cfg.Watchdog.LivenessIP, watchdogIface),
		func(subject, body string, urgent bool) {
			sev := notify.SeverityInfo
			if urgent {
				sev = notify.SeverityUrgent
			}
			notifier.Emit(notify.Event{
				Time:     time.Now(),
				Severity: sev,
				Type:     "watchdog",
				Subject:  subject,
				Body:     body,
			})
		},
	)

	// Wire the liveness address state into /api/proxies/active.
	//
	// This must come AFTER wd exists (it closes over wd), and BEFORE the API
	// server starts serving, or the first few reads would report
	// liveness_up=false while the address is in fact held.
	//
	// Why a closure rather than nodeinfo importing internal/watchdog: the
	// reporting package should not depend on the health machinery (nor drag
	// its subprocess-touching tests into every nodeinfo build). When the
	// watchdog is disabled the source stays nil and the field reports false,
	// which is truthful — nothing is holding the address.
	if wd != nil {
		ni.WithLivenessSource(func() bool { return wd.Status().LivenessUp })
	}

	// Console auth: one admin account, stored node-locally (0600) as a
	// PBKDF2 hash. The file is created with the default account on first
	// start; the console's 账号安全 page rewrites it.
	apiAuth, err := api.NewAuth(api.AuthOptions{
		Cfg:      cfg,
		Notifier: notifier,
	})
	if err != nil {
		slog.Error("api auth", "err", err)
		os.Exit(1)
	}

	var unitPool func(string) string
	if owner != nil {
		unitPool = owner.UnitPool
	} else if retiring != nil {
		unitPool = retiring.UnitPool
	}
	xbLog := newXBorderManager(cfg, unitPool)

	srv := api.NewServer(api.Deps{
		Subscribe:  mgr,
		Scheduler:  sched,
		Renderer:   renderer,
		Controller: dpCtl,
		Cfg:        cfg,
		Store:      store,
		NodeInfo:   ni,
		RuleSets:   ruleMgr,
		NodeScorer: nodeScorer,
		Notifier:   notifier,
		Asserter:   asserter,
		Watchdog:   wd,
		TLS:        apiTLS,
		Auth:       apiAuth,
		XBorder:    xbLog,
		XBorderDir: xbLog.LocalDir(),
	})

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Launch NodeScorer now that ctx is available and mihomo is up
	// (bootstrap render ran above). The 10s warm-up in scorer.Run gives
	// mihomo time to complete its first url-test round before scoring
	// begins.
	if retiring != nil {
		go retiring.Run(ctx)
	}
	if owner != nil {
		go owner.Run(ctx)
	} else if nodeScorer != nil {
		go func() {
			if retiring != nil {
				select {
				case <-retiring.Ready:
				case <-ctx.Done():
					return
				}
			}
			nodeScorer.Run(ctx)
		}()
	}
	if owner != nil || retiring != nil {
		go mgr.RunRetries(ctx, refresh)
	}

	if wd != nil {
		go wd.Run(ctx)
	}

	if apiTLS != nil {
		go apiTLS.Run(ctx, 24*time.Hour)
	}

	go func() {
		if apiTLS != nil {
			slog.Info("api listening", "addr", cfg.API.Listen, "scheme", "https",
				"fingerprint", apiTLS.Fingerprint(), "spki_pin", apiTLS.SPKIPin())
		} else {
			slog.Info("api listening", "addr", cfg.API.Listen, "scheme", "http")
		}
		if err := srv.ListenAndServe(ctx); err != nil {
			slog.Error("api server failed (fatal)", "err", err)
			os.Exit(1)
		}
	}()

	if cfg.Subscribe.RefreshOnStartup || owner != nil || retiring != nil {
		go func() {
			waitFor(ctx, 5*time.Second)
			if err := refresh(ctx); err != nil {
				slog.Warn("initial refresh failed", "err", err)
			}
		}()
	}

	go sched.Run(ctx)
	go ni.Run(ctx)

	// Cross-border access log: one record per connection that left through
	// an airport node. Always recorded locally (7 days by default) and
	// optionally shipped to a syslog server. Reads only mihomo's local
	// clash-api and `ss`; never in the forwarding path.
	if cfg.DataPlane.LogLevel != "info" && cfg.DataPlane.LogLevel != "debug" {
		slog.Warn("xborder: data_plane.log_level is not info/debug; short connections and dial failures are not recorded",
			"log_level", cfg.DataPlane.LogLevel)
	}
	if err := xbLog.Start(ctx, cfg.XBorderLog); err != nil {
		slog.Error("xborder: not started", "err", err)
	}

	// DNS preloader: warm now that the data plane is up. It was constructed
	// above so it could be wired as the reload hook; Run blocks until ctx is
	// cancelled and waits 3s before its first sweep so mihomo's DNS server
	// has time to listen.
	if dnsPre != nil {
		go dnsPre.Run(ctx)
	}

	// Best-effort fetch of the two infra rule-sets (geosite-cn / geoip-cn)
	// that route classification depends on. Their URLs come from
	// gateway.yaml data_plane.route.{geosite_url,geoip_url}, not the
	// embedded catalog. No-op when the .mrs is already on disk (the common
	// case; install.sh / make stage drops them there). Just a safety net
	// for freshly-deployed nodes that haven't been staged.
	go func() {
		waitFor(ctx, 3*time.Second)
		warmCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := ruleMgr.EnsureInstalledFromURL(warmCtx, "geosite-cn", cfg.DataPlane.Route.GeositeURL); err != nil {
			slog.Warn("rulesets: geosite-cn warm-up failed", "err", err)
		}
		if err := ruleMgr.EnsureInstalledFromURL(warmCtx, "geoip-cn", cfg.DataPlane.Route.GeoIPURL); err != nil {
			slog.Warn("rulesets: geoip-cn warm-up failed", "err", err)
		}
	}()

	// Data-path assertion + self-repair, every 30s.
	//
	// Exists because of the 2026-08-12 outage: a systemd-networkd restart
	// deleted the `fwmark 0x44 lookup 101` policy rule and proxy traffic
	// was dead for 1h43m with every health signal green. turnout-nft.service
	// is Type=oneshot + RemainAfterExit=yes, so it cannot re-run its own
	// ExecStart to repair the loss. See internal/dataplane/assert.go.
	if asserter != nil {
		go asserter.Run(ctx, 30*time.Second)
	} else {
		slog.Warn("dataplane: asserter disabled — no TPROXY data path in config",
			"client_subnet", cfg.Node.ClientSubnet, "tproxy_port", cfg.DataPlane.TProxyPort)
	}

	<-ctx.Done()
	slog.Info("shutting down")
}

func newXBorderManager(cfg *config.Config, unitPool func(string) string) *xborder.Manager {
	hostname, _ := os.Hostname()
	pools := make([]string, 0, len(cfg.Pools))
	for _, p := range cfg.Pools {
		pools = append(pools, p.Name)
	}
	return xborder.NewManager(xborder.Options{
		APIAddr:  cfg.DataPlane.ClashAPI.ExternalController,
		Secret:   cfg.DataPlane.ClashAPI.Secret,
		Hostname: hostname,
		Pools:    pools,
		UnitPool: unitPool,
		LocalDir: xborder.DefaultLocalDir,
	})
}

// newAPITLS builds the control plane's certificate manager from api.tls.
// Returns nil when TLS is off (loopback-only listen; see config.validateAPI).
func newAPITLS(cfg *config.Config) (*apitls.Manager, error) {
	if !cfg.API.TLS.IsEnabled() {
		return nil, nil
	}
	certFile, keyFile := cfg.API.TLS.Paths()
	return apitls.New(apitls.Options{
		CertFile:    certFile,
		KeyFile:     keyFile,
		AutoManaged: cfg.API.TLS.AutoManaged(),
		SANs: func() []string {
			return apitls.NodeSANs(cfg.Node.IngressIP, cfg.API.TLS.ExtraSANs)
		},
	})
}

func printTLSInfo(m *apitls.Manager) {
	if m == nil {
		fmt.Println("api.tls.enabled=false — the control plane speaks plain HTTP")
		return
	}
	leaf := m.Leaf()
	fmt.Printf("fingerprint_sha256=%s\n", m.Fingerprint())
	fmt.Printf("spki_pin=sha256//%s\n", m.SPKIPin())
	fmt.Printf("not_after=%s\n", leaf.NotAfter.Format(time.RFC3339))
	sans := make([]string, 0, len(leaf.DNSNames)+len(leaf.IPAddresses))
	sans = append(sans, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		sans = append(sans, ip.String())
	}
	fmt.Printf("sans=%s\n", strings.Join(sans, " "))
}

// rotateAPITLSKey discards the auto-managed pair. Refuses in operator-
// provided mode: those files are not ours to delete.
func rotateAPITLSKey(cfg *config.Config) error {
	if !cfg.API.TLS.AutoManaged() {
		return fmt.Errorf("api.tls uses an operator-provided certificate (%s); replace it by hand", cfg.API.TLS.CertFile)
	}
	certFile, keyFile := cfg.API.TLS.Paths()
	for _, p := range []string{keyFile, certFile} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	fmt.Printf("removed %s and %s — restart turnout-gateway to mint a new pair, then update every pinned caller (healthwatch restarts on its own; Makefile users re-read the pin)\n", keyFile, certFile)
	return nil
}

func waitFor(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// dnsListenAddr returns the host:port that mihomo's DNS server is bound
// to. Honors an explicit DNS.Listen override; otherwise falls back to
// "<ingress_ip>:53" — the default the renderer wires up. Empty return
// means we have no idea where DNS is listening (no IngressIP, no
// override) — caller should skip the preloader.
func dnsListenAddr(cfg *config.Config) string {
	if v := cfg.DataPlane.DNS.Listen; v != "" {
		return v
	}
	if ip := cfg.Node.IngressIP; ip != "" {
		return ip + ":53"
	}
	return ""
}

// runValidate performs pre-deploy validation WITHOUT touching the live
// production config:
//  1. Renders the mihomo YAML into a temp directory (never writes to
//     cfg.DataPlane.ConfigPath). Uses RenderOnly so the renderer itself
//     does no I/O.
//  2. Sets SAFE_PATHS=<rule-sets dir> so mihomo -t accepts the absolute
//     rule-provider paths in the rendered YAML (they live outside the temp
//     working dir but are read-only).
//  3. Runs `mihomo -d <tempdir> -t` for full syntax + provider validation.
//  4. Checks configuration constraints (tproxy_port must be > 0,
//     pool rule_sets .mrs files must exist on disk).
//  5. Cleans up the temp dir.
//
// Called by --validate flag BEFORE any bootstrap write. Design goal: a bad
// gateway.yaml or renderer bug must never reach the live mihomo process.
func runValidate(cfg *config.Config, r api.Renderer) error {
	// 1. Render to temp dir (no writes to production).
	tmpDir, err := os.MkdirTemp("", "turnout-validate-*")
	if err != nil {
		return fmt.Errorf("validate: mktemp: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	out, err := r.RenderOnly(nil)
	if err != nil {
		return fmt.Errorf("validate: render: %w", err)
	}
	tmpConfig := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(tmpConfig, out, 0o644); err != nil {
		return fmt.Errorf("validate: write temp config: %w", err)
	}
	slog.Info("validate: rendered to temp", "path", tmpConfig)

	// 2. mihomo's SAFE_PATHS check: rule-providers in the rendered YAML are
	//    absolute paths under cfg.DataPlane.RuleSetsDir (e.g.
	//    /var/lib/turnout/mihomo/rule-sets/geosite-cn.mrs). Without this env var
	//    `mihomo -t` rejects them because they are outside the temp working
	//    dir we pass via `-d`. Granting read access to the real rule-sets dir
	//    via SAFE_PATHS avoids rewriting paths in the rendered bytes.
	safePaths := ""
	if cfg.DataPlane.RuleSetsDir != "" {
		safePaths = cfg.DataPlane.RuleSetsDir
	}

	// 3. mihomo -t: full YAML + provider-reference syntax check.
	mihomoCmd := exec.Command("/usr/local/bin/mihomo", "-d", tmpDir, "-t")
	if safePaths != "" {
		mihomoCmd.Env = append(os.Environ(), "SAFE_PATHS="+safePaths)
	}
	if cmdOut, err := mihomoCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("validate: mihomo -t failed: %w\n%s", err, cmdOut)
	}
	slog.Info("validate: mihomo -t passed")

	// 4. Configuration constraints.
	// TPROXY is the only supported data path: it preserves client source
	// IPs for per-terminal routing and /connections metadata. A 0/unset
	// tproxy_port would also make iproute.sh target port 0. Refuse it.
	if cfg.DataPlane.TProxyPort == 0 {
		return fmt.Errorf("validate: data_plane.tproxy_port must be > 0; set tproxy_port: 7893 in gateway.yaml")
	}
	for _, pool := range cfg.Pools {
		for _, tag := range pool.RuleSets {
			p := filepath.Join(cfg.DataPlane.RuleSetsDir, tag+".mrs")
			if _, err := os.Stat(p); err != nil {
				return fmt.Errorf("validate: pool %q rule_set %q: .mrs not found at %s — run scripts/stage.sh", pool.Name, tag, p)
			}
		}
		for _, rl := range pool.RuleLists {
			p := filepath.Join(cfg.DataPlane.RuleSetsDir, rl.Tag+".list")
			if _, err := os.Stat(p); err != nil {
				return fmt.Errorf("validate: pool %q rule_list %q: file not found at %s — run scripts/stage.sh", pool.Name, rl.Tag, p)
			}
		}
	}

	return nil
}

// loadLarkSecret reads the Lark webhook signing secret from disk. Returns
// "" when the file is missing — Notifier handles "no secret" gracefully
// (signature_required + empty secret = fail-closed). Whitespace trimmed.
func loadLarkSecret(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(bytesTrim(data))
}

// bytesTrim trims trailing whitespace from a secret read off disk.
// `echo "secret" > file` adds a newline that breaks Lark signing.
func bytesTrim(b []byte) []byte {
	end := len(b)
	for end > 0 {
		c := b[end-1]
		if c == '\n' || c == '\r' || c == ' ' || c == '\t' {
			end--
			continue
		}
		break
	}
	return b[:end]
}

// scorerPoolAdapter exposes nodescorer.Scorer's pool state in the minimal
// shape internal/watchdog needs (PoolStateSource).
//
// The indirection exists so the watchdog package does not import nodescorer:
// it would drag the whole scoring machinery (EWMA, HRW, probe history) into
// the watchdog's dependency graph and its tests, for three integers.
//
// Alive is counted over the routing pool when one has been computed, and over
// every scored node otherwise. The routing pool is the right denominator for
// a health signal: a node that is up but excluded from routing cannot carry
// proxied traffic, so counting it would report health the node does not have.
type scorerPoolAdapter struct{ s *nodescorer.Scorer }

func (a scorerPoolAdapter) GetSnapshot() watchdog.PoolSnapshot {
	snap := a.s.GetSnapshot()
	routing := make(map[string]bool, len(snap.RoutingPool))
	for _, tag := range snap.RoutingPool {
		routing[tag] = true
	}
	out := watchdog.PoolSnapshot{Qualified: snap.Qualified, Total: snap.Total}
	for _, n := range snap.Nodes {
		if snap.RoutingPool != nil && !routing[n.Name] {
			continue
		}
		if n.Alive {
			out.Alive++
		}
	}
	// Before the first scoring round RoutingPool is empty and Total is 0;
	// the watchdog treats that as skipped, so leave the zeroes as they are.
	return out
}

// emergencyToNotifyEvent maps a scorer EmergencyEvent into the user-facing
// notify.Event. Severity heuristics:
//   - evict / exhausted   → urgent (user impact: pool shrunk / cascade)
//   - promote             → done   (auto-recovery succeeded)
//   - clear               → info   (operator-driven)
func emergencyToNotifyEvent(ev nodescorer.EmergencyEvent) notify.Event {
	sev := notify.SeverityInfo
	subject := ev.Type
	switch ev.Type {
	case "evict", "exhausted":
		sev = notify.SeverityUrgent
		subject = "pool member auto-evicted: " + ev.Node
		if ev.Type == "exhausted" {
			subject = "emergency_promote_chain exhausted — pool shrunk"
		}
	case "promote":
		sev = notify.SeverityDone
		subject = "promoted from chain: " + ev.Node
	case "clear":
		sev = notify.SeverityInfo
		subject = "operator cleared emergency state"
	}
	return notify.Event{
		Time:     ev.At,
		Severity: sev,
		Type:     "scorer_" + ev.Type,
		Node:     ev.Node,
		Subject:  subject,
		Body:     ev.Reason,
	}
}

// transitionToNotifyEvent maps a PoolTransition into a notify.Event.
// This is what catches "机场飘" — auto K-gating decided to swap a pool
// member because EWMA scoring favored a candidate. info severity (not
// urgent: nothing's broken, system is doing its job), but ops should
// know so they can correlate with user reports.
//
// Bootstrap transitions (type="bootstrap", emitted on the first
// scoring round after a restart) are skipped — recorded for audit
// transparency but firing Lark on every redeploy is noise.
//
// Format for the Lark body uses Chinese plus arrows so the operator
// can see at a glance what changed without parsing prose:
//
//	▼ 剔除: <node>
//	▲ 新增: <node>
//
//	当前池 (K=8):
//	  ash/🇺🇸US-IEPL-01
//	  ...
//	  fishcloud/🇺🇸 美国03  ← 刚加入
//
//	原因: K-gating composite-score swap
func transitionToNotifyEvent(t nodescorer.PoolTransition) notify.Event {
	if t.Type == "bootstrap" {
		return notify.Event{} // suppressed — see Notifier.Emit
	}
	subject := buildTransitionSubject(t)
	return notify.Event{
		Time:     t.At,
		Severity: notify.SeverityInfo,
		Type:     "pool_" + t.Type,
		Subject:  subject,
		Body:     buildTransitionBody(t),
	}
}

// buildTransitionSubject is the one-line headline. For 1+1 swaps it
// reads "X 换 Y"; for asymmetric / multi-node it falls back to "+N -M".
func buildTransitionSubject(t nodescorer.PoolTransition) string {
	switch {
	case len(t.Added) == 1 && len(t.Removed) == 1:
		return "池变更: " + truncate(t.Removed[0], 32) + " → " + truncate(t.Added[0], 32)
	case len(t.Added) > 0 && len(t.Removed) == 0:
		return fmt.Sprintf("池新增 %d 个节点", len(t.Added))
	case len(t.Added) == 0 && len(t.Removed) > 0:
		return fmt.Sprintf("池剔除 %d 个节点", len(t.Removed))
	}
	return fmt.Sprintf("池变更: 新增 %d 剔除 %d", len(t.Added), len(t.Removed))
}

// buildTransitionBody is the detailed multi-line body shown under the
// subject. Includes added/removed list (with arrows), full new-pool
// listing (so ops doesn't need a second curl to see "what is the pool
// now"), and metadata (source, reason).
func buildTransitionBody(t nodescorer.PoolTransition) string {
	var b strings.Builder
	if len(t.Removed) > 0 {
		b.WriteString("▼ 剔除:\n")
		for _, n := range t.Removed {
			b.WriteString("  ")
			b.WriteString(n)
			b.WriteString("\n")
		}
	}
	if len(t.Added) > 0 {
		b.WriteString("▲ 新增:\n")
		for _, n := range t.Added {
			b.WriteString("  ")
			b.WriteString(n)
			b.WriteString("\n")
		}
	}
	addedSet := map[string]bool{}
	for _, n := range t.Added {
		addedSet[n] = true
	}
	if len(t.PoolAfter) > 0 {
		fmt.Fprintf(&b, "\n当前池 (%d 个):\n", len(t.PoolAfter))
		for _, n := range t.PoolAfter {
			b.WriteString("  ")
			b.WriteString(n)
			if addedSet[n] {
				b.WriteString("  ← 新")
			}
			b.WriteString("\n")
		}
	}
	if t.Reason != "" {
		fmt.Fprintf(&b, "\n触发: %s", t.Reason)
	}
	if t.Source != "" {
		fmt.Fprintf(&b, "\n来源: %s", t.Source)
	}
	return b.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
