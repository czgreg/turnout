package takeover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

func installFixture(t *testing.T, m *subscribe.Manager) (*Controller, *simulation) {
	t.Helper()
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(t.TempDir(), "config.yaml")}
	cfg.ApplyDefaults()
	cfg.URLTest.NodePattern = ""
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "192.0.2.0/31"}).WithLoadBalance(true)
	e := &simulation{ps: map[string]proxy{}, lost: map[string]bool{}, slow: map[string]bool{}}
	apply := func(ctx context.Context, path string) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var doc struct {
			Groups []struct {
				Name    string   `yaml:"name"`
				Members []string `yaml:"proxies"`
			} `yaml:"proxy-groups"`
			Proxies []struct {
				Name string `yaml:"name"`
			} `yaml:"proxies"`
		}
		if err = yaml.Unmarshal(b, &doc); err != nil {
			return err
		}
		e.ps = map[string]proxy{}
		for _, g := range doc.Groups {
			e.ps[g.Name] = proxy{Now: g.Members[0], All: g.Members}
		}
		for _, n := range doc.Proxies {
			e.ps[n.Name] = proxy{Alive: true}
		}
		return nil
	}
	c, err := New(r, config.TakeoverConfig{DailyMiB: 8, Targets: []string{"https://one.example/x", "https://two.example/y"}}, cfg.ClashAPI, m, apply, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.engine = e
	return c, e
}
func syntheticInventory() []subscribe.Outbound {
	var out []subscribe.Outbound
	for _, name := range []string{"one/a", "two/b", "three/c"} {
		out = append(out, subscribe.Outbound{"type": "trojan", "tag": name, "server": "relay.example", "server_port": 443, "password": "fixture-password"})
	}
	return out
}
func TestInstallCrashRecoversRunningUnverifiedTopology(t *testing.T) {
	ctx := context.Background()
	c, e := installFixture(t, nil)
	out := syntheticInventory()
	data, plan, err := c.Compile(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.state.Install = &installation{Plan: plan, Choices: maps.Clone(plan.Initial), Digest: sha256.Sum256(data)}
	if err = writeAtomic(c.imagePath(), data); err != nil {
		t.Fatal(err)
	}
	if err = c.persist(); err != nil {
		t.Fatal(err)
	}
	addGraph(e, plan)
	for _, pair := range plan.Initial {
		e.lost[plan.Pairs[pair][0]] = true
	}
	recovered := restart(t, c)
	if recovered.view.Load() == nil || !recovered.state.Unverified || recovered.state.Install != nil || !recovered.TakeoverStatus().RecoveringTopology {
		t.Fatal(recovered.state)
	}
	if _, err = os.Stat(c.imagePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(c.Path()); err != nil || !bytes.Equal(b, data) {
		t.Fatal("missing restart image", err)
	}
	if b, err := os.ReadFile(c.statePath); err != nil || bytes.Contains(b, []byte("fixture-password")) {
		t.Fatal("leaked credentials", err)
	}
	start := time.Now()
	for i := 0; i < 10; i++ {
		recovered.now = func() time.Time { return start.Add(time.Duration(i) * 10 * time.Second) }
		recovered.cycle(ctx)
	}
	if e.writes == 0 || recovered.state.Reserved != 0 {
		t.Fatal("no independent hard rescue", recovered.state)
	}
	if err = recovered.Publish(ctx, out); err != nil || recovered.state.Unverified {
		t.Fatal("admission did not resume", err)
	}
}

type uncertainLoad struct {
	*simulation
	uncertain bool
}

func (e *uncertainLoad) read(ctx context.Context, name string) (proxy, error) {
	if e.uncertain && strings.HasPrefix(name, "ta-gen-") {
		e.uncertain = false
		return proxy{}, context.DeadlineExceeded
	}
	return e.simulation.read(ctx, name)
}
func TestAppliedButReadbackFailsAndOldEndpointIsRevoked(t *testing.T) {
	ctx := context.Background()
	c, e := installFixture(t, nil)
	out := syntheticInventory()
	if err := c.Publish(ctx, out); err != nil {
		t.Fatal(err)
	}
	old := c.state.Generation
	oldDigest := c.state.Plan.Identity["one/a"]
	uncertain := &uncertainLoad{simulation: e}
	c.engine = uncertain
	apply := c.apply
	c.apply = func(ctx context.Context, path string) error {
		if err := apply(ctx, path); err != nil {
			return err
		}
		uncertain.uncertain = true
		return context.DeadlineExceeded
	}
	out[0]["server"] = "replacement.example"
	if err := c.Publish(ctx, out); err == nil {
		t.Fatal("unverified load accepted")
	}
	if c.state.Install != nil || !c.state.Unverified || c.state.Generation == old || c.state.Plan.Identity["one/a"] == oldDigest || c.view.Load().plan.Generation != c.state.Generation {
		t.Fatal(c.state)
	}
	if _, ok := e.ps[c.state.Generation]; !ok {
		t.Fatal("engine left unmanaged")
	}
	c = restart(t, c)
	if err := c.Publish(ctx, out); err != nil || c.state.Unverified {
		t.Fatal(err, c.state)
	}
}

func TestSourceLocalRevocationAndRestorationAfterColdStart(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			io.WriteString(w, "proxies:\n- {name: exit, type: trojan, server: relay.example, port: 443, password: fixture-password}\n")
		case 1:
			w.WriteHeader(403)
		case 2:
			if r.URL.Path == "/a" {
				io.WriteString(w, "proxies: []\n")
			} else {
				io.WriteString(w, "proxies: [invalid")
			}
		}
	}))
	defer srv.Close()
	a := config.SubscriptionEntry{Name: "a", Enabled: true, URL: srv.URL + "/a", Format: "clash", UserAgent: "explicit"}
	b := config.SubscriptionEntry{Name: "b", Enabled: true, URL: srv.URL + "/b", Format: "clash", UserAgent: "explicit"}
	manager := func(entries ...config.SubscriptionEntry) *subscribe.Manager {
		return subscribe.NewManagerWithFetch(entries, time.Second, "fixture")
	}
	ctx := context.Background()
	m := manager(a, b)
	c, _ := installFixture(t, m)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	original := maps.Clone(c.state.Plan.Identity)
	if len(original) != 2 {
		t.Fatal(original)
	}
	for _, step := range []int32{1, 2, 1} {
		mode.Store(step)
		c.source = manager(b, config.SubscriptionEntry{Name: "disabled"}, a)
		c = restart(t, c)
		if _, err := c.source.Refresh(ctx); err == nil {
			t.Fatal("expected incomplete refresh")
		}
		if err := c.Publish(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if step == 2 {
			delete(original, "a/exit")
		}
		if !maps.Equal(original, c.state.Plan.Identity) {
			t.Fatal("wrong restored identities", step, c.state.Plan.Identity, original)
		}
		raw, err := os.ReadFile(c.statePath)
		if err != nil || bytes.Contains(raw, []byte(srv.URL)) || bytes.Contains(raw, []byte("fixture-password")) {
			t.Fatal("unsafe inventory journal", err)
		}
	}
}
func TestRetirementWithOneUnavailableSourceSeparatesEpochs(t *testing.T) {
	var activated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good":
			io.WriteString(w, "proxies:\n- {name: edge, type: trojan, server: relay.example, port: 443, password: fixture}\n")
		case "/configs":
			activated.Store(true)
			w.WriteHeader(204)
		case "/proxies/out":
			io.WriteString(w, `{"now":"default-pool"}`)
		case "/proxies/default-pool":
			io.WriteString(w, `{"all":["good/edge"]}`)
		case "/proxies/ta-quality":
			if activated.Load() {
				w.WriteHeader(404)
			} else {
				io.WriteString(w, `{"now":"AB"}`)
			}
		default:
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	m := subscribe.NewManagerWithFetch([]config.SubscriptionEntry{{Name: "good", URL: server.URL + "/good", Enabled: true}, {Name: "down", URL: server.URL + "/down", Enabled: true}}, time.Second, "fixture")
	c, _ := installFixture(t, m)
	ctx := context.Background()
	if _, err := m.Refresh(ctx); err == nil {
		t.Fatal("expected partial inventory")
	}
	if err := c.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	c.state.Date = c.now().UTC().Format(time.DateOnly)
	c.state.Reserved = 1234
	if err := c.persist(); err != nil {
		t.Fatal(err)
	}
	api := config.ClashAPIConfig{ExternalController: strings.TrimPrefix(server.URL, "http://")}
	r := RetireIfNeeded(c.Renderer, m, dataplane.NewController(api), api, c.cfg)
	if r == nil || !r.guard.rescueOnly {
		t.Fatal("no previous owner")
	}
	if err := r.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Ready:
	default:
		t.Fatal("handoff blocked")
	}
	next := restart(t, c)
	if !next.state.Retired || next.state.Plan != nil || next.state.Reserved != 1234 || len(next.state.Choices) > 0 || next.view.Load() != nil {
		t.Fatal(next.state)
	}
}
