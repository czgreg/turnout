package takeover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

type simulation struct {
	report    *linestat.Snapshot
	ps        map[string]proxy
	conns     []connection
	writes    int
	ambiguous bool
	lost      map[string]bool
	slow      map[string]bool
	unknown   bool
	overload  bool
}

func (e *simulation) lines(context.Context) (*linestat.Snapshot, error) { return e.report, nil }
func (e *simulation) inspect(context.Context) (map[string]proxy, []connection, error) {
	return e.ps, e.conns, nil
}
func (e *simulation) read(_ context.Context, n string) (proxy, error) {
	p, ok := e.ps[n]
	if !ok {
		return proxy{}, errAbsent
	}
	return p, nil
}
func (e *simulation) selectMember(_ context.Context, u, name string) error {
	p := e.ps[u]
	if !slices.Contains(p.All, name) {
		return errors.New("outside policy")
	}
	p.Now = name
	e.ps[u] = p
	e.writes++
	if e.ambiguous {
		return context.DeadlineExceeded
	}
	return nil
}
func (e *simulation) probe(_ context.Context, via, target string, size int, guard bool) sample {
	if e.unknown {
		return sample{}
	}
	n := via
	for i := 0; i < 3 && e.ps[n].Now != ""; i++ {
		n = e.ps[n].Now
	}
	if e.lost[n] {
		return sample{Failed: true}
	}
	d := 100 * time.Millisecond
	if size > 0 && (e.slow[n] || e.overload && via == "u") {
		d = 4 * time.Second
	}
	return sample{Valid: true, Reachable: true, Duration: d, Leaf: n}
}
func (e *simulation) live(ctx context.Context, lane int, node, target string) sample {
	return e.probe(ctx, node, target, 0, true)
}
func (e *simulation) doh(ctx context.Context, node, target string) bool {
	return !e.lost[node] && !e.unknown
}
func (e *simulation) down(nodes ...string) {
	for _, n := range nodes {
		p := e.ps[n]
		p.Alive = false
		e.ps[n] = p
		e.lost[n] = true
	}
}

func fixture(t *testing.T) (*Controller, *simulation, *mihomo.Topology, func(int)) {
	t.Helper()
	dir := t.TempDir()
	r := mihomo.NewRenderer(config.DataPlaneConfig{ConfigPath: filepath.Join(dir, "config.yaml")})
	c, err := New(r, config.TakeoverConfig{Enabled: true, DailyMiB: 128, Targets: []string{"one", "two"}}, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := &mihomo.Topology{Generation: "gen", Units: map[string]string{"u": "", "v": ""}, Choices: map[string][]string{"": {"AB", "BC", "CA"}}, Members: map[string][]string{"": {"A", "B", "C"}}, Pairs: map[string][]string{"AB": {"A", "B"}, "BC": {"B", "C"}, "CA": {"C", "A"}}}
	e := &simulation{ps: map[string]proxy{"gen": {}}, slow: map[string]bool{}, lost: map[string]bool{}}
	for n, p := range plan.Pairs {
		e.ps[n] = proxy{Now: p[0], All: p}
		e.ps[p[0]] = proxy{Alive: true}
	}
	for u := range plan.Units {
		e.ps[u] = proxy{Now: "AB", All: plan.Choices[""]}
	}
	conn := connection{Chains: []string{"A", "AB", "u"}}
	conn.Metadata.SourceIP = "192.0.2.15"
	e.conns = []connection{conn}
	c.engine = e
	plan.LiveLanes = 6
	c.state.Plan, c.state.Generation = plan, plan.Generation
	c.state.Choices = map[string]string{"u": "AB", "v": "AB"}
	c.updateView(plan)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	c.now = func() time.Time { return now }
	tick := func(sec int) {
		t.Helper()
		now = start.Add(time.Duration(sec) * time.Second)
		if err := c.step(context.Background(), plan); err != nil {
			t.Fatal(sec, err)
		}
	}
	return c, e, plan, tick
}
func TestQualityMigrationAndRollback(t *testing.T) {
	for _, overload := range []bool{false, true} {
		c, e, _, tick := fixture(t)
		e.slow["A"] = true
		for _, s := range []int{0, 10, 40, 90} {
			tick(s)
		}
		if e.writes != 0 {
			t.Fatal("switched before 90s of comparisons")
		}
		tick(100)
		if e.writes != 1 || e.ps["v"].Now != "AB" || c.state.Pending == nil {
			t.Fatal("no isolated canary", e.writes)
		}
		e.overload = overload
		for _, s := range []int{110, 140, 200} {
			tick(s)
		}
		if (e.ps["u"].Now == "AB") != overload || c.state.Pending != nil {
			t.Fatal(e.ps, c.state.Pending)
		}
		if overload && len(c.state.Isolated) == 0 {
			t.Fatal("no candidate isolation")
		}
		if !overload && len(c.state.Cooldown) == 0 {
			t.Fatal("no success cooldown")
		}
	}
}
func TestNoChurnWhenEveryoneSlow(t *testing.T) {
	_, e, _, tick := fixture(t)
	for _, n := range []string{"A", "B", "C"} {
		e.slow[n] = true
	}
	for _, s := range []int{0, 10, 40, 90, 100} {
		tick(s)
	}
	if e.writes != 0 {
		t.Fatal("migrated without improvement")
	}
}
func TestStandbyRepairLeavesPrimaryIntact(t *testing.T) {
	c, e, p, tick := fixture(t)
	e.down("B")
	p.Choices[""] = append(p.Choices[""], "AC")
	p.Pairs["AC"] = []string{"A", "C"}
	e.ps["u"] = proxy{Now: "AB", All: p.Choices[""]}
	e.ps["AC"] = proxy{Now: "A", All: p.Pairs["AC"]}
	tick(0)
	tick(10)
	if c.state.Pending != nil || e.ps["u"].Now != "AC" || e.ps["v"].Now != "AB" {
		t.Fatal(e.ps)
	}
}

func TestRescueNoTrafficAndNoBudget(t *testing.T) {
	c, e, _, tick := fixture(t)
	e.conns = nil
	e.down("A", "B")
	c.cfg.DailyMiB = 0
	tick(0)
	if e.writes != 0 {
		t.Fatal("acted without fresh confirmation")
	}
	tick(10)
	tick(20)
	if e.ps["u"].Now != "CA" || e.writes != 1 || c.state.Pending != nil {
		t.Fatal(e.ps)
	}
}
func TestNativeHoldAndLostResponse(t *testing.T) {
	c, e, p, _ := fixture(t)
	e.down("A")
	e.ps["AB"] = proxy{Now: "B", All: p.Pairs["AB"]}
	e.ambiguous = true
	if !errors.Is(c.step(context.Background(), p), context.DeadlineExceeded) {
		t.Fatal("test needs ambiguous write")
	}
	recovered, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil || recovered.state.Repairs["u"] == nil {
		t.Fatal("missing durable intent", err)
	}
	recovered.engine = e
	recovered.now = func() time.Time { return c.now().Add(10 * time.Second) }
	recovered.resume(context.Background())
	if recovered.view.Load() == nil {
		t.Fatal("no view after restart")
	}
	recovered.cycle(context.Background())
	if e.writes != 1 || recovered.pending("u") != nil || recovered.state.Choices["u"] != "BC" {
		t.Fatal("retry overwrote already applied intent")
	}
}
func TestWatchdogDoesNotWithdrawOnWorkingBackup(t *testing.T) {
	c, e, _, _ := fixture(t)
	ctx := context.Background()
	e.down("A", "B")
	if !c.Check(ctx).OK {
		t.Fatal("lost working alternative")
	}
	e.unknown = true
	if !c.Check(ctx).Unknown {
		t.Fatal("unknown treated as failure")
	}
	e.unknown = false
	e.down("C")
	if r := c.Check(ctx); r.OK || r.Unknown {
		t.Fatal(r)
	}
}
func TestPublisherSerializesAndRejectsUnappliedGeneration(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(dir, "config.yaml")}
	cfg.ApplyDefaults()
	cfg.URLTest.NodePattern = ""
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "192.0.2.0/30"}).WithLoadBalance(true)
	out := []subscribe.Outbound{}
	for _, n := range []string{"s1/a", "s2/b", "s3/c"} {
		out = append(out, subscribe.Outbound{"type": "trojan", "tag": n, "server": "relay.example", "server_port": 443, "password": "test"})
	}
	e := &simulation{ps: map[string]proxy{}}
	reject := false
	calls := 0
	apply := func(ctx context.Context, path string) error {
		calls++
		if reject {
			return errors.New("rejected")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var cfg struct {
			Groups []struct {
				Name    string   `yaml:"name"`
				Members []string `yaml:"proxies"`
			} `yaml:"proxy-groups"`
		}
		if err = yaml.Unmarshal(b, &cfg); err != nil {
			return err
		}
		e.ps = map[string]proxy{}
		for _, g := range cfg.Groups {
			e.ps[g.Name] = proxy{Now: g.Members[0], All: g.Members}
		}
		return context.DeadlineExceeded
	}
	c, err := New(r, config.TakeoverConfig{Targets: []string{"one", "two"}}, config.ClashAPIConfig{}, nil, apply, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.engine = e
	ctx := context.Background()
	if err := c.Publish(ctx, out); err != nil {
		t.Fatal(err)
	}
	v := c.view.Load()
	if v == nil || !strings.HasPrefix(v.plan.Generation, "ta-gen-") {
		t.Fatal("missing confirmation")
	}
	if err := c.Publish(ctx, out); err != nil || calls != 1 {
		t.Fatal("unnecessary reload", err, calls)
	}
	old, _ := os.ReadFile(r.Path())
	reject = true
	out[0]["server"] = "new.example"
	if c.Publish(ctx, out) == nil {
		t.Fatal("ignored rejection")
	}
	current, _ := os.ReadFile(r.Path())
	if !slices.Equal(old, current) || c.view.Load().plan.Generation != v.plan.Generation {
		t.Fatal("published rejected revision")
	}
}
