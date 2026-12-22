package takeover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

func restart(t *testing.T, c *Controller) *Controller {
	t.Helper()
	next, e := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, c.source, c.apply, nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	next.now = c.now
	next.engine = c.engine
	next.resume(context.Background())
	return next
}

func TestDormantRoutesAndRealLeafArePatrolled(t *testing.T) {
	for _, down := range []bool{false, true} {
		c, e, _, tick := fixture(t)
		e.conns = nil
		e.lost["A"] = true
		if down {
			e.ps["A"], e.ps["B"] = proxy{}, proxy{}
		}
		tick(0)
		tick(10)
		tick(20)
		if e.ps["u"].Now == "AB" || c.pending("u") != nil || e.writes != 1 {
			t.Fatalf("dormant route unsaved: %v %v", down, e.ps)
		}
	}
}

func TestWaveRecoversHundredDormantUnits(t *testing.T) {
	c, e, p, tick := fixture(t)
	for i := 0; i < 98; i++ {
		u := fmt.Sprintf("z%03d", i)
		p.Units[u] = ""
		e.ps[u] = e.ps["u"]
		c.state.Choices[u] = "AB"
	}
	c.updateView(p)
	e.conns = nil
	e.down("A", "B")
	c.cfg.DailyMiB = 0
	for sec := 0; sec <= 150; sec += 10 {
		tick(sec)
		if sec <= 20 && e.writes > 1 {
			t.Fatalf("expanded before leader confirmation: %d", e.writes)
		}
	}
	for u := range p.Units {
		if e.ps[u].Now != "CA" || c.pending(u) != nil {
			t.Fatal("stranded unit", u, e.writes)
		}
	}
	if e.writes != 100 || c.state.Reserved != 0 {
		t.Fatal(e.writes, c.state.Reserved)
	}
}
func TestWaveStopsWhenOriginalPathRecovers(t *testing.T) {
	c, e, _, tick := fixture(t)
	e.down("A", "B")
	tick(0)
	tick(10)
	tick(20)
	delete(e.lost, "A")
	tick(30)
	tick(40)
	if e.writes != 1 || e.ps["v"].Now != "AB" || c.work.route("AB").wave != nil {
		t.Fatal(e.ps)
	}
}
func TestDriftEscapesTwoUnusableSelections(t *testing.T) {
	c, e, p, tick := fixture(t)
	e.conns = nil
	e.lost["A"], e.lost["B"] = true, true
	c.state.Choices["u"] = "BC"
	c.updateView(p)
	tick(0)
	tick(10)
	tick(20)
	if e.ps["u"].Now != "CA" || c.pending("u") != nil {
		t.Fatal(e.ps, c.state)
	}
}
func TestRecoveryAcceptsStableNewRoute(t *testing.T) {
	c, e, p, tick := fixture(t)
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	e.overload = true
	e.lost["A"] = true
	e.ps["v"] = proxy{Now: "CA", All: p.Choices[""]}
	c.state.Choices["v"] = "CA"
	c.updateView(p)
	tick(10)
	e.overload = false
	if q := c.pending("u"); q == nil || !q.Recover || q.StableSince.IsZero() {
		t.Fatal(q)
	}
	delete(e.lost, "A")
	tick(45)
	tick(55)
	if e.ps["u"].Now != "BC" || c.pending("u") != nil {
		t.Fatal("stale rollback", e.ps, c.state)
	}
}
func TestRecoveryCandidateGetsFreshWindowAcrossRestart(t *testing.T) {
	c, e, p, _ := fixture(t)
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	e.down("A", "B")
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	if err := c.recoverRoute(ctx, p, e.ps, c.pending("u")); err != nil || c.pending("u").FailedAt.IsZero() {
		t.Fatal(err)
	}
	first := ""
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) {
		if first == "" {
			first = via
		}
		if via == "CA" && target == "one" {
			return sample{Failed: true}, true
		}
		return sample{}, false
	}}
	n := restart(t, c)
	n.cycle(context.Background())
	if first != "CA" || e.ps["u"].Now != "CA" {
		t.Fatal("repeated old checks instead of using saved evidence", first, e.ps)
	}
}
func TestTrialEvidenceHasPathAndTaskIdentity(t *testing.T) {
	for _, kind := range []string{"ordered targets", "endpoint", "unrelated", "revoked original"} {
		t.Run(kind, func(t *testing.T) {
			c, e, p, tick := fixture(t)
			e.slow["A"] = true
			p.Identity = map[string]string{"A": "a", "B": "b", "C": "c", "other": "old"}
			for _, sec := range []int{0, 10, 40, 100, 110, 140} {
				tick(sec)
			}
			if c.state.Pending == nil || c.state.Pending.Verification.Wins != [2]int{2, 2} {
				t.Fatal("missing initial trial")
			}
			q := *p
			q.Identity = maps.Clone(p.Identity)
			q.Choices = maps.Clone(p.Choices)
			q.Generation = "g2"
			choices := maps.Clone(c.state.Choices)
			switch kind {
			case "ordered targets":
				slices.Reverse(c.cfg.Targets)
				n := restart(t, c)
				if n.state.Pending != nil || n.state.Repairs["u"] == nil {
					t.Fatal("reused old target wins")
				}
				return
			case "endpoint":
				q.Identity["C"] = "replacement"
			case "unrelated":
				q.Identity["other"] = "new"
			case "revoked original":
				q.Choices[""] = []string{"BC", "CA"}
				choices["v"] = "CA"
			}
			if err := c.activate(&installation{Plan: &q, Choices: choices}, false); err != nil {
				t.Fatal(err)
			}
			if kind == "unrelated" {
				if c.state.Pending == nil || c.state.Pending.Verification.Rounds != 2 {
					t.Fatal("lost unrelated evidence")
				}
			} else if r := c.state.Repairs["u"]; r == nil || !r.Recover || c.state.Pending != nil || !c.state.valid() || (kind == "revoked original" && r.Before != "") {
				t.Fatal("lost recovery responsibility", c.state)
			}
		})
	}
}
func TestUnrelatedGenerationPreservesComparison(t *testing.T) {
	c, e, p, tick := fixture(t)
	e.slow["A"] = true
	tick(0)
	tick(10)
	x := c.work.compare
	r := c.work.route("AB")
	if x == nil || x.Rounds != 1 {
		t.Fatal(x)
	}
	q := *p
	q.Generation = "new"
	q.Identity = map[string]string{"other": "new"}
	if err := c.activate(&installation{Plan: &q, Choices: maps.Clone(c.state.Choices)}, false); err != nil {
		t.Fatal(err)
	}
	if c.work.compare != x || c.work.route("AB") != r {
		t.Fatal("discarded unrelated work")
	}
}
func TestScreenWhileComparisonWaits(t *testing.T) {
	c, e, p, _ := fixture(t)
	units := []string{"u", "v", "w", "x"}
	c.work.init()
	for i, u := range units {
		pair := fmt.Sprintf("path%d", i)
		n := fmt.Sprintf("node%d", i)
		p.Units[u] = ""
		p.Choices[""] = append(p.Choices[""], pair)
		p.Pairs[pair] = []string{n, "A"}
		c.state.Choices[u] = pair
		c.work.active[u] = c.now()
		e.ps[u] = proxy{Now: pair}
		e.ps[pair] = proxy{Now: n, All: p.Pairs[pair]}
		e.ps[n] = proxy{Alive: true}
		e.slow[n] = true
	}
	for i := 0; i < 6; i++ {
		if err := c.quality(context.Background(), p, e.ps, units, c.now()); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.work.queue) != 3 || c.work.route("path3").screen != 1 {
		t.Fatal("wait blocked other screens", c.work.queue)
	}
}

type timedEngine struct {
	*simulation
	clock *time.Time
	old   time.Time
}

func (e *timedEngine) selectMember(ctx context.Context, u, after string) error {
	e.old = e.clock.Add(time.Second)
	*e.clock = e.clock.Add(2 * time.Second)
	e.conns[0].Start = e.old
	return e.simulation.selectMember(ctx, u, after)
}
func (e *timedEngine) probe(ctx context.Context, via, target string, size int, guard bool) sample {
	s := e.simulation.probe(ctx, via, target, size, guard)
	if size == 0 {
		s.Duration = 3 * time.Second
	} else if s.Leaf == "A" {
		s.Duration = 5900 * time.Millisecond
	} else {
		s.Duration = 2900 * time.Millisecond
	}
	*e.clock = e.clock.Add(s.Duration)
	return s
}
func TestSchedulerAccountsForActualTransferTimeAndPreWriteFlows(t *testing.T) {
	c, e, _, _ := fixture(t)
	clock := c.now()
	te := &timedEngine{simulation: e, clock: &clock}
	c.engine = te
	c.now = func() time.Time { return clock }
	var started time.Time
	for i := 0; i < 36; i++ {
		c.cycle(context.Background())
		if p := c.state.Pending; p != nil && started.IsZero() {
			started = p.Started
			if !te.old.After(p.Started) || !p.Applied.After(te.old) || p.Verification.Rounds != 1 {
				t.Fatal("wrong attribution boundary or delayed first round", p)
			}
		}
		if !started.IsZero() && c.state.Pending == nil {
			break
		}
		clock = clock.Add(c.nextWake())
	}
	if started.IsZero() || e.writes != 1 || e.ps["u"].Now != "BC" || c.state.Cooldown["u"].IsZero() || clock.Sub(started) >= lease {
		t.Fatal(clock.Sub(started), e.ps, c.state)
	}
}
func TestNoQualityOnUnverifiedTopology(t *testing.T) {
	c, e, p, tick := fixture(t)
	c.state.Unverified = true
	e.slow["A"] = true
	for _, sec := range []int{0, 10, 40, 100} {
		tick(sec)
	}
	if c.work.compare != nil || c.state.Reserved != 0 || e.writes != 0 {
		t.Fatal("unadmitted quality traffic")
	}
	e.down("A", "B")
	tick(110)
	tick(120)
	tick(130)
	if e.ps["u"].Now != "CA" || c.UnitPool("u") != "default-pool" || c.UnitPool("unknown") != "" {
		t.Fatal(p, e.ps)
	}
}

func addGraph(e *simulation, t *mihomo.Topology) {
	e.ps = map[string]proxy{t.Generation: {}, mihomo.DNSSelector: {All: t.Members[""]}}
	for unit, class := range t.Units {
		e.ps[unit] = proxy{Now: t.Initial[unit], All: t.Choices[class]}
	}
	for pair, nodes := range t.Pairs {
		e.ps[pair] = proxy{Now: nodes[0], All: nodes}
		for _, n := range nodes {
			e.ps[n] = proxy{Alive: true}
		}
	}
}

func TestIncompleteRoundCannotCorruptRecoveryJournal(t *testing.T) {
	c, e, p, _ := fixture(t)
	e.slow["A"] = true
	if err := c.begin(context.Background(), p, "u", "AB", "BC", "quality"); err != nil {
		t.Fatal(err)
	}
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) {
		if via == "u" && target == "two" && size > 0 {
			return sample{}, true
		}
		return sample{}, via == "AB" && size == 0
	}}
	if err := c.verify(context.Background(), p, e.ps, nil, c.state.Pending, c.now(), true); err != nil {
		t.Fatal(err)
	}
	q := c.pending("u")
	if q == nil || !q.Recover || q.Verification.Wins != [2]int{} || !c.state.valid() {
		t.Fatal("half-round persisted", q)
	}
	n := restart(t, c)
	if n.pending("u") == nil || !n.pending("u").Recover || n.state.Reserved != 3*roundBytes {
		t.Fatal(n.state)
	}
}
func TestStalledLeaderDoesNotStrandOtherUnits(t *testing.T) {
	c, e, _, tick := fixture(t)
	e.lost["A"] = true
	tick(0)
	tick(10)
	if e.ps["u"].Now != "BC" {
		t.Fatal(e.ps)
	}
	c.engine = faultEngine{simulation: e, intercept: func(via, target string, size int) (sample, bool) { return sample{}, via == "u" || via == "BC" }}
	for sec := 20; sec <= 90; sec += 10 {
		tick(sec)
	}
	if e.ps["v"].Now != "CA" || c.pending("v") != nil {
		t.Fatal("stalled leader blocked recovery", e.ps, c.state)
	}
}
