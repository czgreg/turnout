// groups.go — proxy / proxy-groups assembly.
//
// The single biggest difference between mihomo and the sing-box renderer:
// no primary/backup split. ALL enabled subs' nodes pool into default-pool, a
// load-balance group with consistent-hashing strategy.
//
// Why: with sing-box urltest, exactly one node carries all traffic at a
// time — adding subscriptions only grows the candidate pool, not the
// load-bearing capacity. mihomo's load-balance + consistent-hashing makes
// every healthy node simultaneously active under different flows (each
// destination is hashed deterministically to a node).

package mihomo

import (
	"log/slog"
	"regexp"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

const (
	// defaultPool is the load-balance group of all NodePattern-matching nodes
	// across all enabled subscriptions. Receives all overseas traffic by
	// default. consistent-hashing keeps long-lived flows on a stable node.
	defaultPool = "default-pool"

	// pin is a manual selector — operator can PUT /proxies/pin to force
	// all "out"-routed traffic onto a single named node. Equivalent to
	// the watchdog's PUT /proxies/<sel> escape hatch verified in spike.
	pinSelector = "pin"

	// out is the top-level routing target: a selector with default-pool default.
	// Route rules send overseas traffic here; the selector decides which
	// underlying group/proxy actually carries it.
	outSelector = "out"

	// dnsOutSelector is the resolver egress. proxy_doh upstreams carry
	// `#dns-out` so the DoH/DoT dial transits the QUALIFIED routing set
	// (top-K) rather than default-pool. default-pool is a load-balancer over
	// every candidate — on 2026-10-24 its consistent hash sent
	// 1.1.1.1:443 to a candidate that could not reach it, and every
	// whitelisted lookup SERVFAILed until the process restarted onto a
	// different hash pick.
	dnsOutSelector = "dns-out"

	// probeOutSelector is a select group over every candidate node, flipped
	// one node at a time by nodescorer to run site-specific probes through
	// the turnout-probe listener.
	probeOutSelector = "probe-out"

	// probePort is the loopback HTTP listener nodescorer dials to probe
	// the node probe-out currently points at. 11081 (11080 is the turnout-
	// internal proxy that follows `out`).
	probePort = 11081
)

// buildProxies emits the `proxies:` array — one entry per node-bearing
// outbound. Internal types (selector, urltest, direct, block, dns) are
// dropped — mihomo synthesizes its own DIRECT/REJECT pseudo-proxies.
func (r *Renderer) buildProxies(outbounds []subscribe.Outbound) []map[string]any {
	out := make([]map[string]any, 0, len(outbounds))
	for _, o := range outbounds {
		if p := outboundToProxy(o); p != nil {
			// Bind each proxy's dials to the egress NIC.
			//
			// In the bypass role the host's default route points at the
			// FIREWALL (that is how unproxied traffic gets handed back — see
			// config.ReturnConfig). A proxy dial that follows the default
			// route would therefore leave for the firewall, which would send
			// it back to us, defeating the tunnel and burning a round trip on
			// every proxied flow. Pinning the outbound interface sends these
			// dials straight out to the internet instead.
			//
			// Applied here rather than inside outboundToProxy so that
			// function stays a pure protocol encoder — it is covered
			// field-by-field by proxies_golden_test.go, and giving it a
			// config dependency would make those fixtures carry routing
			// concerns that have nothing to do with protocol conversion.
			if r.node.EgressIface != "" {
				p["interface-name"] = r.node.EgressIface
			}
			out = append(out, p)
		}
	}
	return out
}

// buildProxyGroups emits the `proxy-groups:` array.
//
//	out (select)        : [default-pool, pin, DIRECT]
//	default-pool (load-bal)  : NodePattern-filtered subset of all parsed nodes,
//	                      strategy=consistent-hashing
//	pin (select)        : every NodePattern-matching node by name,
//	                      starts at the first as default, op-tunable via
//	                      PUT /proxies/pin
func (r *Renderer) buildProxyGroups(outbounds []subscribe.Outbound) []map[string]any {
	tags := nodeTags(outbounds)
	pool := r.defaultPoolMembers(outbounds)

	probeURL := r.cfg.URLTest.ProbeURL
	if probeURL == "" {
		probeURL = "http://www.gstatic.com/generate_204"
	}
	// HealthCheckInterval is the FAST/binary liveness signal — mihomo's
	// load-balance internally skips dead members on this cycle, no yaml
	// rerender needed. Falls back to the legacy URLTest.Interval (default
	// 3m) when HealthCheckInterval is unset, so older yamls keep working.
	intervalSec := int(r.cfg.URLTest.HealthCheckInterval.Seconds())
	if intervalSec <= 0 {
		intervalSec = int(r.cfg.URLTest.Interval.Seconds())
	}
	if intervalSec <= 0 {
		intervalSec = 30
	}

	if r.topology != nil {
		return r.takeoverGroups(outbounds, probeURL, intervalSec)
	}
	groups := []map[string]any{
		{
			"name": outSelector,
			"type": "select",
			// The pool sits first so default routing uses it; pin is only
			// reached via explicit PUT /proxies/out {name: pin}.
			"proxies": []string{defaultPool, pinSelector, "DIRECT"},
		},
		{
			"name":     defaultPool,
			"type":     "load-balance",
			"strategy": "consistent-hashing",
			"proxies":  pool,
			"url":      probeURL,
			"interval": intervalSec,
			"lazy":     false,
		},
		{
			"name":    pinSelector,
			"type":    "select",
			"proxies": pool,
		},
	}

	// Dedicated resolver egress (see dnsOutSelector). Members are the routing
	// set plus the default class's cross-subscription backups: perTerminalMembers
	// returns the scorer's top-K (or the candidate pool during bootstrap), and
	// the backups put another airport ingress inside the group. load-balance
	// rehashes away from a member whose alive bit goes false, but only onto
	// other members of THIS group — with a single-subscription routing set the
	// whole group shared one ingress, and every whitelisted lookup failed in
	// each ingress incident (630/238/171 failed dns-out dials, 2026-10-26/27).
	// lazy=true keeps the check cadence tied to actual DNS traffic.
	if dnsMembers := dnsOutMembers(r.perTerminalMembers(outbounds), r.presentBackups(BackupClassDefault, outbounds)); len(dnsMembers) > 0 {
		groups = append(groups, map[string]any{
			"name":     dnsOutSelector,
			"type":     "load-balance",
			"strategy": "consistent-hashing",
			"proxies":  dnsMembers,
			"url":      probeURL,
			"interval": intervalSec,
			"lazy":     true,
		})
	}

	// Build a presence set for all currently-available node tags. Used below
	// to filter stale poolMembers entries: nodescorer writes poolMembers
	// asynchronously; if a subscription is deleted between two scorer rounds,
	// poolMembers may still name nodes that are no longer in proxies:, causing
	// mihomo to reject the config with 400 "proxy not found".
	// (poolDispatchMembers performs the same intersection per pool.)

	// Named pools (openai-pool etc.) — one load-balance group each.
	// Class pools resolve their own candidate set (node_pattern) and may
	// emit per-terminal fallback groups; legacy pools stay subsets of
	// default-pool. An empty pool renders a DIRECT select stub so the rules
	// that reference it never dead-end (mihomo rejects empty groups).
	for _, p := range r.pools {
		members := r.poolDispatchMembers(p, tags, pool)
		if len(members) == 0 {
			slog.Warn("mihomo: named pool has no members — rendering DIRECT stub",
				"pool", p.Name, "node_pattern", p.NodePattern)
			groups = append(groups, map[string]any{
				"name":    p.Name,
				"type":    "select",
				"proxies": []string{"DIRECT"},
			})
			continue
		}
		groups = append(groups, map[string]any{
			"name":     p.Name,
			"type":     "load-balance",
			"strategy": "consistent-hashing",
			"proxies":  members,
			"url":      probeURL,
			"interval": intervalSec,
			"lazy":     false,
		})
		if p.PerTerminalEnabled() && r.node.ClientSubnet != "" {
			groups = append(groups, r.perTerminalFallbackGroupsFor(
				members, r.presentBackups(p.Name, outbounds), poolGroupPrefix(p.Name), probeURL, intervalSec,
				r.pinsForClass(p.Name, outbounds))...)
		}
	}

	// probe-out: a select group over EVERY candidate node. nodescorer
	// flips it one node at a time and runs site probes through the
	// turnout-probe listener (which is pinned to this group). Separate from
	// default-pool so probing never perturbs production routing.
	if r.probeListener {
		probeMembers := pool
		if len(tags) > 0 {
			probeMembers = tags // all node-bearing tags, not just pattern-matched
		}
		groups = append(groups, map[string]any{
			"name":    probeOutSelector,
			"type":    "select",
			"proxies": probeMembers,
		})
	}

	// Bootstrap edge case: empty pool (no subscribed outbounds yet — first
	// boot, --validate, or --render-once). Drop default-pool/pin/probe-out and
	// stub each named pool to a DIRECT-only `select` so that buildRules
	// references like `RULE-SET,geosite-openai,openai-pool` still resolve
	// and mihomo accepts the config. Rules transparently fall through to
	// DIRECT until the first subscription refresh re-renders with members.
	if len(pool) == 0 {
		out := []map[string]any{
			{
				"name":    outSelector,
				"type":    "select",
				"proxies": []string{"DIRECT"},
			},
			{
				// Keep the resolver group name resolvable so a
				// `#dns-out` upstream is not mistaken for an interface
				// name. With no nodes there is nothing to proxy through.
				"name":    dnsOutSelector,
				"type":    "select",
				"proxies": []string{"DIRECT"},
			},
		}
		// probe-out must exist whenever build() emits the probe listener:
		// its `proxy: probe-out` is a hard reference, and an empty pool is
		// exactly the bootstrap state (--render-once, or every subscription
		// failed). Without this stub the rendered config points at a group
		// that does not exist.
		if r.probeListener {
			out = append(out, map[string]any{
				"name":    probeOutSelector,
				"type":    "select",
				"proxies": []string{"DIRECT"},
			})
		}
		for _, p := range r.pools {
			out = append(out, map[string]any{
				"name":    p.Name,
				"type":    "select",
				"proxies": []string{"DIRECT"},
			})
		}
		return out
	}

	// Per-terminal fallback groups (fb-p-<hash>): one fallback group per
	// distinct [primary, secondary] pair drawn from HRW assignment. The
	// SRC-IP-CIDR / SRC-IP-SUFFIX rules in sub-rules.perterm route each
	// terminal to the group carrying its pair, and mihomo's fallback type
	// handles the alive-bit failover from primary to secondary when primary
	// dies. Empty list (e.g. fewer than 2 routing members) skips the
	// per-terminal groups entirely; rules.go's perterm logic already handles
	// the fallback to MATCH,default-pool in that case.
	//
	// Keying by pair rather than by terminal unit is what keeps the group
	// count at K(K-1) ordered pairs instead of one per bucket: mihomo runs
	// a health check for every group the instant the config is applied, so
	// a /16 with 1024 buckets × 2 classes used to fire ~4k dials per reload
	// and take 6-7s. See perterminal.go.
	if r.perTerminal && r.node.ClientSubnet != "" {
		fbGroups := r.perTerminalFallbackGroups(outbounds, probeURL, intervalSec)
		groups = append(groups, fbGroups...)
	}
	return groups
}

// buildListeners emits the `listeners:` array of loopback HTTP proxies whose
// traffic is pinned (via `proxy:`) to a group, bypassing the rule table:
//
//   - turnout-egress (always): pinned to `out`, so the API's egress probe
//     measures the exit the default class really uses. `out` exists in every
//     render, including the bootstrap DIRECT stub.
//   - turnout-probe (only when a pool gates on probes): pinned to probe-out.
//     nodescorer PUTs probe-out → <node>, then GETs the probe URLs through
//     probePort to read real status codes + cf-mitigated headers.
func (r *Renderer) buildListeners() []map[string]any {
	listeners := []map[string]any{
		{
			"name":   "turnout-egress",
			"type":   "http",
			"listen": "127.0.0.1",
			"port":   TurnoutEgressProbePort,
			"proxy":  outSelector,
		},
	}
	if r.probeListener {
		listeners = append(listeners, map[string]any{
			"name":   "turnout-probe",
			"type":   "http",
			"listen": "127.0.0.1",
			"port":   probePort,
			"proxy":  probeOutSelector,
		})
	}
	return listeners
}

// defaultPoolMembers computes the default-pool member tag list: the NodeScorer's
// qualifiedOverride (intersected with present tags) when set, else the
// NodePattern-filtered set, else all node tags. Shared by buildProxyGroups
// and buildRules (per-terminal slicing) so both see the same membership.
func (r *Renderer) defaultPoolMembers(outbounds []subscribe.Outbound) []string {
	tags := nodeTags(outbounds)
	var pool []string
	if len(r.qualifiedOverride) > 0 {
		tagSet := make(map[string]bool, len(tags))
		for _, t := range tags {
			tagSet[t] = true
		}
		for _, t := range r.qualifiedOverride {
			if tagSet[t] {
				pool = append(pool, t)
			}
		}
	}
	if len(pool) == 0 {
		pool = filterByPattern(tags, r.cfg.URLTest.NodePattern)
		if len(pool) == 0 {
			pool = tags
		}
	}
	return pool
}

// nodeTags returns the tags of all node-bearing outbounds, preserving order.
func nodeTags(outbounds []subscribe.Outbound) []string {
	tags := make([]string, 0, len(outbounds))
	for _, o := range outbounds {
		if outboundToProxy(o) == nil {
			continue
		}
		if t := o.Tag(); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}

// poolDispatchMembers resolves the member list a named pool should render.
// Priority:
//
//	scorer-selected members (r.poolMembers, intersected with tags present
//	in the current subscription set)
//	→ the pool's own node_pattern over all node tags
//	→ the global default-pool.
//
// The pattern fallback matters on the first render after a pattern change:
// the scorer has no members yet, but mihomo must still see the candidates in
// a probed group so it can url-test them and the scorer can rank them.
func (r *Renderer) poolDispatchMembers(p config.PoolConfig, tags, defaultPool []string) []string {
	baseline := defaultPool
	if p.NodePattern != "" {
		baseline = filterByPattern(tags, p.NodePattern)
	}
	wanted := r.poolMembers[p.Name]
	if len(wanted) == 0 {
		return baseline
	}
	present := make(map[string]bool, len(tags))
	for _, t := range tags {
		present[t] = true
	}
	out := make([]string, 0, len(wanted))
	for _, t := range wanted {
		if present[t] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return baseline
	}
	return out
}

// filterByPattern returns tags matching the given regex pattern. Empty
// pattern means "all tags pass". Invalid regex falls back to all tags
// (we prefer over-broad to silently emptying the pool — same call as
// sing-box renderer's applyNodePattern).
func filterByPattern(tags []string, pattern string) []string {
	if pattern == "" {
		return tags
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if re.MatchString(t) {
			out = append(out, t)
		}
	}
	return out
}
