package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Record is the subset of a healthwatch sample (health-*.jsonl) that the
// periodic check reads. Field names mirror cmd/healthwatch/record.go; the
// reader keeps its own copy so the two programs stay independently
// deployable.
type Record struct {
	TS       string         `json:"ts"`
	Health   HealthPart     `json:"health"`
	Watchdog *WatchdogPart  `json:"watchdog"`
	Lines    *LinesPart     `json:"lines"`
	Deploy   *DeployPart    `json:"deploy"`
	Pool     *PoolPart      `json:"pool"`
	Churn    *ChurnPart     `json:"churn"`
	Reload   ReloadPart     `json:"reload"`
	DNS      *DNSPart       `json:"dns"`
	Direct   map[string]int `json:"direct_dns"`
	Proxy    *ProxyPart     `json:"proxy"`
	Journal  JournalPart    `json:"journal"`
	Res      ResPart        `json:"resources"`
	Errors   []string       `json:"errors"`

	ts time.Time
}

type HealthPart struct {
	OK  bool   `json:"ok"`
	Err string `json:"err,omitempty"`
}

type WatchdogPart struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state,omitempty"`
}

type LinesPart struct {
	Mode        string `json:"mode"`
	Forwarder   string `json:"forwarder"`
	Conns       int64  `json:"conns"`
	HedgedDials int64  `json:"hedged_dials"`
	HedgedFirst int64  `json:"hedged_first"`
	AltWon      int64  `json:"alt_won"`
	BothDead    int64  `json:"both_dead"`
	Unhedged    int64  `json:"unhedged"`
	DialFails   int64  `json:"dial_fails"`
	Dead        int64  `json:"dead"`
	Slow        int64  `json:"slow"`
	NoResponse  int64  `json:"no_response"`
	WouldHedge  int64  `json:"would_hedge"`
	Reaped      int64  `json:"reaped"`
	Avoided     int    `json:"avoided"`
	Distress    int    `json:"distress"`
}

type DeployPart struct {
	GatewayVersion  string `json:"gateway_version,omitempty"`
	EngineVersion   string `json:"engine_version,omitempty"`
	Subscriptions   int    `json:"subscriptions,omitempty"`
	NodesParsed     int    `json:"nodes_parsed,omitempty"`
	Takeover        bool   `json:"takeover_enabled"`
	Generation      string `json:"generation,omitempty"`
	Units           int    `json:"units,omitempty"`
	ActiveUnits     int    `json:"active_units,omitempty"`
	RecoveringUnits int    `json:"recovering_units,omitempty"`
}

type PoolPart struct {
	Size          int  `json:"size"`
	KTarget       int  `json:"k_target"`
	KCurrent      int  `json:"k_current"`
	Tier1         int  `json:"tier1"`
	Eligible      int  `json:"eligible"`
	Total         int  `json:"total"`
	NodeCount     int  `json:"node_count"`
	SupplyLimited bool `json:"supply_limited"`
}

type ChurnPart struct {
	Interval int `json:"interval"`
}

type ReloadPart struct {
	ConfigChanged  bool `json:"config_changed"`
	FallbackGroups int  `json:"fallback_groups"`
	PerTermRules   int  `json:"perterm_rules"`
	HotReloads     int  `json:"hot_reloads"`
	HotReloadFails int  `json:"hot_reload_fails"`
}

type DNSPart struct {
	OK  bool   `json:"ok"`
	Ms  int    `json:"ms"`
	Err string `json:"err,omitempty"`
}

type ProxyPart struct {
	OK bool `json:"ok"`
}

type JournalPart struct {
	HotReloadFails int `json:"hot_reload_fails"`
	GatewayWarns   int `json:"gateway_warns"`
	GatewayErrors  int `json:"gateway_errors"`
	MihomoWarns    int `json:"mihomo_warns"`
	MihomoErrors   int `json:"mihomo_errors"`
	DNSFailures    int `json:"dns_failures"`
}

type ResPart struct {
	MihomoRSSMB  float64 `json:"mihomo_rss_mb"`
	GatewayRSSMB float64 `json:"gateway_rss_mb"`
	Load1        float64 `json:"load1"`
	MemAvailMB   int64   `json:"mem_available_mb"`
	DiskFreeMB   int64   `json:"disk_free_mb"`
}

// Check statuses.
const (
	StatusOK   = "ok"
	StatusWarn = "warn"
	StatusFail = "fail"
	StatusSkip = "skip"
)

// Check is one rule's verdict.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Verdict is one periodic check result; one JSON line lands in
// ops-YYYY-MM-DD.jsonl next to the healthwatch records.
type Verdict struct {
	TS       string         `json:"ts"`
	Result   string         `json:"result"` // pass | warn | fail
	Window   string         `json:"window"`
	Samples  int            `json:"samples"`
	Checks   []Check        `json:"checks"`
	Observed map[string]any `json:"observed,omitempty"`
}

// Options are the expectations the check judges against.
type Options struct {
	Window          time.Duration
	MinSamples      int
	MaxAge          time.Duration
	ExpectMode      string // "", "off", "observe", "hedge"
	ExpectForwarder string
	ExpectTakeover  bool
}

func (o Options) withDefaults() Options {
	if o.Window <= 0 {
		o.Window = 15 * time.Minute
	}
	if o.MinSamples <= 0 {
		o.MinSamples = 5
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 3 * time.Minute
	}
	return o
}

type checker struct {
	checks []Check
	result string
}

func newChecker() *checker { return &checker{result: "pass"} }

func (c *checker) add(name, status, format string, args ...any) {
	c.checks = append(c.checks, Check{Name: name, Status: status, Detail: fmt.Sprintf(format, args...)})
	switch status {
	case StatusFail:
		c.result = "fail"
	case StatusWarn:
		if c.result != "fail" {
			c.result = "warn"
		}
	}
}

// Evaluate judges the samples (sorted oldest first) against opt.
func Evaluate(recs []Record, opt Options, now time.Time) Verdict {
	opt = opt.withDefaults()
	k := newChecker()
	v := Verdict{
		TS:       now.Format(time.RFC3339),
		Window:   opt.Window.String(),
		Samples:  len(recs),
		Observed: map[string]any{},
	}

	if !checkSampler(k, recs, opt, now) {
		v.Result = k.result
		v.Checks = k.checks
		return v
	}
	last := recs[len(recs)-1]

	checkHealth(k, recs)
	checkWatchdog(k, recs)
	checkEngine(k, recs, opt)
	checkLines(k, recs)
	checkTakeover(k, last, opt)
	checkPool(k, last)
	checkDNS(k, recs, last)
	checkDirect(k, recs)
	checkProxy(k, recs)
	checkReload(k, recs, last)
	checkResources(k, last)

	// Observed facts, kept in the verdict so a history read needs no second
	// lookup. No client addresses, destinations or credentials appear here.
	if last.Lines != nil {
		v.Observed["mode"] = last.Lines.Mode
		v.Observed["forwarder"] = last.Lines.Forwarder
		v.Observed["lines_increments"] = map[string]int64{
			"conns":        increments(recs, func(l *LinesPart) int64 { return l.Conns }),
			"hedged_dials": increments(recs, func(l *LinesPart) int64 { return l.HedgedDials }),
			"hedged_first": increments(recs, func(l *LinesPart) int64 { return l.HedgedFirst }),
			"alt_won":      increments(recs, func(l *LinesPart) int64 { return l.AltWon }),
			"both_dead":    increments(recs, func(l *LinesPart) int64 { return l.BothDead }),
			"would_hedge":  increments(recs, func(l *LinesPart) int64 { return l.WouldHedge }),
			"reaped":       increments(recs, func(l *LinesPart) int64 { return l.Reaped }),
		}
	}
	if last.Deploy != nil {
		v.Observed["gateway_version"] = last.Deploy.GatewayVersion
		v.Observed["engine_version"] = last.Deploy.EngineVersion
		v.Observed["subscriptions"] = last.Deploy.Subscriptions
		v.Observed["nodes_parsed"] = last.Deploy.NodesParsed
		v.Observed["takeover_generation"] = last.Deploy.Generation
		v.Observed["takeover_active_units"] = last.Deploy.ActiveUnits
		v.Observed["takeover_recovering_units"] = last.Deploy.RecoveringUnits
	}
	if last.Pool != nil {
		v.Observed["pool_size"] = last.Pool.Size
		v.Observed["pool_eligible"] = last.Pool.Eligible
	}
	v.Observed["journal_mihomo_errors"] = sumJournal(recs, func(j *JournalPart) int { return j.MihomoErrors })
	v.Observed["journal_mihomo_warns"] = sumJournal(recs, func(j *JournalPart) int { return j.MihomoWarns })
	v.Observed["journal_gateway_warns"] = sumJournal(recs, func(j *JournalPart) int { return j.GatewayWarns })

	v.Result = k.result
	v.Checks = k.checks
	return v
}

func checkSampler(k *checker, recs []Record, opt Options, now time.Time) bool {
	if len(recs) == 0 {
		k.add("sampler", StatusFail, "no healthwatch samples in the last %s — is turnout-healthwatch running?", opt.Window)
		return false
	}
	last := recs[len(recs)-1]
	age := now.Sub(last.ts)
	if age > opt.MaxAge {
		k.add("sampler", StatusFail, "latest sample is %s old (limit %s) — turnout-healthwatch is not sampling", age.Round(time.Second), opt.MaxAge)
		return false
	}
	if len(recs) < opt.MinSamples {
		k.add("sampler", StatusFail, "only %d sample(s) in the last %s (need %d)", len(recs), opt.Window, opt.MinSamples)
		return false
	}
	gaps := 0
	for i := 1; i < len(recs); i++ {
		if recs[i].ts.Sub(recs[i-1].ts) > opt.MaxAge {
			gaps++
		}
	}
	if gaps > 0 {
		k.add("sampler", StatusWarn, "%d sampling gap(s) longer than %s in window; latest %s ago", gaps, opt.MaxAge, age.Round(time.Second))
		return true
	}
	k.add("sampler", StatusOK, "%d samples, latest %s ago", len(recs), age.Round(time.Second))
	return true
}

func checkHealth(k *checker, recs []Record) {
	last := recs[len(recs)-1]
	bad := 0
	for _, r := range recs[:len(recs)-1] {
		if !r.Health.OK {
			bad++
		}
	}
	if !last.Health.OK {
		detail := "healthz failed"
		if last.Health.Err != "" {
			detail = "healthz: " + last.Health.Err
		}
		k.add("health", StatusFail, "%s", detail)
		return
	}
	if bad > 0 {
		k.add("health", StatusWarn, "healthy now, %d earlier sample(s) unhealthy in window", bad)
		return
	}
	k.add("health", StatusOK, "healthy in all %d samples", len(recs))
}

func checkWatchdog(k *checker, recs []Record) {
	last := recs[len(recs)-1]
	if last.Watchdog == nil {
		k.add("watchdog", StatusWarn, "watchdog status not recorded")
		return
	}
	if !last.Watchdog.Enabled {
		k.add("watchdog", StatusWarn, "watchdog disabled")
		return
	}
	if last.Watchdog.State != "healthy" {
		k.add("watchdog", StatusFail, "state=%s (expected healthy)", dash(last.Watchdog.State))
		return
	}
	bad := 0
	for _, r := range recs[:len(recs)-1] {
		if r.Watchdog != nil && r.Watchdog.Enabled && r.Watchdog.State != "healthy" {
			bad++
		}
	}
	if bad > 0 {
		k.add("watchdog", StatusWarn, "healthy now, %d earlier sample(s) not healthy", bad)
		return
	}
	k.add("watchdog", StatusOK, "healthy in all %d samples", len(recs))
}

func checkEngine(k *checker, recs []Record, opt Options) {
	last := recs[len(recs)-1]
	if last.Lines == nil {
		if opt.ExpectMode != "" {
			k.add("engine", StatusFail, "no line report from /turnout/lines, but mode %q is expected — embedded forwarder not reporting", opt.ExpectMode)
		} else {
			k.add("engine", StatusSkip, "no line report (stock engine, or embedded forwarder not reporting)")
		}
		return
	}
	l := last.Lines
	var problems []string
	if l.Forwarder == "" {
		problems = append(problems, "forwarder version empty")
	}
	if opt.ExpectForwarder != "" && l.Forwarder != opt.ExpectForwarder {
		problems = append(problems, fmt.Sprintf("forwarder %s != expected %s", l.Forwarder, opt.ExpectForwarder))
	}
	if opt.ExpectMode != "" && l.Mode != opt.ExpectMode {
		problems = append(problems, fmt.Sprintf("mode %q != expected %q", l.Mode, opt.ExpectMode))
	}
	switch l.Mode {
	case "off", "observe", "hedge":
	default:
		problems = append(problems, fmt.Sprintf("unknown mode %q", l.Mode))
	}
	gw, eng := "", ""
	if last.Deploy != nil {
		gw, eng = last.Deploy.GatewayVersion, last.Deploy.EngineVersion
	}
	detail := fmt.Sprintf("mode=%s forwarder=%s gateway=%s engine=%s",
		dash(l.Mode), dash(l.Forwarder), dash(gw), dash(eng))
	if len(problems) > 0 {
		k.add("engine", StatusFail, "%s (%s)", strings.Join(problems, "; "), detail)
		return
	}
	var warns []string
	missing := 0
	for _, r := range recs[:len(recs)-1] {
		if r.Lines == nil {
			missing++
		}
	}
	if missing > 0 {
		warns = append(warns, fmt.Sprintf("%d earlier sample(s) without line report", missing))
	}
	if gw != "" && l.Forwarder != "" && gw != l.Forwarder {
		warns = append(warns, fmt.Sprintf("gateway %s and forwarder %s differ", gw, l.Forwarder))
	}
	if last.Deploy == nil {
		warns = append(warns, "gateway/engine state not recorded")
	}
	if len(warns) > 0 {
		k.add("engine", StatusWarn, "%s — %s", detail, strings.Join(warns, "; "))
		return
	}
	k.add("engine", StatusOK, "%s", detail)
}

type lineCounter struct {
	name string
	get  func(*LinesPart) int64
}

// Cumulative counters on the line report. Conns is the denominator; every
// other one is an event count.
var lineCounters = []lineCounter{
	{"conns", func(l *LinesPart) int64 { return l.Conns }},
	{"hedged_dials", func(l *LinesPart) int64 { return l.HedgedDials }},
	{"hedged_first", func(l *LinesPart) int64 { return l.HedgedFirst }},
	{"alt_won", func(l *LinesPart) int64 { return l.AltWon }},
	{"both_dead", func(l *LinesPart) int64 { return l.BothDead }},
	{"unhedged", func(l *LinesPart) int64 { return l.Unhedged }},
	{"dial_fails", func(l *LinesPart) int64 { return l.DialFails }},
	{"dead", func(l *LinesPart) int64 { return l.Dead }},
	{"slow", func(l *LinesPart) int64 { return l.Slow }},
	{"no_response", func(l *LinesPart) int64 { return l.NoResponse }},
	{"would_hedge", func(l *LinesPart) int64 { return l.WouldHedge }},
	{"reaped", func(l *LinesPart) int64 { return l.Reaped }},
}

// increments sums how much a cumulative counter grew across the window.
// Counters reset when the forwarder restarts; a drop counts the new value.
func increments(recs []Record, get func(*LinesPart) int64) int64 {
	var total, prev int64
	seen := false
	for _, r := range recs {
		if r.Lines == nil {
			continue
		}
		cur := get(r.Lines)
		if seen {
			if cur >= prev {
				total += cur - prev
			} else {
				total += cur
			}
		}
		prev = cur
		seen = true
	}
	return total
}

func checkLines(k *checker, recs []Record) {
	last := recs[len(recs)-1]
	if last.Lines == nil {
		k.add("lines", StatusSkip, "no line report")
		return
	}
	l := last.Lines
	inc := func(name string) int64 {
		for _, c := range lineCounters {
			if c.name == name {
				return increments(recs, c.get)
			}
		}
		return 0
	}
	hedgeActivity := inc("hedged_dials") + inc("hedged_first") + inc("alt_won") + inc("both_dead") + inc("reaped")

	switch l.Mode {
	case "off":
		var active []string
		for _, c := range lineCounters {
			if d := increments(recs, c.get); d != 0 {
				active = append(active, fmt.Sprintf("%s+%d", c.name, d))
			}
		}
		if len(active) > 0 {
			k.add("lines", StatusFail, "off mode must not hedge, reap or count: activity in window %s", strings.Join(active, " "))
			return
		}
		var residual []string
		for _, c := range lineCounters {
			if v := c.get(l); v != 0 {
				residual = append(residual, fmt.Sprintf("%s=%d", c.name, v))
			}
		}
		if len(residual) > 0 {
			k.add("lines", StatusWarn, "off mode, no activity in window, but cumulative counters are non-zero (from before window): %s", strings.Join(residual, " "))
			return
		}
		k.add("lines", StatusOK, "off mode: no hedging, reaping or counting in window")

	case "observe":
		if hedgeActivity > 0 {
			k.add("lines", StatusFail, "observe mode must not hedge or reap: activity hedged_dials+%d hedged_first+%d alt_won+%d both_dead+%d reaped+%d",
				inc("hedged_dials"), inc("hedged_first"), inc("alt_won"), inc("both_dead"), inc("reaped"))
			return
		}
		conns, would := inc("conns"), inc("would_hedge")
		detail := fmt.Sprintf("observe: conns+%d would_hedge+%d dial_fails+%d dead+%d slow+%d no_response+%d avoided=%d distress=%d",
			conns, would, inc("dial_fails"), inc("dead"), inc("slow"), inc("no_response"), l.Avoided, l.Distress)
		if l.Distress > 0 {
			k.add("lines", StatusWarn, "%s; %d pair(s) distressed", detail, l.Distress)
			return
		}
		if conns > 0 && float64(would)/float64(conns) > 0.10 {
			k.add("lines", StatusWarn, "%s; would_hedge is %.1f%% of conns (healthy ~1%%) — raise delay_min_ms before enabling hedge",
				detail, 100*float64(would)/float64(conns))
			return
		}
		k.add("lines", StatusOK, "%s", detail)

	case "hedge":
		conns := inc("conns")
		hedged := inc("hedged_dials") + inc("hedged_first")
		alt := inc("alt_won")
		both := inc("both_dead")
		detail := fmt.Sprintf("hedge: conns+%d hedged+%d alt_won+%d both_dead+%d reaped+%d avoided=%d distress=%d",
			conns, hedged, alt, both, inc("reaped"), l.Avoided, l.Distress)
		if l.Distress > 0 {
			k.add("lines", StatusWarn, "%s; %d pair(s) distressed now", detail, l.Distress)
			return
		}
		if both > 0 {
			k.add("lines", StatusWarn, "%s; both lines failed for %d connection(s) in window", detail, both)
			return
		}
		if conns > 0 && float64(hedged)/float64(conns) > 0.10 {
			k.add("lines", StatusWarn, "%s; hedged %.1f%% of conns (healthy ~1%%) — raise delay_min_ms", detail, 100*float64(hedged)/float64(conns))
			return
		}
		k.add("lines", StatusOK, "%s", detail)

	default:
		k.add("lines", StatusSkip, "mode %q has no counter rules", dash(l.Mode))
	}
}

func checkTakeover(k *checker, last Record, opt Options) {
	if last.Deploy == nil {
		k.add("takeover", StatusWarn, "takeover state not recorded")
		return
	}
	d := last.Deploy
	if !opt.ExpectTakeover {
		k.add("takeover", StatusSkip, "enabled=%v (not expected)", d.Takeover)
		return
	}
	if !d.Takeover {
		k.add("takeover", StatusFail, "takeover disabled (expected enabled)")
		return
	}
	if d.ActiveUnits <= 0 {
		k.add("takeover", StatusFail, "takeover enabled but active_units=0 (generation %s)", dash(d.Generation))
		return
	}
	detail := fmt.Sprintf("enabled, active_units=%d/%d recovering=%d generation=%s",
		d.ActiveUnits, d.Units, d.RecoveringUnits, dash(d.Generation))
	if d.RecoveringUnits > 2 {
		k.add("takeover", StatusWarn, "%s; recovering units above 2", detail)
		return
	}
	k.add("takeover", StatusOK, "%s", detail)
}

func checkPool(k *checker, last Record) {
	if last.Pool == nil {
		k.add("pool", StatusFail, "pool status unavailable")
		return
	}
	p := last.Pool
	if p.Size <= 0 {
		k.add("pool", StatusFail, "pool size 0 (eligible %d total %d nodes %d)", p.Eligible, p.Total, p.NodeCount)
		return
	}
	if p.Eligible <= 0 || p.NodeCount <= 0 {
		k.add("pool", StatusFail, "pool has size %d but eligible %d nodes %d", p.Size, p.Eligible, p.NodeCount)
		return
	}
	detail := fmt.Sprintf("size=%d k_target=%d eligible=%d total=%d nodes=%d", p.Size, p.KTarget, p.Eligible, p.Total, p.NodeCount)
	if p.Size < p.KTarget {
		k.add("pool", StatusWarn, "%s; size below k_target", detail)
		return
	}
	k.add("pool", StatusOK, "%s", detail)
}

func checkDNS(k *checker, recs []Record, last Record) {
	var total, ok int
	for _, r := range recs {
		if r.DNS == nil {
			continue
		}
		total++
		if r.DNS.OK {
			ok++
		}
	}
	if total == 0 {
		k.add("dns", StatusSkip, "no DNS probe samples")
		return
	}
	if last.DNS != nil && strings.Contains(strings.ToLower(last.DNS.Err), "no dns listener") {
		k.add("dns", StatusSkip, "no DNS listener configured on this node")
		return
	}
	rate := float64(ok) / float64(total)
	detail := fmt.Sprintf("%d/%d probes ok", ok, total)
	switch {
	case rate < 0.80:
		k.add("dns", StatusFail, "%s (below 80%%)", detail)
	case rate < 0.95:
		k.add("dns", StatusWarn, "%s (below 95%%)", detail)
	default:
		k.add("dns", StatusOK, "%s", detail)
	}
}

func checkDirect(k *checker, recs []Record) {
	const addr = "1.1.1.1:853"
	var total, ok int
	for _, r := range recs {
		ms, present := r.Direct[addr]
		if !present {
			continue
		}
		total++
		if ms >= 0 {
			ok++
		}
	}
	if total == 0 {
		k.add("direct", StatusSkip, "no direct probe samples")
		return
	}
	rate := float64(ok) / float64(total)
	detail := fmt.Sprintf("direct %s %d/%d ok", addr, ok, total)
	switch {
	case rate < 0.50:
		k.add("direct", StatusFail, "%s (below 50%%)", detail)
	case rate < 0.90:
		k.add("direct", StatusWarn, "%s (below 90%%)", detail)
	default:
		k.add("direct", StatusOK, "%s", detail)
	}
}

func checkProxy(k *checker, recs []Record) {
	var total, ok int
	for _, r := range recs {
		if r.Proxy == nil {
			continue
		}
		total++
		if r.Proxy.OK {
			ok++
		}
	}
	if total == 0 {
		k.add("proxy", StatusSkip, "no proxy probe samples")
		return
	}
	rate := float64(ok) / float64(total)
	detail := fmt.Sprintf("proxy probe %d/%d ok", ok, total)
	switch {
	case rate < 0.70:
		k.add("proxy", StatusFail, "%s (below 70%%)", detail)
	case rate < 0.90:
		k.add("proxy", StatusWarn, "%s (below 90%%)", detail)
	default:
		k.add("proxy", StatusOK, "%s", detail)
	}
}

func sumJournal(recs []Record, get func(*JournalPart) int) int {
	total := 0
	for _, r := range recs {
		total += get(&r.Journal)
	}
	return total
}

func checkReload(k *checker, recs []Record, last Record) {
	hotFails := sumJournal(recs, func(j *JournalPart) int { return j.HotReloadFails })
	gwErrors := sumJournal(recs, func(j *JournalPart) int { return j.GatewayErrors })
	dnsFails := sumJournal(recs, func(j *JournalPart) int { return j.DNSFailures })

	var fails, warns []string
	if hotFails > 0 {
		fails = append(fails, fmt.Sprintf("%d hot reload failure(s)", hotFails))
	}
	if gwErrors > 10 {
		fails = append(fails, fmt.Sprintf("%d gateway error log line(s)", gwErrors))
	} else if gwErrors > 0 {
		warns = append(warns, fmt.Sprintf("%d gateway error log line(s)", gwErrors))
	}
	if dnsFails > 0 {
		warns = append(warns, fmt.Sprintf("%d DNS resolve failure(s)", dnsFails))
	}
	for _, fg := range []struct {
		name  string
		value int
		get   func(ReloadPart) int
	}{
		{"fallback_groups", last.Reload.FallbackGroups, func(r ReloadPart) int { return r.FallbackGroups }},
		{"perterm_rules", last.Reload.PerTermRules, func(r ReloadPart) int { return r.PerTermRules }},
	} {
		if fg.value > 0 {
			continue
		}
		any := false
		for _, r := range recs {
			if fg.get(r.Reload) > 0 {
				any = true
				break
			}
		}
		if any {
			warns = append(warns, fmt.Sprintf("%s=0 in latest sample (gateway just restarted?)", fg.name))
		} else {
			fails = append(fails, fmt.Sprintf("rendered config has %s=0", fg.name))
		}
	}
	detail := fmt.Sprintf("hot_reload_fails=%d gateway_errors=%d dns_failures=%d fallback_groups=%d perterm_rules=%d",
		hotFails, gwErrors, dnsFails, last.Reload.FallbackGroups, last.Reload.PerTermRules)
	switch {
	case len(fails) > 0:
		k.add("reload", StatusFail, "%s (%s)", strings.Join(fails, "; "), detail)
	case len(warns) > 0:
		k.add("reload", StatusWarn, "%s (%s)", strings.Join(warns, "; "), detail)
	default:
		k.add("reload", StatusOK, "%s", detail)
	}
}

func checkResources(k *checker, last Record) {
	r := last.Res
	if r.MihomoRSSMB <= 0 && r.GatewayRSSMB <= 0 && r.DiskFreeMB <= 0 {
		k.add("resources", StatusWarn, "resource metrics missing from latest sample")
		return
	}
	var fails, warns []string
	if r.GatewayRSSMB > 2048 {
		fails = append(fails, fmt.Sprintf("gateway rss %.0f MB > 2048 MB", r.GatewayRSSMB))
	} else if r.GatewayRSSMB > 1024 {
		warns = append(warns, fmt.Sprintf("gateway rss %.0f MB > 1024 MB", r.GatewayRSSMB))
	}
	if r.MihomoRSSMB > 4096 {
		fails = append(fails, fmt.Sprintf("mihomo rss %.0f MB > 4096 MB", r.MihomoRSSMB))
	} else if r.MihomoRSSMB > 2048 {
		warns = append(warns, fmt.Sprintf("mihomo rss %.0f MB > 2048 MB", r.MihomoRSSMB))
	}
	if r.DiskFreeMB > 0 && r.DiskFreeMB < 500 {
		fails = append(fails, fmt.Sprintf("disk free %d MB < 500 MB", r.DiskFreeMB))
	} else if r.DiskFreeMB > 0 && r.DiskFreeMB < 2000 {
		warns = append(warns, fmt.Sprintf("disk free %d MB < 2000 MB", r.DiskFreeMB))
	}
	if r.MemAvailMB > 0 && r.MemAvailMB < 128 {
		fails = append(fails, fmt.Sprintf("memory available %d MB < 128 MB", r.MemAvailMB))
	} else if r.MemAvailMB > 0 && r.MemAvailMB < 512 {
		warns = append(warns, fmt.Sprintf("memory available %d MB < 512 MB", r.MemAvailMB))
	}
	if r.Load1 > 8 {
		warns = append(warns, fmt.Sprintf("load1 %.2f > 8", r.Load1))
	}
	detail := fmt.Sprintf("mihomo rss %.0f MB, gateway rss %.0f MB, load %.2f, mem avail %d MB, disk free %d MB",
		r.MihomoRSSMB, r.GatewayRSSMB, r.Load1, r.MemAvailMB, r.DiskFreeMB)
	switch {
	case len(fails) > 0:
		k.add("resources", StatusFail, "%s (%s)", strings.Join(fails, "; "), detail)
	case len(warns) > 0:
		k.add("resources", StatusWarn, "%s (%s)", strings.Join(warns, "; "), detail)
	default:
		k.add("resources", StatusOK, "%s", detail)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func loadRecords(dir string, window time.Duration, now time.Time) ([]Record, error) {
	cutoff := now.Add(-window)
	files, err := filepath.Glob(filepath.Join(dir, "health-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Record
	for _, path := range files {
		day, derr := time.ParseInLocation("2006-01-02",
			strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "health-"), ".jsonl"), time.Local)
		if derr == nil && day.Add(24*time.Hour).Before(cutoff) {
			continue
		}
		recs, err := readFile(path, cutoff, now)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ts.Before(out[j].ts) })
	return out, nil
}

func readFile(path string, cutoff, now time.Time) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var rec Record
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		ts, err := time.Parse(time.RFC3339, rec.TS)
		if err != nil || ts.Before(cutoff) || ts.After(now.Add(2*time.Minute)) {
			continue
		}
		rec.ts = ts
		out = append(out, rec)
	}
	return out, sc.Err()
}
