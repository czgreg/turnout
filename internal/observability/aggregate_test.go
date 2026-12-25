package observability

import (
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

var base = time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local)

// okClose is a tracked close record that transferred bytes.
func okClose(ts time.Time, port int, host, node, pool string, up, down int64, durMs int64) xborder.Record {
	return xborder.Record{
		Schema: xborder.Schema, Event: xborder.EventClose, TS: xborder.FormatTS(ts),
		Conn:    xborder.ConnFields{ID: "id", DurationMs: durMs},
		Src:     xborder.SrcFields{IP: "10.1.2.42", Port: port},
		Dst:     xborder.DstFields{Host: host},
		Route:   xborder.RouteFields{Pool: pool, Group: "g-" + pool},
		Egress:  xborder.EgressFields{Node: node},
		Traffic: &xborder.TrafficFields{UpBytes: up, DownBytes: down},
		Result:  xborder.ResultFields{Status: "ok"},
		Collect: xborder.CollectFields{Tracked: true, Logged: true},
	}
}

// failClose is a tracked close that got no response at all.
func failClose(ts time.Time, port int, host, node, pool string, up, down int64, durMs int64) xborder.Record {
	r := okClose(ts, port, host, node, pool, up, down, durMs)
	r.Result = xborder.ResultFields{Status: "error"}
	return r
}

// logOnly is a connection seen only in the log stream: no byte counts.
func logOnly(ts time.Time, port int, host, node, pool string) xborder.Record {
	r := okClose(ts, port, host, node, pool, 0, 0, 0)
	r.Traffic = &xborder.TrafficFields{}
	r.Collect = xborder.CollectFields{Logged: true}
	return r
}

func dialErr(ts time.Time, port int, host, group, pool, msg string) xborder.Record {
	return xborder.Record{
		Schema: xborder.Schema, Event: xborder.EventDialError, TS: xborder.FormatTS(ts),
		Src:     xborder.SrcFields{IP: "10.1.2.42", Port: port},
		Dst:     xborder.DstFields{Host: host},
		Route:   xborder.RouteFields{Group: group, Pool: pool},
		Result:  xborder.ResultFields{Status: "dial_error", Error: msg},
		Collect: xborder.CollectFields{Logged: true},
	}
}

func defaultAssignment() Assignment {
	return Assignment{
		Lines: []LineInfo{
			{Node: "us-bad", Pool: "default-pool", Role: "primary"},
			{Node: "us-good", Pool: "default-pool", Role: "secondary"},
		},
		Groups: map[string]GroupTarget{
			"fb-p-aaa":     {Pool: "default-pool", Node: "us-bad"},
			"default-pool": {Pool: "default-pool", Node: "us-bad"},
		},
	}
}

func run(recs []xborder.Record, a Assignment) Result {
	to := base
	from := to.Add(-time.Hour)
	return Aggregate(Input{IP: "10.1.2.42", Window: "1h", From: from, To: to, Records: recs, Assignment: a})
}

func TestAggregateNoData(t *testing.T) {
	res := run(nil, defaultAssignment())
	if res.Verdict != VerdictNoData {
		t.Errorf("verdict = %q, want %q", res.Verdict, VerdictNoData)
	}
	if len(res.Lines) != 2 {
		t.Fatalf("lines = %+v, want the two assigned lines", res.Lines)
	}
	for _, l := range res.Lines {
		if l.Status != StatusNoData {
			t.Errorf("line %s status = %q, want no_data", l.Node, l.Status)
		}
	}
	if !strings.Contains(res.Summary, "没有") {
		t.Errorf("summary = %q, want it to say there is no data", res.Summary)
	}
}

func TestAggregateAllOK(t *testing.T) {
	recs := []xborder.Record{
		okClose(base.Add(-30*time.Minute), 50001, "chatgpt.com", "us-good", "default-pool", 400, 2000, 320),
		okClose(base.Add(-29*time.Minute), 50002, "claude.ai", "us-good", "default-pool", 400, 2000, 340),
		logOnly(base.Add(-28*time.Minute), 50003, "chatgpt.com", "us-good", "default-pool"),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictOK {
		t.Errorf("verdict = %q, want ok (%s)", res.Verdict, res.Summary)
	}
	if res.Connections != 3 || res.Failures != 0 {
		t.Errorf("connections/failures = %d/%d, want 3/0", res.Connections, res.Failures)
	}
	for _, l := range res.Lines {
		if l.Node == "us-good" && (l.Status != StatusOK || l.Connections != 3) {
			t.Errorf("us-good = %+v", l)
		}
		if l.Node == "us-bad" && l.Status != StatusNoData {
			t.Errorf("us-bad = %+v, want no_data", l)
		}
	}
}

// A log-only close carries zero bytes by construction; that is unknown
// traffic, not a failure.
func TestAggregateLogOnlyIsNotFailure(t *testing.T) {
	recs := []xborder.Record{
		logOnly(base.Add(-10*time.Minute), 50001, "claude.ai", "us-good", "default-pool"),
	}
	res := run(recs, defaultAssignment())
	if res.Failures != 0 || res.Verdict != VerdictOK {
		t.Errorf("log-only record treated as failure: %+v", res)
	}
}

func TestAggregateClassifiesFailureReasons(t *testing.T) {
	recs := []xborder.Record{
		dialErr(base.Add(-50*time.Minute), 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "dial tcp 198.51.100.4:443: i/o timeout"),
		failClose(base.Add(-40*time.Minute), 50002, "chatgpt.com", "us-bad", "default-pool", 120, 0, 10400), // hung then no response
		failClose(base.Add(-30*time.Minute), 50003, "chatgpt.com", "us-bad", "default-pool", 0, 0, 5),       // closed before any byte
	}
	res := run(recs, defaultAssignment())
	if res.TotalFailures != 3 || len(res.FailureList) != 3 {
		t.Fatalf("failures = %d list=%d, want 3", res.TotalFailures, len(res.FailureList))
	}
	// newest first
	if res.FailureList[0].Reason != ReasonZeroBytes {
		t.Errorf("newest reason = %q, want %q", res.FailureList[0].Reason, ReasonZeroBytes)
	}
	if res.FailureList[1].Reason != ReasonNoResponse || res.FailureList[1].DurationMs != 10400 {
		t.Errorf("second = %+v, want no_response 10.4s", res.FailureList[1])
	}
	if res.FailureList[2].Reason != ReasonDialError || res.FailureList[2].Node != "us-bad" {
		t.Errorf("oldest = %+v, want dial_error attributed via group to us-bad", res.FailureList[2])
	}
	if res.FailureList[2].Error == "" {
		t.Error("dial_error should carry the error text")
	}
}

// Dial errors carry no egress node; the route group names the line.
func TestAggregateDialErrorResolvesFromGroupThenPool(t *testing.T) {
	a := defaultAssignment()
	a.Groups["fb-p-bbb"] = GroupTarget{Pool: "default-pool", Node: "us-good"}
	recs := []xborder.Record{
		dialErr(base.Add(-20*time.Minute), 50001, "x.com", "fb-p-bbb", "default-pool", "timeout"),
		dialErr(base.Add(-19*time.Minute), 50002, "y.com", "fb-p-unknown", "default-pool", "timeout"),
		dialErr(base.Add(-18*time.Minute), 50003, "z.com", "weird-group", "", "timeout"),
	}
	res := run(recs, a)
	got := map[string]string{}
	for _, f := range res.FailureList {
		got[f.Host] = f.Node
	}
	if got["x.com"] != "us-good" {
		t.Errorf("x.com node = %q, want us-good via group", got["x.com"])
	}
	if got["y.com"] != "us-bad" {
		t.Errorf("y.com node = %q, want us-bad primary fallback for pool", got["y.com"])
	}
	if got["z.com"] != "" {
		t.Errorf("z.com node = %q, want unknown", got["z.com"])
	}
}

// Failover hedging races the primary and secondary on the same terminal
// port; the loser closes with 0 bytes (or a dial error) while the winner
// transfers. That pair must not be counted as a failure.
func TestAggregateRescuedSiblingIsNotFailure(t *testing.T) {
	failT := base.Add(-15 * time.Minute)
	okT := failT.Add(2 * time.Second)
	a := defaultAssignment()
	a.Groups["fb-p-aaa"] = GroupTarget{Pool: "default-pool", Node: "us-bad"}
	recs := []xborder.Record{
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "i/o timeout"),
		okClose(okT, 50001, "chatgpt.com", "us-good", "default-pool", 400, 900, 450),
	}
	res := run(recs, a)
	if res.Rescued != 1 {
		t.Errorf("rescued = %d, want 1", res.Rescued)
	}
	if res.Failures != 0 || res.Verdict != VerdictOK {
		t.Errorf("rescued failure still counted: verdict=%q failures=%d (%s)", res.Verdict, res.Failures, res.Summary)
	}
	if len(res.FailureList) != 0 {
		t.Errorf("failure list = %+v, want empty", res.FailureList)
	}
	if res.Connections != 2 {
		t.Errorf("connections = %d, want 2", res.Connections)
	}
}

func TestAggregateSiblingWithoutConfirmedSuccessIsNotRescued(t *testing.T) {
	failT := base.Add(-15 * time.Minute)
	recs := []xborder.Record{
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "i/o timeout"),
		// Log-only sibling: nothing proves it transferred bytes.
		logOnly(failT.Add(time.Second), 50001, "chatgpt.com", "us-good", "default-pool"),
	}
	res := run(recs, defaultAssignment())
	if res.Rescued != 0 || res.Failures != 1 {
		t.Errorf("rescued=%d failures=%d, want 0/1", res.Rescued, res.Failures)
	}
}

func TestAggregateLineAbnormalUsesTargetControl(t *testing.T) {
	failT := base.Add(-10 * time.Minute)
	recs := []xborder.Record{
		// us-bad fails chatgpt.com twice
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
		failClose(failT.Add(time.Minute), 50002, "chatgpt.com", "us-bad", "default-pool", 0, 0, 5),
		// same target works via the other line after the first failure
		okClose(failT.Add(2*time.Minute), 50003, "chatgpt.com", "us-good", "default-pool", 400, 2000, 320),
		// both lines work for another target
		okClose(failT.Add(3*time.Minute), 50004, "claude.ai", "us-bad", "default-pool", 400, 2000, 300),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictLine {
		t.Fatalf("verdict = %q, want line (%s)", res.Verdict, res.Summary)
	}
	byNode := map[string]Line{}
	for _, l := range res.Lines {
		byNode[l.Node] = l
	}
	if byNode["us-bad"].Status != StatusAbnormal || byNode["us-bad"].Failures != 2 {
		t.Errorf("us-bad = %+v, want abnormal with 2 failures", byNode["us-bad"])
	}
	if byNode["us-good"].Status != StatusOK {
		t.Errorf("us-good = %+v, want ok", byNode["us-good"])
	}
	for _, tg := range res.Targets {
		if tg.Host == "chatgpt.com" && tg.Status != StatusOK {
			t.Errorf("chatgpt.com status = %q, want ok (blamed on the line)", tg.Status)
		}
	}
	if !strings.Contains(res.Summary, "us-bad") || !strings.Contains(res.Summary, "us-good") {
		t.Errorf("summary = %q, want it to name the bad line and the working control line", res.Summary)
	}
}

func TestAggregateTargetAbnormalUsesLineControl(t *testing.T) {
	failT := base.Add(-10 * time.Minute)
	recs := []xborder.Record{
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
		dialErr(failT.Add(time.Minute), 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
		// same line works for a different target after the first failure
		okClose(failT.Add(2*time.Minute), 50002, "claude.ai", "us-bad", "default-pool", 400, 2000, 300),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictTarget {
		t.Fatalf("verdict = %q, want target (%s)", res.Verdict, res.Summary)
	}
	byNode := map[string]Line{}
	for _, l := range res.Lines {
		byNode[l.Node] = l
	}
	if byNode["us-bad"].Status != StatusOK {
		t.Errorf("us-bad = %+v, want ok (blamed on the target)", byNode["us-bad"])
	}
	var tg Target
	for _, x := range res.Targets {
		if x.Host == "chatgpt.com" {
			tg = x
		}
	}
	if tg.Status != StatusAbnormal || tg.Failures != 2 {
		t.Errorf("chatgpt.com = %+v, want abnormal with 2 failures", tg)
	}
	if !strings.Contains(res.Summary, "chatgpt.com") {
		t.Errorf("summary = %q, want it to name the target", res.Summary)
	}
}

func TestAggregatePendingWithoutControl(t *testing.T) {
	recs := []xborder.Record{
		dialErr(base.Add(-10*time.Minute), 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictPending {
		t.Fatalf("verdict = %q, want pending (%s)", res.Verdict, res.Summary)
	}
	for _, l := range res.Lines {
		if l.Node == "us-bad" && l.Status != StatusPending {
			t.Errorf("us-bad status = %q, want pending", l.Status)
		}
	}
}

// Evidence only counts after the first failure in the window: a success
// that happened before the failure does not prove the line/target is fine.
func TestAggregateIgnoresControlBeforeFirstFailure(t *testing.T) {
	failT := base.Add(-5 * time.Minute)
	recs := []xborder.Record{
		okClose(failT.Add(-20*time.Minute), 50001, "chatgpt.com", "us-good", "default-pool", 400, 2000, 300),
		okClose(failT.Add(-10*time.Minute), 50002, "claude.ai", "us-bad", "default-pool", 400, 2000, 300),
		dialErr(failT, 50003, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictPending {
		t.Fatalf("verdict = %q, want pending (%s)", res.Verdict, res.Summary)
	}
}

func TestAggregateTargetFailureAcrossLines(t *testing.T) {
	// The same target fails on both lines, while both lines work for
	// another target → target abnormal, not line abnormal.
	failT := base.Add(-10 * time.Minute)
	recs := []xborder.Record{
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
		failClose(failT.Add(30*time.Second), 50002, "chatgpt.com", "us-good", "default-pool", 0, 0, 3),
		okClose(failT.Add(time.Minute), 50003, "claude.ai", "us-bad", "default-pool", 400, 2000, 300),
		okClose(failT.Add(2*time.Minute), 50004, "claude.ai", "us-good", "default-pool", 400, 2000, 300),
	}
	res := run(recs, defaultAssignment())
	if res.Verdict != VerdictTarget {
		t.Fatalf("verdict = %q, want target (%s)", res.Verdict, res.Summary)
	}
}

func TestAggregateLineFirstPacket(t *testing.T) {
	recs := []xborder.Record{
		okClose(base.Add(-3*time.Minute), 50001, "a.com", "us-good", "default-pool", 100, 100, 100),
		okClose(base.Add(-2*time.Minute), 50002, "b.com", "us-good", "default-pool", 100, 100, 300),
		okClose(base.Add(-1*time.Minute), 50003, "c.com", "us-good", "default-pool", 100, 100, 500),
		failClose(base.Add(-4*time.Minute), 50004, "d.com", "us-good", "default-pool", 0, 0, 9000),
	}
	res := run(recs, defaultAssignment())
	for _, l := range res.Lines {
		if l.Node == "us-good" {
			if l.MedianDurationMs != 300 {
				t.Errorf("median_duration_ms = %d, want median 300", l.MedianDurationMs)
			}
			if l.Connections != 4 || l.Failures != 1 {
				t.Errorf("connections/failures = %d/%d, want 4/1", l.Connections, l.Failures)
			}
		}
	}
}

func TestAggregateTargetLineEdges(t *testing.T) {
	failT := base.Add(-10 * time.Minute)
	recs := []xborder.Record{
		dialErr(failT, 50001, "chatgpt.com", "fb-p-aaa", "default-pool", "timeout"),
		okClose(failT.Add(time.Minute), 50002, "chatgpt.com", "us-good", "default-pool", 400, 2000, 300),
	}
	res := run(recs, defaultAssignment())
	var tg Target
	for _, x := range res.Targets {
		if x.Host == "chatgpt.com" {
			tg = x
		}
	}
	if len(tg.Lines) != 2 {
		t.Fatalf("target lines = %+v, want the failing edge and the ok edge", tg.Lines)
	}
	byNode := map[string]TargetLine{}
	for _, e := range tg.Lines {
		byNode[e.Node] = e
	}
	if e := byNode["us-bad"]; e.Failures != 1 || e.Blame != BlameLine || e.Status != StatusAbnormal {
		t.Errorf("us-bad edge = %+v, want 1 failure blamed on line", e)
	}
	if e := byNode["us-good"]; e.Failures != 0 || e.Status != StatusOK {
		t.Errorf("us-good edge = %+v, want ok", e)
	}
}

func TestParseWindow(t *testing.T) {
	for _, w := range []string{"1h", "24h"} {
		d, err := ParseWindow(w)
		if err != nil || d <= 0 {
			t.Errorf("ParseWindow(%q) = %v, %v", w, d, err)
		}
	}
	if _, err := ParseWindow("7d"); err == nil {
		t.Error("ParseWindow(7d) should fail")
	}
	if _, err := ParseWindow(""); err == nil {
		t.Error("ParseWindow(\"\") should fail")
	}
}
