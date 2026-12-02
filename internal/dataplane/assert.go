// assert.go — periodic data-path assertion + self-repair.
//
// Why this exists (upstream outage, 2026-08-12; ~1h43m of dead proxy traffic.
// The identifiers below are genericized, but the failure mechanism is verbatim
// because it is the reason every check in this file exists):
//
//   An unattended systemd upgrade restarted systemd-networkd.
//   networkd defaults ManageForeignRoutingPolicyRules=yes, which flushes every
//   policy rule not declared in a .network file EXCEPT rules with
//   "proto kernel". Our `ip rule add fwmark 0x44 lookup 101 pref 101` is
//   proto unspec, so it was deleted. Routing table 101 survived, because
//   networkd's foreign ROUTE cleanup is per-link and `lo` is unmanaged.
//
//   With the rule gone, TPROXY still marked packets and still set skb->sk,
//   but the post-TPROXY route lookup fell through to `main` -> the default
//   route -> RTN_UNICAST -> ip_forward. Packets left the box carrying the
//   client's source address and never reached mihomo's tproxy socket. In the
//   whole window only two destination classes still worked: the subnet
//   broadcast (RTN_BROADCAST from main) and the node's own address (RTN_LOCAL
//   from local) — 61 connections total, versus ~2700 per 10min before.
//
//   Nothing noticed for 103 minutes. /healthz was a hardcoded {"ok": true},
//   and engine_ok only pinged mihomo's clash API, which traverses no part of
//   the TPROXY path. turnout-nft.service is Type=oneshot +
//   RemainAfterExit=yes, so its ExecStart can never re-run on its own — it is
//   structurally unable to notice or repair the loss.
//
//   The bypass role makes this failure mode WORSE, not better: here the
//   post-TPROXY lookup falling through to the default route means the packet
//   is handed to the FIREWALL rather than dropped, so it looks like normal
//   egress to the client while every proxied flow silently fails to tunnel.
//
// The root cause is fixed on the node by
// /etc/systemd/networkd.conf.d/10-keep-turnout-rules.conf
// (ManageForeignRoutingPolicyRules=no). This file is the defence in depth:
// it re-asserts every 30s, so any future remover — a networkd restart on a
// node missing that conf, a dependency stop propagating ExecStop=iproute.sh
// down, or an operator mistake — is repaired within one interval instead of
// lasting until someone notices.
//
// Design notes:
//   - Repair is MINIMAL and targeted. We deliberately do NOT shell out to
//     `iproute.sh up`: that flushes and re-adds the TPROXY chain, which would
//     interrupt live traffic every time any single check failed. Each check
//     repairs only its own object.
//   - Repair still ALERTS. A silent self-heal would hide a recurring
//     remover and destroy the evidence that it is still happening.
//   - There is deliberately no "is client traffic flowing" check. One
//     existed (tproxy_flow, counting TProxy entries in mihomo /connections)
//     and was removed 2026-10-21: an idle segment and a broken path both
//     produce zero client connections, so it could not tell them apart, and
//     the gateway's own loopback connections (subscription fetches, scorer
//     probes) made it report "interception is not working" on an idle node.
//     Every failure it could catch is caught deterministically by the
//     object checks below.
//   - exec of ip/iptables rather than netlink: the repo has no netlink
//     dependency, and iproute.sh already defines these objects through the
//     same CLI, so the two agree by construction.
package dataplane

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TPROXY constants — must match deploy/node/iproute.sh. Divergence here
// means the asserter would "repair" objects into a shape iproute.sh then
// overwrites on the next turnout-nft start, so keep them in lockstep.
const (
	tproxyMark  = "0x44"
	tproxyTable = "101"
	// tproxyChainName is the iptables chain iproute.sh creates and jumps to.
	// Kept as a constant rather than a literal at each use because a typo in
	// the check path is silent: the check would report the jump missing
	// forever, and the repair path would append a rule pointing at a chain
	// that nothing creates.
	tproxyChainName = "TURNOUT_TPROXY"
)

// Check names, stable strings — they appear in /healthz output, in Lark
// alerts, and in notifications.log, so operators grep for them.
const (
	CheckIPRule         = "ip_rule_fwmark"
	CheckRouteLocal     = "route_table_local"
	CheckPreroutingJump = "prerouting_jump"
	// CheckChainRules asserts the TPROXY chain still holds the rules that do
	// the work. The first three prove a packet REACHES the chain; none proves
	// the chain DOES anything. An `iptables -F TURNOUT_TPROXY` (or any
	// ruleset reload that re-creates only the jump) leaves an empty chain:
	// traffic falls through, the post-TPROXY lookup hands it to the default
	// route, and it is given back to the firewall. Every other check passes.
	CheckChainRules = "tproxy_rules"
	// CheckTCPMTUProbing asserts RFC 4821 PLPMTUD (`net.ipv4.tcp_mtu_probing`)
	// is enabled so outbound TCP flows recover from upstream path-MTU black holes.
	CheckTCPMTUProbing = "tcp_mtu_probing"
	// CheckReturnRouteMTU asserts the default return route carries the configured
	// mtu and advmss so oversized TCP/UDP packets stay below upstream tunnel MTUs.
	CheckReturnRouteMTU = "return_route_mtu"
)

// CheckResult is one assertion's outcome.
type CheckResult struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	// Detail is human-facing context: what was expected, what was found.
	Detail string `json:"detail,omitempty"`
	// Repaired is true when the check failed and repair succeeded. The
	// check is still reported as not-OK for this round so the alert fires
	// and /healthz reflects that something was broken.
	Repaired bool `json:"repaired,omitempty"`
}

// Snapshot is the asserter's latest full result, read by /healthz.
type Snapshot struct {
	At      time.Time     `json:"at"`
	Healthy bool          `json:"healthy"`
	Checks  []CheckResult `json:"checks"`
}

// Asserter periodically verifies the TPROXY data path and repairs it.
type Asserter struct {
	clientSubnet string
	ingressIface string
	tproxyPort   int
	// dnsHijack mirrors data_plane.dns.hijack. When on, iproute.sh puts a
	// `tcp --dport 53 RETURN` ahead of the TPROXY rules so the nat chain can
	// DNAT TCP DNS instead of handing it to mihomo as an opaque flow. The
	// repair path needs the same fact or a rebuilt chain silently changes
	// that behaviour until the next turnout-nft restart.
	dnsHijack bool

	// Outbound PMTUD black-hole guard (optional, enabled via ConfigureOutboundMTU).
	pmtudGuard    bool
	returnGateway string
	returnIface   string
	returnMTU     int

	// Emit reports a check transition to the operator. Non-nil in
	// production (wired to notify.Notifier); nil-safe for tests.
	Emit func(subject, body string, urgent bool)

	mu   sync.RWMutex
	snap Snapshot
	// lastAlerted tracks per-check alert state so a persistent failure
	// alerts on transition rather than every 30s. Recovery also alerts.
	lastAlerted map[string]bool
	// runner executes ip/iptables. Swappable in tests.
	runner func(ctx context.Context, name string, args ...string) (string, error)
}

// NewAsserter builds an Asserter for the given data-path parameters.
// tproxyPort <= 0 or an empty clientSubnet disables the asserter entirely
// (returns nil) — those mean gateway.yaml has no TPROXY data path to
// assert, and asserting nothing is better than repairing into port 0.
func NewAsserter(clientSubnet, ingressIface string, tproxyPort int, dnsHijack bool) *Asserter {
	if clientSubnet == "" || tproxyPort <= 0 {
		return nil
	}
	if ingressIface == "" {
		ingressIface = "tun0"
	}
	return &Asserter{
		clientSubnet: clientSubnet,
		ingressIface: ingressIface,
		tproxyPort:   tproxyPort,
		dnsHijack:    dnsHijack,
		lastAlerted:  map[string]bool{},
		runner:       defaultRunner,
	}
}

// ConfigureOutboundMTU enables periodic enforcement of net.ipv4.tcp_mtu_probing
// and (when returnGateway != "" and returnMTU > 0) default-route mtu/advmss.
// These checks self-heal and emit alerts on drift, without flipping Snapshot.Healthy
// (so a quick MTU/sysctl repair never triggers a watchdog liveness failover).
func (a *Asserter) ConfigureOutboundMTU(returnGateway, returnIface string, returnMTU int) {
	a.pmtudGuard = true
	a.returnGateway = returnGateway
	a.returnIface = returnIface
	a.returnMTU = returnMTU
}

func defaultRunner(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

// Snapshot returns the most recent assertion result. Zero value (At
// zero) means no round has completed yet.
func (a *Asserter) Snapshot() Snapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.snap
}

// Run blocks, asserting every interval until ctx is cancelled. The first
// round runs immediately so a broken path is caught at startup rather
// than one interval later.
func (a *Asserter) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	a.once(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.once(ctx)
		}
	}
}

func (a *Asserter) once(ctx context.Context) {
	checks := []CheckResult{
		a.checkIPRule(ctx),
		a.checkRouteLocal(ctx),
		a.checkPreroutingJump(ctx),
		a.checkChainRules(ctx),
	}
	healthy := true
	for _, c := range checks {
		if !c.OK {
			healthy = false
		}
	}
	if a.pmtudGuard {
		checks = append(checks, a.checkTCPMTUProbing(ctx))
		if a.returnGateway != "" && a.returnMTU > 0 {
			checks = append(checks, a.checkReturnRouteMTU(ctx))
		}
	}
	a.mu.Lock()
	a.snap = Snapshot{At: time.Now(), Healthy: healthy, Checks: checks}
	a.mu.Unlock()

	// Alert on transitions only: a check that has been failing for an hour
	// should not emit 120 identical messages.
	for _, c := range checks {
		failing := !c.OK
		if failing && !a.lastAlerted[c.Name] {
			a.alert(c, true)
			a.lastAlerted[c.Name] = true
		} else if !failing && a.lastAlerted[c.Name] {
			a.alert(c, false)
			a.lastAlerted[c.Name] = false
		}
	}
}

func (a *Asserter) alert(c CheckResult, failing bool) {
	if a.Emit == nil {
		return
	}
	if failing {
		verb := "FAILED"
		if c.Repaired {
			verb = "FAILED and was auto-repaired"
		}
		urgent := true
		if (c.Name == CheckTCPMTUProbing || c.Name == CheckReturnRouteMTU) && c.Repaired {
			urgent = false
		}
		a.Emit(
			fmt.Sprintf("data path check %s: %s", c.Name, verb),
			// The repaired case is still urgent for TPROXY rules: something
			// removed a data-path object, and knowing it recurs is the point.
			c.Detail,
			urgent,
		)
		return
	}
	a.Emit(fmt.Sprintf("data path check %s: recovered", c.Name), c.Detail, false)
}

// checkIPRule asserts `ip rule` contains fwmark <mark> lookup <table>.
// This single assertion is the entire 2026-08-12 outage, with no false
// positives: the rule is either present or proxy traffic is dead.
func (a *Asserter) checkIPRule(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckIPRule}
	out, err := a.runner(ctx, "ip", "rule", "show")
	if err != nil {
		res.Detail = fmt.Sprintf("ip rule show failed: %v: %s", err, strings.TrimSpace(out))
		return res
	}
	if rulePresent(out, tproxyMark, tproxyTable) {
		res.OK = true
		res.Detail = fmt.Sprintf("fwmark %s lookup %s present", tproxyMark, tproxyTable)
		return res
	}
	res.Detail = fmt.Sprintf("fwmark %s lookup %s MISSING — proxy traffic is being forwarded out instead of delivered to mihomo", tproxyMark, tproxyTable)
	// Repair: add just the rule. pref 101 matches iproute.sh.
	if rout, rerr := a.runner(ctx, "ip", "rule", "add", "fwmark", tproxyMark,
		"lookup", tproxyTable, "pref", "101"); rerr != nil {
		res.Detail += fmt.Sprintf("; repair failed: %v: %s", rerr, strings.TrimSpace(rout))
	} else {
		res.Repaired = true
		res.Detail += "; re-added"
	}
	return res
}

// rulePresent reports whether `ip rule show` output contains a rule
// matching both the fwmark and the lookup table. Matching is per-line and
// requires both tokens: `ip rule show` prints marks in hex without the
// 0x prefix on some kernels ("fwmark 0x44" vs "fwmark 44"), so accept
// either spelling.
func rulePresent(out, mark, table string) bool {
	bare := strings.TrimPrefix(mark, "0x")
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, "lookup "+table) {
			continue
		}
		if strings.Contains(line, "fwmark "+mark) || strings.Contains(line, "fwmark "+bare) {
			return true
		}
	}
	return false
}

// checkRouteLocal asserts table <table> contains the local default route
// that makes the post-TPROXY lookup return RTN_LOCAL.
func (a *Asserter) checkRouteLocal(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckRouteLocal}
	out, err := a.runner(ctx, "ip", "route", "show", "table", tproxyTable)
	if err != nil {
		// An empty table exits non-zero on some iproute2 builds; treat as
		// missing rather than as an infrastructure error.
		res.Detail = fmt.Sprintf("table %s unreadable or empty: %v", tproxyTable, err)
	} else if strings.Contains(out, "local default") || strings.Contains(out, "local 0.0.0.0/0") {
		res.OK = true
		res.Detail = fmt.Sprintf("table %s has local default", tproxyTable)
		return res
	} else {
		res.Detail = fmt.Sprintf("table %s missing `local default dev lo`", tproxyTable)
	}
	if rout, rerr := a.runner(ctx, "ip", "route", "add", "local", "0.0.0.0/0",
		"dev", "lo", "table", tproxyTable); rerr != nil {
		res.Detail += fmt.Sprintf("; repair failed: %v: %s", rerr, strings.TrimSpace(rout))
	} else {
		res.Repaired = true
		res.Detail += "; re-added"
	}
	return res
}

// checkPreroutingJump asserts mangle PREROUTING still jumps client
// traffic into LEAP_TPROXY. Uses iptables-save rather than `nft list`:
// nft folds the TPROXY action into a comment, which previously caused a
// misread of intact rules as broken.
func (a *Asserter) checkPreroutingJump(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckPreroutingJump}
	out, err := a.runner(ctx, "iptables", "-t", "mangle", "-S", "PREROUTING")
	if err != nil {
		res.Detail = fmt.Sprintf("iptables -S PREROUTING failed: %v: %s", err, strings.TrimSpace(out))
		return res
	}
	// Match on the parts iproute.sh sets, not on exact argument order.
	// The chain name must equal tproxyChainName — if it drifts from
	// iproute.sh this check reports the jump as missing forever and the
	// repair path injects a rule pointing at a chain nothing creates.
	found := false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		if strings.Contains(l, "-j "+tproxyChainName) &&
			strings.Contains(l, "-i "+a.ingressIface) &&
			strings.Contains(l, "-s "+a.clientSubnet) {
			found = true
			break
		}
	}
	if found {
		res.OK = true
		res.Detail = fmt.Sprintf("PREROUTING -i %s -s %s -j %s present", a.ingressIface, a.clientSubnet, tproxyChainName)
		return res
	}
	res.Detail = fmt.Sprintf("PREROUTING jump for -i %s -s %s MISSING", a.ingressIface, a.clientSubnet)
	// Repair only the jump. If the chain itself is gone this add fails,
	// and that is the correct outcome: rebuilding the chain is
	// turnout-nft's job (iproute.sh up) and doing it here would flush live
	// state on a 30s timer.
	if rout, rerr := a.runner(ctx, "iptables", "-t", "mangle", "-A", "PREROUTING",
		"-i", a.ingressIface, "-s", a.clientSubnet, "-j", tproxyChainName); rerr != nil {
		res.Detail += fmt.Sprintf("; repair failed (chain may be gone — run `systemctl restart turnout-nft`): %v: %s",
			rerr, strings.TrimSpace(rout))
	} else {
		res.Repaired = true
		res.Detail += "; re-attached"
	}
	return res
}

// checkChainRules asserts the TPROXY chain holds the rules that actually
// intercept traffic: the local-destination RETURN and the TCP/UDP TPROXY
// rules. See CheckChainRules for why the jump alone is not enough.
//
// Repair is additive and order-preserving rather than a flush-and-rebuild:
// iproute.sh owns the canonical shape (including the TCP/53 RETURN for DNS
// hijack), and a flush on the 30s timer would drop live conntrack entries
// for no reason. The local RETURN is inserted at position 1 so it keeps
// precedence over anything already in the chain.
func (a *Asserter) checkChainRules(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckChainRules}
	out, err := a.runner(ctx, "iptables", "-t", "mangle", "-S", tproxyChainName)
	if err != nil {
		res.Detail = fmt.Sprintf("iptables -S %s failed: %v: %s", tproxyChainName, err, strings.TrimSpace(out))
		return res
	}

	onPort := "--on-port " + strconv.Itoa(a.tproxyPort)
	hasLocalReturn, hasDNSReturn, hasTCP, hasUDP := false, false, false, false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.Contains(l, "--dst-type LOCAL") && strings.Contains(l, "-j RETURN"):
			hasLocalReturn = true
		case strings.Contains(l, "-p tcp") && strings.Contains(l, "--dport 53") && strings.Contains(l, "-j RETURN"):
			hasDNSReturn = true
		case strings.Contains(l, "-p tcp") && strings.Contains(l, "-j TPROXY") && strings.Contains(l, onPort):
			hasTCP = true
		case strings.Contains(l, "-p udp") && strings.Contains(l, "-j TPROXY") && strings.Contains(l, onPort):
			hasUDP = true
		}
	}
	dnsOK := hasDNSReturn || !a.dnsHijack
	if hasLocalReturn && dnsOK && hasTCP && hasUDP {
		res.OK = true
		res.Detail = fmt.Sprintf("%s has local RETURN + tcp/udp TPROXY to :%d", tproxyChainName, a.tproxyPort)
		return res
	}

	var missing []string
	if !hasLocalReturn {
		missing = append(missing, "local-destination RETURN")
	}
	if !dnsOK {
		missing = append(missing, "tcp/53 RETURN")
	}
	if !hasTCP {
		missing = append(missing, "tcp TPROXY")
	}
	if !hasUDP {
		missing = append(missing, "udp TPROXY")
	}
	res.Detail = fmt.Sprintf("%s is missing %s — intercepted traffic falls through to the default route",
		tproxyChainName, strings.Join(missing, ", "))

	tprox := []string{"-j", "TPROXY", "--on-port", strconv.Itoa(a.tproxyPort),
		"--on-ip", "127.0.0.1", "--tproxy-mark", tproxyMark + "/" + tproxyMark}
	add := func(args ...string) error {
		rout, rerr := a.runner(ctx, "iptables", args...)
		if rerr != nil {
			res.Detail += fmt.Sprintf("; repair %v failed: %v: %s", args, rerr, strings.TrimSpace(rout))
		}
		return rerr
	}
	ok := true
	// Position 1 is the local RETURN, position 2 the DNS return; the TPROXY
	// rules must come after both, so insert the RETURNs at the head.
	if !hasLocalReturn {
		if add("-t", "mangle", "-I", tproxyChainName, "1",
			"-m", "addrtype", "--dst-type", "LOCAL", "-j", "RETURN") != nil {
			ok = false
		}
	}
	if !dnsOK {
		pos := "1"
		if hasLocalReturn {
			pos = "2"
		}
		if add("-t", "mangle", "-I", tproxyChainName, pos,
			"-p", "tcp", "--dport", "53", "-j", "RETURN") != nil {
			ok = false
		}
	}
	if !hasTCP {
		if add(append([]string{"-t", "mangle", "-A", tproxyChainName, "-p", "tcp"}, tprox...)...) != nil {
			ok = false
		}
	}
	if !hasUDP {
		if add(append([]string{"-t", "mangle", "-A", tproxyChainName, "-p", "udp", "!", "--dport", "53"}, tprox...)...) != nil {
			ok = false
		}
	}
	if ok {
		res.Repaired = true
		res.Detail += "; re-added"
	}
	return res
}

// checkTCPMTUProbing asserts net.ipv4.tcp_mtu_probing is non-zero (1 or 2).
func (a *Asserter) checkTCPMTUProbing(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckTCPMTUProbing}
	out, err := a.runner(ctx, "sysctl", "-n", "net.ipv4.tcp_mtu_probing")
	if err != nil {
		res.Detail = fmt.Sprintf("sysctl net.ipv4.tcp_mtu_probing failed: %v: %s", err, strings.TrimSpace(out))
		return res
	}
	val := strings.TrimSpace(out)
	if val == "1" || val == "2" {
		res.OK = true
		res.Detail = fmt.Sprintf("net.ipv4.tcp_mtu_probing=%s", val)
		return res
	}
	res.Detail = fmt.Sprintf("net.ipv4.tcp_mtu_probing=%s (want 1 or 2)", val)
	if rout, rerr := a.runner(ctx, "sysctl", "-w", "net.ipv4.tcp_mtu_probing=1"); rerr != nil {
		res.Detail += fmt.Sprintf("; repair failed: %v: %s", rerr, strings.TrimSpace(rout))
	} else {
		res.Repaired = true
		res.Detail += "; set to 1"
	}
	return res
}

// checkReturnRouteMTU asserts the active default route via returnGateway carries
// the configured mtu and advmss (= mtu - 40). Never overwrites a default route
// pointing at a different gateway.
func (a *Asserter) checkReturnRouteMTU(ctx context.Context) CheckResult {
	res := CheckResult{Name: CheckReturnRouteMTU}
	out, err := a.runner(ctx, "ip", "route", "show", "default")
	if err != nil {
		res.Detail = fmt.Sprintf("ip route show default failed: %v: %s", err, strings.TrimSpace(out))
		return res
	}
	var first string
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "default ") {
			first = l
			break
		}
	}
	if first == "" {
		res.Detail = "no default route present"
		return res
	}
	if !routeHasAttr(first, "via", a.returnGateway) {
		res.Detail = fmt.Sprintf("active default route does not point via %s (%s)", a.returnGateway, first)
		return res
	}
	wantMTU := strconv.Itoa(a.returnMTU)
	wantMSS := strconv.Itoa(a.returnMTU - 40)
	if routeHasAttr(first, "mtu", wantMTU) && routeHasAttr(first, "advmss", wantMSS) {
		res.OK = true
		res.Detail = fmt.Sprintf("default via %s mtu %s advmss %s", a.returnGateway, wantMTU, wantMSS)
		return res
	}
	res.Detail = fmt.Sprintf("default route missing mtu %s advmss %s (%s)", wantMTU, wantMSS, first)
	args := []string{"route", "replace", "default", "via", a.returnGateway}
	if a.returnIface != "" {
		args = append(args, "dev", a.returnIface)
	}
	args = append(args, "mtu", wantMTU, "advmss", wantMSS)
	if rout, rerr := a.runner(ctx, "ip", args...); rerr != nil {
		res.Detail += fmt.Sprintf("; repair failed: %v: %s", rerr, strings.TrimSpace(rout))
	} else {
		res.Repaired = true
		res.Detail += fmt.Sprintf("; applied mtu %s advmss %s", wantMTU, wantMSS)
	}
	return res
}

func routeHasAttr(line, key, val string) bool {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == key && fields[i+1] == val {
			return true
		}
	}
	return false
}
