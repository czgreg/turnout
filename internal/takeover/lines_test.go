package takeover

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
)

// field runs the real controller loop on virtual time. Probes cost what they
// cost on a node: a line that swallows packets holds a probe until its
// timeout, and the controller's own waits are honored between passes.
type field struct {
	t      *testing.T
	c      *Controller
	e      *simulation
	plan   *mihomo.Topology
	clock  time.Time
	start  time.Time
	active []string
	// forwarder is whether the data plane is the forwarder in hedge mode.
	forwarder bool
	lostAt    map[string]time.Time
	// stuck are units whose probes never give an answer either way.
	stuck  map[string]bool
	events []string
	woken  bool
}

const (
	probeTimeout = 6 * time.Second
	probeNormal  = 200 * time.Millisecond
	// The engine's own health check needs about this long to mark a silent
	// line down, and a client connection this long to fail on both lines.
	engineNotices = 15 * time.Second
	clientNotices = 5 * time.Second
)

type fieldEngine struct {
	*simulation
	f *field
}

func (e fieldEngine) leaf(via string) string {
	n := via
	for i := 0; i < 3 && e.ps[n].Now != ""; i++ {
		n = e.ps[n].Now
	}
	return n
}

// spend lets virtual time pass during a probe. The watcher keeps polling the
// line report meanwhile and cuts the pass short when users start failing.
func (e fieldEngine) spend(d time.Duration) bool {
	f := e.f
	for ; d > 0; d -= linesEvery {
		f.clock = f.clock.Add(min(d, linesEvery))
		if f.interrupt() {
			return false
		}
	}
	return true
}
func (e fieldEngine) probe(_ context.Context, via, target string, size int, guard bool) sample {
	f := e.f
	n := e.leaf(via)
	if f.stuck[via] || !f.lostAt[n].IsZero() {
		if !e.spend(probeTimeout) || f.stuck[via] {
			return sample{}
		}
		return sample{Failed: true, Timeout: true}
	}
	f.clock = f.clock.Add(probeNormal)
	return sample{Valid: true, Reachable: true, Duration: probeNormal, Leaf: n}
}
func (e fieldEngine) live(ctx context.Context, lane int, node, target string) sample {
	return e.probe(ctx, node, target, 0, true)
}
func (e fieldEngine) inspect(context.Context) (map[string]proxy, []connection, error) {
	f := e.f
	for n, at := range f.lostAt {
		if p := e.ps[n]; p.Alive && f.clock.Sub(at) >= engineNotices {
			p.Alive = false
			e.ps[n] = p
		}
	}
	var conns []connection
	for _, u := range f.active {
		pair := e.ps[u].Now
		conn := connection{Chains: []string{e.ps[pair].Now, pair, u}}
		conn.Metadata.SourceIP = "192.0.2.15"
		conns = append(conns, conn)
	}
	return e.ps, conns, nil
}

// lines is what the forwarder would report: pairs whose users are failing on
// both lines, and the lines real connections found dead.
func (e fieldEngine) lines(context.Context) (*linestat.Snapshot, error) {
	f := e.f
	if !f.forwarder {
		return nil, nil
	}
	s := &linestat.Snapshot{Mode: "hedge", Forwarder: "test", At: f.clock, Members: map[string]linestat.Member{}, Groups: map[string]linestat.Group{}}
	for pair := range f.plan.Pairs {
		s.Groups[pair] = linestat.Group{Now: e.ps[pair].Now}
	}
	for _, u := range f.active {
		pair := e.ps[u].Now
		var since time.Time
		dead := true
		for _, n := range f.plan.Pairs[pair] {
			at := f.lostAt[n]
			if at.IsZero() {
				dead = false
				continue
			}
			seen := at.Add(clientNotices)
			if f.clock.Before(seen) {
				dead = false
				continue
			}
			s.Members[n] = linestat.Member{LastDead: &seen}
			if seen.After(since) {
				since = seen
			}
		}
		if dead {
			g := s.Groups[pair]
			g.Distress = &linestat.Distress{Since: since, Last: f.clock, Count: 3 + int(f.clock.Sub(since).Seconds()), Destinations: 3}
			s.Groups[pair] = g
		}
	}
	return s, nil
}

// newField builds a topology of n lines from two subscriptions. Every line
// leads two pairs, as in the rendered topology.
func newField(t *testing.T, n, units int, forwarder bool) *field {
	t.Helper()
	dir := t.TempDir()
	r := mihomo.NewRenderer(config.DataPlaneConfig{ConfigPath: filepath.Join(dir, "config.yaml")})
	f := &field{t: t, forwarder: forwarder, lostAt: map[string]time.Time{}, stuck: map[string]bool{}}
	c, err := New(r, config.TakeoverConfig{Enabled: true, DailyMiB: 128, Targets: []string{"one", "two"}}, config.ClashAPIConfig{}, nil, nil, nil, func(ev notify.Event) {
		f.events = append(f.events, strings.TrimPrefix(ev.Type, "takeover_"))
	})
	if err != nil {
		t.Fatal(err)
	}
	line := func(i int) string { return fmt.Sprintf("s%d/L%02d", i%2, i%n) }
	plan := &mihomo.Topology{Generation: "gen", Units: map[string]string{}, Choices: map[string][]string{}, Members: map[string][]string{}, Pairs: map[string][]string{}, LiveLanes: 6}
	e := &simulation{ps: map[string]proxy{"gen": {}}, slow: map[string]bool{}, lost: map[string]bool{}}
	for i := 0; i < n; i++ {
		plan.Members[""] = append(plan.Members[""], line(i))
		e.ps[line(i)] = proxy{Alive: true}
		for _, step := range []int{1, 3} {
			name := fmt.Sprintf("P%02d+%d", i, step)
			plan.Pairs[name] = []string{line(i), line(i + step)}
			plan.Choices[""] = append(plan.Choices[""], name)
			e.ps[name] = proxy{Now: line(i), All: plan.Pairs[name]}
		}
	}
	c.state.Choices = map[string]string{}
	for i := 0; i < units; i++ {
		u := fmt.Sprintf("u%02d", i)
		pair := fmt.Sprintf("P%02d+1", i%n)
		plan.Units[u] = ""
		e.ps[u] = proxy{Now: pair, All: plan.Choices[""]}
		c.state.Choices[u] = pair
	}
	f.c, f.e, f.plan = c, e, plan
	c.engine = fieldEngine{e, f}
	c.state.Plan, c.state.Generation = plan, plan.Generation
	c.updateView(plan)
	f.start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.clock = f.start
	c.now = func() time.Time { return f.clock }
	return f
}

// interrupt is the watcher: it cancels a pass that is busy with something
// else when the report shows a pair that needs relief.
func (f *field) interrupt() bool {
	if !f.forwarder || f.c.relieving.Load() {
		return false
	}
	ls, _ := f.c.engine.lines(context.Background())
	if !f.c.needsRelief(ls, f.clock) {
		return false
	}
	if cancel := f.c.cancelPass.Load(); cancel != nil {
		(*cancel)()
	}
	f.woken = true
	return true
}

// run lets the controller work until the given time or until done reports
// true, and returns when that happened.
func (f *field) run(until time.Duration, done func() bool) (time.Duration, bool) {
	for f.clock.Sub(f.start) < until {
		f.woken = false
		f.c.cycle(context.Background())
		if done != nil && done() {
			return f.clock.Sub(f.start), true
		}
		// Sleep until the controller's own timer, or until the watcher
		// sees a pair in need. A pass the watcher cut short is followed by
		// the next one at once.
		for wait := f.c.nextWake(); wait > 0 && !f.woken; wait -= linesEvery {
			f.clock = f.clock.Add(min(wait, linesEvery))
			if f.interrupt() {
				break
			}
		}
	}
	return f.clock.Sub(f.start), false
}

func (f *field) lose(at time.Duration, lines ...string) {
	for _, n := range lines {
		f.lostAt[n] = f.start.Add(at)
	}
}

// served reports whether a unit is on a line that works.
func (f *field) served(u string) bool {
	pair := f.e.ps[u].Now
	return f.lostAt[f.e.ps[pair].Now].IsZero()
}

// hang leaves n units with an unfinished older move whose checks never get
// an answer: the slow work a rescue used to queue behind.
func (f *field) hang(n int) {
	var units []string
	for u := range f.plan.Units {
		units = append(units, u)
	}
	sort.Strings(units)
	for _, u := range units[len(units)-n:] {
		f.stuck[u] = true
		f.c.state.Repairs[u] = &trial{Unit: u, After: f.c.state.Choices[u], Reason: "recheck", Task: f.c.taskID(), Started: f.clock, Applied: f.clock, Recover: true}
	}
}

// outage loses both lines of the first active unit's pair at 30s and returns
// how long that unit's users were without service.
func outage(t *testing.T, forwarder bool, lines, hung int) time.Duration {
	f := newField(t, lines, 3*lines, forwarder)
	f.active = []string{"u00", "u05", "u09"}
	f.hang(hung)
	const at = 30 * time.Second
	f.run(at, nil)
	f.lose(at, f.plan.Pairs["P00+1"]...)
	end, ok := f.run(at+20*time.Minute, func() bool { return f.served("u00") })
	if !ok {
		t.Fatalf("forwarder=%v lines=%d hung=%d: unit never rescued; events %v", forwarder, lines, hung, f.events)
	}
	return end - at
}

func TestDistressShortensDoubleLoss(t *testing.T) {
	for _, sc := range []struct{ lines, hung int }{{12, 0}, {12, 9}, {31, 0}, {31, 9}} {
		stock := outage(t, false, sc.lines, sc.hung)
		ours := outage(t, true, sc.lines, sc.hung)
		t.Logf("RESCUE %d lines, %d older moves stuck: both lines of an active pair lost -> unit served again after %v with the stock engine, %v with the line report", sc.lines, sc.hung, stock.Round(time.Second), ours.Round(time.Second))
		if ours > 30*time.Second || ours >= stock {
			t.Errorf("%d lines, %d hung: %v with the report, %v without", sc.lines, sc.hung, ours, stock)
		}
	}
}

func TestShortOutageIsLeftAlone(t *testing.T) {
	for _, sc := range []struct {
		length time.Duration
		moved  bool
	}{{5 * time.Second, false}, {12 * time.Second, false}, {25 * time.Second, true}} {
		f := newField(t, 12, 36, true)
		f.active = []string{"u00"}
		const at = 30 * time.Second
		f.run(at, nil)
		pair := f.plan.Pairs["P00+1"]
		f.lose(at, pair...)
		f.run(at+sc.length, nil)
		for _, n := range pair {
			delete(f.lostAt, n)
			p := f.e.ps[n]
			p.Alive = true
			f.e.ps[n] = p
		}
		f.run(at+2*time.Minute, nil)
		moved := f.e.ps["u00"].Now != "P00+1"
		t.Logf("BLIP   both lines silent for %v: unit moved=%v", sc.length, moved)
		if moved != sc.moved {
			t.Errorf("outage of %v: moved=%v", sc.length, moved)
		}
	}
}

func TestStockEngineBehavesAsBefore(t *testing.T) {
	c, e, _, tick := fixture(t)
	e.conns = nil
	e.down("A", "B")
	tick(0)
	if e.writes != 0 {
		t.Fatal("moved before the second confirmation")
	}
	tick(10)
	if e.ps["u"].Now != "CA" || c.TakeoverStatus().Lines.Forwarder != "" || c.TakeoverLines() != nil || c.nextWake() != 10*time.Second {
		t.Fatalf("%v %+v", e.ps["u"], c.TakeoverStatus().Lines)
	}
}

func TestLineReportReachesStatusAndEvents(t *testing.T) {
	f := newField(t, 6, 12, true)
	f.active = []string{"u00"}
	f.run(20*time.Second, nil)
	if s := f.c.TakeoverStatus().Lines; s.Forwarder != "test" || s.Mode != "hedge" || len(s.Avoided) != 0 || len(s.Distress) != 0 {
		t.Fatalf("%+v", s)
	}
	at := f.clock
	rep := &linestat.Snapshot{Mode: "hedge", Forwarder: "test", At: at, Groups: map[string]linestat.Group{}, Members: map[string]linestat.Member{"s0/L04": {AvoidedAt: &at}}}
	f.e.report = rep
	f.c.engine = f.e
	for i := 0; i < 3; i++ {
		if err := f.c.step(context.Background(), f.plan); err != nil {
			t.Fatal(err)
		}
	}
	if s := f.c.TakeoverStatus().Lines; !slices.Equal(s.Avoided, []string{"s0/L04"}) {
		t.Fatalf("%+v", s)
	}
	n := 0
	for _, ev := range f.events {
		if ev == "line_avoided" {
			n++
		}
	}
	if n != 1 || f.c.TakeoverLines() != rep {
		t.Fatalf("line_avoided reported %d times: %v", n, f.events)
	}
}
