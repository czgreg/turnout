package takeover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
)

func TestColdStartUnavailableInventoryDoesNotReplaceRoutes(t *testing.T) {
	c, e, p, _ := fixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer server.Close()
	mgr := subscribe.NewManagerWithFetch([]config.SubscriptionEntry{{Name: "test", URL: server.URL, Enabled: true}}, time.Second, "fixture")
	p.Policy = c.PolicyID()
	c.state.Source = mgr.PolicyID()
	if err := c.persist(); err != nil {
		t.Fatal(err)
	}
	good := []byte("known-good")
	if err := os.WriteFile(c.Path(), good, 0600); err != nil {
		t.Fatal(err)
	}
	next, err := New(c.Renderer, c.cfg, config.ClashAPIConfig{}, mgr, func(context.Context, string) error { t.Fatal("applied empty inventory"); return nil }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	next.engine = e
	ctx := context.Background()
	if _, err = mgr.Refresh(ctx); err == nil {
		t.Fatal("fixture should fail")
	}
	if err = next.Publish(ctx, nil); !errors.Is(err, subscribe.ErrUnavailable) {
		t.Fatal(err)
	}
	next.cycle(ctx)
	if v := next.view.Load(); v == nil || v.plan.Generation != p.Generation || next.TakeoverStatus().PublishError == "" {
		t.Fatal("failed to resume authorized version")
	}
	if data, err := os.ReadFile(c.Path()); err != nil || !bytes.Equal(data, good) {
		t.Fatal("overwritten after cold start", err)
	}
	mgr.SetEntries(nil)
	if next.authorized(p) {
		t.Fatal("retired inventory still authorized")
	}
	called := false
	next.apply = func(ctx context.Context, path string) error {
		called = true
		return errors.New("fixture rejects update")
	}
	if err := next.Publish(ctx, nil); !called || err == nil || errors.Is(err, subscribe.ErrUnavailable) {
		t.Fatal("explicit removal treated as transient", err)
	}
}

func TestDisableMigratesOnlyAfterVerifiedLegacyReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	prior := []byte("# ta-gen-old\n")
	if err := os.WriteFile(path, prior, 0600); err != nil {
		t.Fatal(err)
	}
	var reject atomic.Bool
	reject.Store(true)
	var applied atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/configs":
			var body struct {
				Path string `json:"path"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Path == path {
				t.Errorf("not staged: %v", err)
				w.WriteHeader(400)
				return
			}
			data, err := os.ReadFile(body.Path)
			if err != nil || bytes.Contains(data, []byte("ta-gen-")) || !bytes.Contains(data, []byte("proxy-groups:")) {
				t.Errorf("not a legacy render: %v", err)
				w.WriteHeader(400)
				return
			}
			if reject.Load() {
				w.WriteHeader(400)
				return
			}
			applied.Store(true)
			w.WriteHeader(204)
		case "/proxies/ta-quality":
			if applied.Load() {
				w.WriteHeader(404)
				return
			}
			io.WriteString(w, `{"now":"example"}`)
		case "/proxies/out":
			io.WriteString(w, `{"now":"default-pool"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	cfg := config.DataPlaneConfig{ConfigPath: path}
	cfg.ApplyDefaults()
	cfg.ClashAPI.ExternalController = strings.TrimPrefix(api.URL, "http://")
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "192.0.2.0/30"}).WithLoadBalance(true)
	mgr := subscribe.NewManagerWithFetch(nil, time.Second, "fixture")
	dp := dataplane.NewController(cfg.ClashAPI)
	retiring := RetireIfNeeded(r, mgr, dp, cfg.ClashAPI, config.TakeoverConfig{})
	if retiring == nil || !retiring.TakeoverStatus().Enabled {
		t.Fatal("missed active takeover")
	}
	ctx := context.Background()
	if err := retiring.Publish(ctx, nil); err == nil || !retiring.TakeoverStatus().Enabled {
		t.Fatal("retired before activation")
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, prior) {
		t.Fatal("lost startup file", err)
	}
	reject.Store(false)
	if err := retiring.Publish(ctx, nil); err != nil || retiring.TakeoverStatus().Enabled {
		t.Fatal("failed to return to legacy mode", err)
	}
	if again := RetireIfNeeded(r, mgr, dp, cfg.ClashAPI, config.TakeoverConfig{}); again != nil {
		t.Fatal("legacy startup would keep refreshing")
	}
}

func TestPublisherRequiresRealForwarding(t *testing.T) {
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(t.TempDir(), "config.yaml")}
	cfg.ApplyDefaults()
	cfg.URLTest.NodePattern = ""
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "192.0.2.0/30"}).WithLoadBalance(true)
	out := []subscribe.Outbound{{"type": "trojan", "tag": "one/a", "server": "relay.example", "server_port": 443, "password": "never-in-journal"}}
	_, prev, err := r.Compile(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &simulation{}
	var active *mihomo.Topology
	load := func(plan *mihomo.Topology) {
		active = plan
		e.ps = map[string]proxy{plan.Generation: {}, mihomo.DNSSelector: {All: plan.Members[""]}}
		for u, class := range plan.Units {
			e.ps[u] = proxy{Now: plan.Initial[u], All: plan.Choices[class]}
		}
		for pair, nodes := range plan.Pairs {
			e.ps[pair] = proxy{Now: nodes[0], All: nodes}
		}
	}
	load(prev)
	c, err := New(r, config.TakeoverConfig{Targets: []string{"one", "two"}}, config.ClashAPIConfig{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.engine = faultEngine{simulation: e, telemetry: errors.New("connection stats down"), intercept: func(via, target string, size int) (sample, bool) {
		return sample{Failed: true}, active != prev && strings.HasPrefix(via, "ta-u-")
	}}
	ctx := context.Background()
	if err := c.Publish(ctx, out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(c.statePath)
	if err != nil || bytes.Contains(data, []byte("never-in-journal")) {
		t.Fatal("unsafe journal", err)
	}
	old, err := os.ReadFile(r.Path())
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, subscribe.Outbound{"type": "trojan", "tag": "two/b", "server": "new.example", "server_port": 443, "password": "test"})
	_, candidate, err := r.Compile(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.apply = func(ctx context.Context, path string) error {
		if path == r.Path() {
			load(prev)
		} else {
			load(candidate)
		}
		return nil
	}
	if err = c.Publish(ctx, out); err == nil || !strings.Contains(err.Error(), "no verified forwarding") {
		t.Fatal("admitted nonworking version", err)
	}
	current, err := os.ReadFile(r.Path())
	if err != nil || !bytes.Equal(current, old) || active != prev || !c.retry || c.view.Load().plan.Generation != prev.Generation {
		t.Fatal("did not retain a working version", err)
	}
	out[0]["server"] = "replacement.example"
	_, changed, err := r.Compile(out, nil)
	if err != nil || retainsEndpoints(changed, prev) {
		t.Fatal("endpoint replacement authorized old credentials", err)
	}
}
