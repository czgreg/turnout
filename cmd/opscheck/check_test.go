package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var baseNow = time.Date(2026, 12, 24, 16, 0, 0, 0, time.Local)

func baseRecord(ts time.Time) Record {
	return Record{
		TS:       ts.Format(time.RFC3339),
		ts:       ts,
		Health:   HealthPart{OK: true},
		Watchdog: &WatchdogPart{Enabled: true, State: "healthy"},
		Lines:    &LinesPart{Mode: "off", Forwarder: "a69f439"},
		Deploy: &DeployPart{
			GatewayVersion: "a69f439", EngineVersion: "v1.19.26",
			Subscriptions: 4, NodesParsed: 185, Takeover: true,
			Generation: "ta-gen-x", Units: 2048, ActiveUnits: 10,
		},
		Pool:   &PoolPart{Size: 73, KTarget: 73, KCurrent: 73, Tier1: 72, Eligible: 72, Total: 73, NodeCount: 185},
		Reload: ReloadPart{FallbackGroups: 198, PerTermRules: 2048},
		DNS:    &DNSPart{OK: true, Ms: 107},
		Direct: map[string]int{"1.1.1.1:443": -1, "1.1.1.1:853": 180, "8.8.8.8:443": -1},
		Proxy:  &ProxyPart{OK: true},
		Res:    ResPart{MihomoRSSMB: 230, GatewayRSSMB: 30, Load1: 0.3, MemAvailMB: 2500, DiskFreeMB: 38000},
	}
}

// series builds n samples one minute apart ending 20s before baseNow, with
// every check initially green. mutate may change sample i.
func series(n int, mutate func(i int, r *Record)) []Record {
	out := make([]Record, n)
	for i := range out {
		ts := baseNow.Add(-time.Duration(n-1-i)*time.Minute - 20*time.Second)
		r := baseRecord(ts)
		if mutate != nil {
			mutate(i, &r)
		}
		out[i] = r
	}
	return out
}

func testOpts() Options {
	return Options{
		Window:          15 * time.Minute,
		MinSamples:      5,
		MaxAge:          3 * time.Minute,
		ExpectMode:      "off",
		ExpectForwarder: "a69f439",
		ExpectTakeover:  true,
	}
}

func statusOf(t *testing.T, v Verdict, name string) string {
	t.Helper()
	for _, c := range v.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	t.Fatalf("no %q check in verdict: %+v", name, v.Checks)
	return ""
}

func detailOf(t *testing.T, v Verdict, name string) string {
	t.Helper()
	for _, c := range v.Checks {
		if c.Name == name {
			return c.Detail
		}
	}
	t.Fatalf("no %q check in verdict", name)
	return ""
}

func TestBaselinePass(t *testing.T) {
	v := Evaluate(series(10, nil), testOpts(), baseNow)
	if v.Result != "pass" {
		t.Fatalf("result=%s, want pass: %+v", v.Result, v.Checks)
	}
	for _, c := range v.Checks {
		if c.Status != StatusOK {
			t.Errorf("%s=%s: %s", c.Name, c.Status, c.Detail)
		}
	}
	if v.Observed["forwarder"] != "a69f439" || v.Observed["mode"] != "off" {
		t.Errorf("observed=%v", v.Observed)
	}
}

func TestEmptyAndStaleSampler(t *testing.T) {
	v := Evaluate(nil, testOpts(), baseNow)
	if v.Result != "fail" || statusOf(t, v, "sampler") != StatusFail {
		t.Fatalf("empty: %+v", v)
	}
	recs := series(10, nil)
	v = Evaluate(recs, testOpts(), baseNow.Add(10*time.Minute))
	if v.Result != "fail" || statusOf(t, v, "sampler") != StatusFail {
		t.Fatalf("stale: %+v", v)
	}
	if !strings.Contains(detailOf(t, v, "sampler"), "old") {
		t.Errorf("stale detail: %s", detailOf(t, v, "sampler"))
	}
}

func TestTooFewSamples(t *testing.T) {
	v := Evaluate(series(3, nil), testOpts(), baseNow)
	if v.Result != "fail" || statusOf(t, v, "sampler") != StatusFail {
		t.Fatalf("got %+v", v)
	}
}

func TestSamplingGap(t *testing.T) {
	recs := series(10, nil)
	// Drop four samples in the middle: a five-minute gap.
	recs = append(append([]Record{}, recs[:2]...), recs[7:]...)
	v := Evaluate(recs, testOpts(), baseNow)
	if statusOf(t, v, "sampler") != StatusWarn || v.Result != "warn" {
		t.Fatalf("result=%s sampler=%s: %s", v.Result, statusOf(t, v, "sampler"), detailOf(t, v, "sampler"))
	}
}

func TestHealth(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) {
		if i == 9 {
			r.Health = HealthPart{OK: false, Err: "proxy_mismatch"}
		}
	}), testOpts(), baseNow)
	if v.Result != "fail" || statusOf(t, v, "health") != StatusFail {
		t.Fatalf("latest bad: %+v", v)
	}
	if !strings.Contains(detailOf(t, v, "health"), "proxy_mismatch") {
		t.Errorf("detail: %s", detailOf(t, v, "health"))
	}

	v = Evaluate(series(10, func(i int, r *Record) {
		if i == 2 {
			r.Health = HealthPart{OK: false}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "health") != StatusWarn || v.Result != "warn" {
		t.Fatalf("earlier transient: %+v", v)
	}
}

func TestWatchdog(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) {
		if i == 9 {
			r.Watchdog = &WatchdogPart{Enabled: true, State: "unhealthy"}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "watchdog") != StatusFail || v.Result != "fail" {
		t.Fatalf("unhealthy: %+v", v)
	}

	v = Evaluate(series(10, func(i int, r *Record) {
		r.Watchdog = &WatchdogPart{Enabled: false, State: "unknown"}
	}), testOpts(), baseNow)
	if statusOf(t, v, "watchdog") != StatusWarn {
		t.Fatalf("disabled: %+v", v)
	}

	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 3 {
			r.Watchdog = &WatchdogPart{Enabled: true, State: "unknown"}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "watchdog") != StatusWarn {
		t.Fatalf("earlier unknown: %+v", v)
	}
}

func TestEngine(t *testing.T) {
	// Mode mismatch is a failure.
	v := Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "hedge"
	}), testOpts(), baseNow)
	if statusOf(t, v, "engine") != StatusFail || v.Result != "fail" {
		t.Fatalf("mode mismatch: %+v", v)
	}
	if !strings.Contains(detailOf(t, v, "engine"), "expected") {
		t.Errorf("detail: %s", detailOf(t, v, "engine"))
	}

	// Unknown mode is a failure.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "on"
	}), Options{}, baseNow)
	if statusOf(t, v, "engine") != StatusFail {
		t.Fatalf("unknown mode: %+v", v)
	}

	// Forwarder version mismatch.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Forwarder = "other"
	}), testOpts(), baseNow)
	if statusOf(t, v, "engine") != StatusFail {
		t.Fatalf("forwarder mismatch: %+v", v)
	}

	// Gateway and forwarder differ: warn (partial deploy).
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Deploy.GatewayVersion = "b000000"
	}), testOpts(), baseNow)
	if statusOf(t, v, "engine") != StatusWarn || v.Result != "warn" {
		t.Fatalf("version skew: %+v", v)
	}

	// Missing line report fails when a mode is expected, and is skipped when
	// no mode is expected (stock engine nodes).
	noLines := func(i int, r *Record) { r.Lines = nil }
	v = Evaluate(series(10, noLines), testOpts(), baseNow)
	if statusOf(t, v, "engine") != StatusFail || statusOf(t, v, "lines") != StatusSkip {
		t.Fatalf("missing lines expected: %+v", v)
	}
	opt := testOpts()
	opt.ExpectMode, opt.ExpectForwarder = "", ""
	v = Evaluate(series(10, noLines), opt, baseNow)
	if statusOf(t, v, "engine") != StatusSkip || statusOf(t, v, "lines") != StatusSkip || v.Result != "pass" {
		t.Fatalf("missing lines stock engine: %+v", v)
	}

	// Earlier samples without a line report (deploy just happened) warn.
	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 3 {
			r.Lines = nil
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "engine") != StatusWarn {
		t.Fatalf("early missing: %+v", v)
	}
}

func TestLinesOffMode(t *testing.T) {
	// Hedging activity in off mode is a failure.
	v := Evaluate(series(10, func(i int, r *Record) {
		if i >= 5 {
			r.Lines.HedgedDials = int64(i - 4)
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "lines") != StatusFail || v.Result != "fail" {
		t.Fatalf("off activity: %+v", v)
	}
	if !strings.Contains(detailOf(t, v, "lines"), "hedged_dials+5") {
		t.Errorf("detail: %s", detailOf(t, v, "lines"))
	}
	// Any tracked counter (even conns) accruing in off mode is a failure.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Conns = int64(i)
	}), testOpts(), baseNow)
	if statusOf(t, v, "lines") != StatusFail {
		t.Fatalf("off conns: %+v", v)
	}
	// Non-zero but static counters from before the window only warn.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.HedgedDials = 3
	}), testOpts(), baseNow)
	if statusOf(t, v, "lines") != StatusWarn || v.Result != "warn" {
		t.Fatalf("off residual: %+v", v)
	}
}

func TestLinesObserveMode(t *testing.T) {
	opt := testOpts()
	opt.ExpectMode = "observe"
	observe := func(i int, r *Record) {
		r.Lines.Mode = "observe"
		r.Lines.Conns = int64(i * 10)
		r.Lines.WouldHedge = int64(i / 5)
	}
	v := Evaluate(series(10, observe), opt, baseNow)
	if statusOf(t, v, "lines") != StatusOK || v.Result != "pass" {
		t.Fatalf("observe baseline: %+v", v)
	}

	// would_hedge far above 1% of conns warns before hedge is enabled.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "observe"
		r.Lines.Conns = int64(i * 10)
		r.Lines.WouldHedge = int64(i * 5)
	}), opt, baseNow)
	if statusOf(t, v, "lines") != StatusWarn {
		t.Fatalf("observe ratio: %+v", v)
	}

	// Hedging in observe mode is a failure.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "observe"
		r.Lines.Conns = int64(i * 10)
		r.Lines.HedgedDials = int64(i)
	}), opt, baseNow)
	if statusOf(t, v, "lines") != StatusFail {
		t.Fatalf("observe hedge: %+v", v)
	}
}

func TestLinesHedgeMode(t *testing.T) {
	opt := testOpts()
	opt.ExpectMode = "hedge"
	hedge := func(i int, r *Record) {
		r.Lines.Mode = "hedge"
		r.Lines.Conns = int64(i * 10)
		r.Lines.HedgedDials = int64(i / 4)
		r.Lines.AltWon = 1
	}
	v := Evaluate(series(10, hedge), opt, baseNow)
	if statusOf(t, v, "lines") != StatusOK || v.Result != "pass" {
		t.Fatalf("hedge baseline: %+v", v)
	}

	// Excess hedging warns.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "hedge"
		r.Lines.Conns = int64(i * 10)
		r.Lines.HedgedDials = int64(i * 5)
	}), opt, baseNow)
	if statusOf(t, v, "lines") != StatusWarn {
		t.Fatalf("hedge ratio: %+v", v)
	}

	// Both dead and distress warn.
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "hedge"
		r.Lines.Conns = int64(i * 10)
		r.Lines.BothDead = int64(i / 5)
	}), opt, baseNow)
	if statusOf(t, v, "lines") != StatusWarn {
		t.Fatalf("both dead: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		r.Lines.Mode = "hedge"
		r.Lines.Distress = 1
	}), opt, baseNow)
	if statusOf(t, v, "lines") != StatusWarn || !strings.Contains(detailOf(t, v, "lines"), "distressed") {
		t.Fatalf("distress: %+v", v)
	}
}

func TestTakeover(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) { r.Deploy.Takeover = false }), testOpts(), baseNow)
	if statusOf(t, v, "takeover") != StatusFail {
		t.Fatalf("disabled: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Deploy.ActiveUnits = 0 }), testOpts(), baseNow)
	if statusOf(t, v, "takeover") != StatusFail {
		t.Fatalf("no active units: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Deploy.RecoveringUnits = 5 }), testOpts(), baseNow)
	if statusOf(t, v, "takeover") != StatusWarn {
		t.Fatalf("recovering: %+v", v)
	}
	opt := testOpts()
	opt.ExpectTakeover = false
	v = Evaluate(series(10, func(i int, r *Record) { r.Deploy.Takeover = false }), opt, baseNow)
	if statusOf(t, v, "takeover") != StatusSkip {
		t.Fatalf("not expected: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Deploy = nil }), testOpts(), baseNow)
	if statusOf(t, v, "takeover") != StatusWarn {
		t.Fatalf("missing deploy: %+v", v)
	}
}

func TestPool(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) { r.Pool.Size = 0 }), testOpts(), baseNow)
	if statusOf(t, v, "pool") != StatusFail {
		t.Fatalf("empty: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Pool.Size = 50 }), testOpts(), baseNow)
	if statusOf(t, v, "pool") != StatusWarn {
		t.Fatalf("below target: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Pool.Eligible = 0 }), testOpts(), baseNow)
	if statusOf(t, v, "pool") != StatusFail {
		t.Fatalf("no eligible: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Pool = nil }), testOpts(), baseNow)
	if statusOf(t, v, "pool") != StatusFail {
		t.Fatalf("missing: %+v", v)
	}
}

func TestDNS(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) {
		if i < 5 {
			r.DNS = &DNSPart{OK: false}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "dns") != StatusFail {
		t.Fatalf("50%%: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 2 {
			r.DNS = &DNSPart{OK: false}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "dns") != StatusWarn {
		t.Fatalf("80%%: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		r.DNS = &DNSPart{OK: false, Err: "no dns listener configured"}
	}), testOpts(), baseNow)
	if statusOf(t, v, "dns") != StatusSkip {
		t.Fatalf("no listener: %+v", v)
	}
}

func TestDirectAndProxy(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) {
		if i < 6 {
			r.Direct["1.1.1.1:853"] = -1
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "direct") != StatusFail {
		t.Fatalf("direct 40%%: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 2 {
			r.Direct["1.1.1.1:853"] = -1
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "direct") != StatusWarn {
		t.Fatalf("direct 80%%: %+v", v)
	}
	// 443 probes are known blocked and must not affect the verdict.
	v = Evaluate(series(10, nil), testOpts(), baseNow)
	if statusOf(t, v, "direct") != StatusOK {
		t.Fatalf("direct baseline: %+v", v)
	}

	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 5 {
			r.Proxy = &ProxyPart{OK: false}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "proxy") != StatusFail {
		t.Fatalf("proxy 50%%: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		if i < 2 {
			r.Proxy = &ProxyPart{OK: false}
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "proxy") != StatusWarn {
		t.Fatalf("proxy 80%%: %+v", v)
	}
}

func TestReload(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) {
		if i == 4 {
			r.Journal.HotReloadFails = 1
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusFail {
		t.Fatalf("hot reload fail: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		if i == 4 {
			r.Journal.GatewayErrors = 1
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusWarn {
		t.Fatalf("gateway errors: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Journal.GatewayErrors = 2 }), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusFail {
		t.Fatalf("many gateway errors: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) {
		if i == 9 {
			r.Reload.FallbackGroups = 0
		}
	}), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusWarn {
		t.Fatalf("restart gap: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Reload.FallbackGroups = 0 }), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusFail {
		t.Fatalf("no fallback groups: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Reload.PerTermRules = 0 }), testOpts(), baseNow)
	if statusOf(t, v, "reload") != StatusFail {
		t.Fatalf("no perterm rules: %+v", v)
	}
}

func TestResources(t *testing.T) {
	v := Evaluate(series(10, func(i int, r *Record) { r.Res.GatewayRSSMB = 1500 }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusWarn {
		t.Fatalf("gw rss warn: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Res.GatewayRSSMB = 3000 }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusFail {
		t.Fatalf("gw rss fail: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Res.DiskFreeMB = 300 }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusFail {
		t.Fatalf("disk: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Res.MemAvailMB = 100 }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusFail {
		t.Fatalf("mem: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Res.Load1 = 9 }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusWarn {
		t.Fatalf("load: %+v", v)
	}
	v = Evaluate(series(10, func(i int, r *Record) { r.Res = ResPart{} }), testOpts(), baseNow)
	if statusOf(t, v, "resources") != StatusWarn {
		t.Fatalf("missing: %+v", v)
	}
}

func writeHealthFile(t *testing.T, dir string, recs []Record) {
	t.Helper()
	day := baseNow.Format("2006-01-02")
	if len(recs) > 0 {
		if ts, err := time.Parse(time.RFC3339, recs[0].TS); err == nil {
			day = ts.Local().Format("2006-01-02")
		}
	}
	path := filepath.Join(dir, "health-"+day+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunWritesVerdict(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	recs := make([]Record, 10)
	for i := range recs {
		r := baseRecord(now.Add(-time.Duration(10-i)*20*time.Second - 5*time.Second))
		r.TS = r.ts.Format(time.RFC3339)
		recs[i] = r
	}
	writeHealthFile(t, dir, recs)
	// The file name uses baseNow's date; loadRecords globs every health-*
	// file and filters by timestamp, so the date in the name need not match.
	_ = now

	var out, errb bytes.Buffer
	code := run([]string{"--dir", dir, "--expect-mode", "off", "--expect-forwarder", "a69f439"}, &out, &errb)
	if code != 0 {
		t.Fatalf("code=%d stderr=%s stdout=%s", code, errb.String(), out.String())
	}
	if !strings.Contains(out.String(), "PASS") {
		t.Fatalf("stdout: %s", out.String())
	}
	files, _ := filepath.Glob(filepath.Join(dir, "ops-*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("ops files: %v", files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var v Verdict
	if err := json.Unmarshal(bytes.TrimSpace(data), &v); err != nil {
		t.Fatalf("verdict json: %v (%s)", err, data)
	}
	if v.Result != "pass" || len(v.Checks) == 0 {
		t.Fatalf("verdict: %+v", v)
	}

	// A failing sample: exit 1, JSON output, --no-write leaves the file alone.
	recs[9].Health = HealthPart{OK: false, Err: "boom"}
	writeHealthFile(t, dir, recs)
	out.Reset()
	errb.Reset()
	code = run([]string{"--dir", dir, "--expect-mode", "off", "--expect-forwarder", "a69f439", "--json", "--no-write"}, &out, &errb)
	if code != 1 {
		t.Fatalf("code=%d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	var got Verdict
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("json out: %v (%s)", err, out.String())
	}
	if got.Result != "fail" {
		t.Fatalf("result=%s", got.Result)
	}
	data2, _ := os.ReadFile(files[0])
	if len(data2) != len(data) {
		t.Errorf("--no-write appended to the verdict file")
	}
}

func TestRunEmptyDirFails(t *testing.T) {
	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"--dir", dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("code=%d, want 1; out=%s err=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("stdout: %s", out.String())
	}
}
