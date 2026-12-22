package takeover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
)

type faultEngine struct {
	*simulation
	telemetry error
	intercept func(string, string, int) (sample, bool)
}

func (e faultEngine) inspect(ctx context.Context) (map[string]proxy, []connection, error) {
	if e.telemetry != nil {
		return e.ps, nil, e.telemetry
	}
	return e.simulation.inspect(ctx)
}
func (e faultEngine) probe(ctx context.Context, via, target string, size int, guard bool) sample {
	if ctx.Err() != nil {
		return sample{}
	}
	if e.intercept != nil {
		if s, ok := e.intercept(via, target, size); ok {
			return s
		}
	}
	return e.simulation.probe(ctx, via, target, size, guard)
}
func TestHardEvidenceMustBeForTheSameLeaf(t *testing.T) {
	c, e, p, tick := fixture(t)
	e.lost["A"] = true
	tick(0)
	e.ps["AB"] = proxy{Now: "B", All: p.Pairs["AB"]}
	e.lost["B"] = true
	tick(10)
	if e.writes != 0 {
		t.Fatal("combined failures of two different leaves")
	}
	tick(20)
	if e.writes != 1 || e.ps["u"].Now != "CA" {
		t.Fatal(c.state)
	}
}

func TestHealthyPulseFailureCanPreemptOtherTrial(t *testing.T) {
	c, e, p, tick := fixture(t)
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	e.conns[0].Chains = []string{"A", "AB", "v"}
	e.lost["A"] = true
	tick(0)
	tick(10)
	if c.state.Pending == nil || e.ps["v"].Now == "AB" || c.state.Repairs["v"] == nil {
		t.Fatal(c.state)
	}
}

func TestHardFailureDespiteHealthyPulse(t *testing.T) {
	c, e, _, tick := fixture(t)
	e.lost["A"] = true
	c.cfg.DailyMiB = 0
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) {
		if target == "one" && via != "A" {
			return sample{Reachable: true}, true
		}
		return sample{}, false
	}}
	tick(0)
	if e.writes != 0 {
		t.Fatal("acted after just one sample")
	}
	tick(10)
	tick(20)
	if !e.ps["A"].Alive || e.ps["u"].Now != "BC" || c.pending("u") != nil || e.writes != 1 {
		t.Fatal(e.ps, c.state)
	}
}
func TestQualityAndOtherUnitRescueDuringTelemetryLoss(t *testing.T) {
	c, e, p, _ := fixture(t)
	ctx := context.Background()
	if err := c.begin(ctx, p, "u", "AB", "CA", "quality"); err != nil {
		t.Fatal(err)
	}
	e.down("A", "B")
	c.engine = faultEngine{simulation: e, telemetry: errors.New("connections unavailable")}
	start := c.now()
	c.retry = true
	c.retryAt = start.Add(time.Minute)
	for _, sec := range []int{0, 10, 20} {
		c.now = func() time.Time { return start.Add(time.Duration(sec) * time.Second) }
		c.cycle(ctx)
	}
	if c.state.Pending == nil || c.pending("v") != nil || e.ps["v"].Now != "CA" || c.TakeoverStatus().LastError == "" {
		t.Fatal("pending quality blocked rescue", c.state, e.ps)
	}
	delete(e.lost, "A")
	e.ps["A"] = proxy{Alive: true}
	c.now = func() time.Time { return start.Add(lease) }
	c.cycle(ctx)
	if c.pending("u") != nil || e.ps["u"].Now != "AB" {
		t.Fatal("lease not rolled back", c.state)
	}
}
func TestRescueAdvancesPastTimedOutCandidate(t *testing.T) {
	c, e, p, _ := fixture(t)
	c.work.init()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) {
		if via == "BC" {
			cancel()
			return sample{}, true
		}
		return sample{}, false
	}}
	if dest := c.rescueChoice(ctx, p, e.ps, "u", "AB", []string{"A"}); dest != "" {
		t.Fatal(dest)
	}
	if dest := c.rescueChoice(context.Background(), p, e.ps, "u", "AB", []string{"A"}); dest != "CA" {
		t.Fatal("cursor did not advance", dest)
	}
}
func TestLatestRoundVetoAndRoutedAttribution(t *testing.T) {
	for _, mode := range []string{"before", "after", "backup", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			c, e, _, tick := fixture(t)
			e.slow["A"] = true
			for _, sec := range []int{0, 10, 40} {
				tick(sec)
			}
			if c.work.compare == nil || c.work.compare.Wins != [2]int{2, 2} {
				t.Fatal("expected two wins")
			}
			if mode == "before" {
				e.lost["B"] = true
				tick(100)
				if e.writes != 0 {
					t.Fatal("failed candidate selected")
				}
				return
			}
			tick(100)
			tick(110)
			tick(140)
			if c.state.Pending == nil || c.state.Pending.Verification.Wins != [2]int{2, 2} {
				t.Fatal("missing post-cutover evidence")
			}
			c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) {
				if via != "u" || size == 0 {
					return sample{}, false
				}
				if mode == "after" {
					return sample{Failed: true}, true
				}
				leaf := "C"
				if mode == "unknown" {
					leaf = ""
				}
				return sample{Reachable: true, Valid: true, Duration: time.Second, Leaf: leaf}, true
			}}
			tick(200)
			if e.ps["u"].Now != "AB" || c.pending("u") != nil || e.writes != 2 {
				t.Fatal("credited a failed or unattributable path", c.state)
			}
		})
	}
}
func TestRollbackRemainsDurableUntilOldRouteRecovers(t *testing.T) {
	c, e, p, tick := fixture(t)
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	e.overload = true
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) { return sample{}, via == "AB" && size == 0 }}
	tick(10)
	if c.pending("u") == nil || !c.pending("u").Recover || e.ps["u"].Now != "BC" {
		t.Fatal(c.state)
	}
	recovered, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil || recovered.state.Repairs["u"] == nil {
		t.Fatal(err, recovered.state)
	}
	recovered.engine = e
	recovered.now = c.now
	ctx := context.Background()
	recovered.resume(ctx)
	recovered.cycle(ctx)
	if recovered.pending("u") != nil || e.ps["u"].Now != "AB" || e.writes != 2 {
		t.Fatal("rollback lost", recovered.state, e.ps)
	}
}
func TestQualityBudgetReservedBeforeMove(t *testing.T) {
	for _, remaining := range []int64{0, 3 * roundBytes} {
		c, e, _, tick := fixture(t)
		e.slow["A"] = true
		c.cfg.DailyMiB = 8
		c.state.Date = "2026-01-01"
		c.state.Reserved = (8 << 20) - remaining - 3*roundBytes - screenBytes - 8192
		for _, sec := range []int{0, 10, 40, 100} {
			tick(sec)
		}
		if remaining == 0 {
			if e.writes != 0 || c.state.Pending != nil {
				t.Fatal("switched with no verification budget")
			}
			continue
		}
		recovered, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, nil)
		if err != nil || recovered.state.Reserved != 8<<20 || recovered.state.Pending == nil || recovered.state.Pending.Credits != 3 {
			t.Fatal(err, recovered.state)
		}
		tick(110)
		tick(140)
		tick(200)
		if e.writes != 1 || c.state.Pending != nil || c.state.Reserved != 8<<20 || len(c.state.Cooldown) != 1 {
			t.Fatal(c.state)
		}
	}
}
func TestSavedChoiceRestoredAfterSelectionCacheLoss(t *testing.T) {
	c, e, p, _ := fixture(t)
	ctx := context.Background()
	if err := c.begin(ctx, p, "u", "AB", "BC", "hold"); err != nil {
		t.Fatal(err)
	}
	if err := c.step(ctx, p); err != nil {
		t.Fatal(err)
	}
	e.ps["u"] = e.ps["v"]
	next, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	next.engine = e
	next.resume(ctx)
	next.cycle(ctx)
	if next.TakeoverStatus().LastError != "" || next.view.Load().choices["u"] != "BC" || e.ps["u"].Now != "BC" || e.writes != 2 {
		t.Fatal(next.TakeoverStatus(), e.ps)
	}
}
func TestStateDamageIsQuarantined(t *testing.T) {
	c, _, _, _ := fixture(t)
	for _, bad := range []string{"", `{"Generation":`, `{"Choices":{},"Pending":{}}`} {
		if err := os.WriteFile(c.statePath, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		var event notify.Event
		next, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, func(e notify.Event) { event = e })
		if err != nil || event.Severity != notify.SeverityUrgent || next.charge(1, false) || next.state.Plan != nil {
			t.Fatal("unsafe fallback", err, event)
		}
	}
	restarted, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil || restarted.charge(1, false) {
		t.Fatal("restart lost budget quarantine", err)
	}
	files, _ := filepath.Glob(c.statePath + ".invalid-*")
	if len(files) != 3 {
		t.Fatal(files)
	}
}
func TestActionAndScopeIdentifyNotification(t *testing.T) {
	c, _, p, _ := fixture(t)
	p.Units["v"] = "work"
	var events []notify.Event
	c.notify = func(e notify.Event) { events = append(events, e) }
	c.event("slow", "u", "slow", false)
	c.event("rollback", "u", "back", false)
	c.event("rescue_failed", "v", "unavailable", true)
	var keys []string
	for _, e := range events {
		key := e.Node + "|" + e.Type
		if slices.Contains(keys, key) {
			t.Fatal(keys)
		}
		keys = append(keys, key)
	}
	if len(events) != 3 || events[2].Node != "work/v" || events[2].Severity != notify.SeverityUrgent {
		t.Fatal(events)
	}
}
func TestStandbyDoesNotSuppressPrimaryCheck(t *testing.T) {
	c, e, p, tick := fixture(t)
	e.down("B")
	e.slow["A"] = true
	p.Pairs["AC"] = []string{"A", "C"}
	p.Choices[""] = append(p.Choices[""], "AC")
	e.ps["AC"] = proxy{Now: "A", All: p.Pairs["AC"]}
	e.ps["u"] = proxy{Now: "AB", All: p.Choices[""]}
	tick(0)
	tick(10)
	if e.ps["u"].Now != "AC" || len(c.state.Cooldown) != 0 || c.work.compare == nil {
		t.Fatal(c.state, c.work.compare)
	}
}
func TestRecoveryCanEscapeTwoDeadPaths(t *testing.T) {
	c, e, p, tick := fixture(t)
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	e.down("A", "B")
	tick(10)
	tick(20)
	if e.ps["u"].Now != "CA" || c.pending("u") != nil {
		t.Fatal(c.state)
	}
}
