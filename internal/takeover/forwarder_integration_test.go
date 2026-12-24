package takeover

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

// TestIsolatedForwarder runs the real controller loop against the forwarder
// in hedge mode, with a client that keeps opening connections. It checks the
// two places where the control program acts on what the forwarder learned:
// a unit whose preferred line died is moved to a pair led by the line that
// is carrying it, and a unit that lost both lines is rescued.
//
// Like TestIsolatedMihomo it runs only in a fresh, non-root, loopback-only
// Linux namespace. TAKEOVER_TEST_FORWARDER is the forwarder binary. Pointed
// at the stock engine instead, the same scenario runs as the control arm:
// the numbers are logged and only the eventual rescue is required.
// TAKEOVER_TEST_FAULT picks how a line dies: "stall" (default; it accepts
// connections and never answers) or "refuse" (its port is closed).
func TestIsolatedForwarder(t *testing.T) {
	binary := os.Getenv("TAKEOVER_TEST_FORWARDER")
	if binary == "" {
		t.Skip("requires isolated loopback namespace and the forwarder binary")
	}
	ifs, err := net.Interfaces()
	if err != nil || runtime.GOOS != "linux" || os.Geteuid() == 0 || len(ifs) != 1 || ifs[0].Name != "lo" || !filepath.IsAbs(binary) {
		t.Fatal("not isolated")
	}
	dir := t.TempDir()
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dns-query" {
			w.Header().Set("Content-Type", "application/dns-message")
			w.Write(testDNSAnswer())
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(screenBytes))
		if r.Method != "HEAD" {
			io.WriteString(w, strings.Repeat("x", screenBytes))
		}
	}))
	defer tls.Close()
	ca := filepath.Join(dir, "test.crt")
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", ca)
	var out []subscribe.Outbound
	fault := os.Getenv("TAKEOVER_TEST_FAULT")
	if fault == "" {
		fault = "stall"
	}
	relays := map[string]*httptest.Server{}
	stalled := map[string]*atomic.Bool{}
	over := make(chan struct{})
	defer close(over)
	for _, name := range []string{"red/a", "green/b", "blue/c", "red/d", "green/e", "blue/f"} {
		server := fakeRelay(t, tls.Listener.Addr().String(), &atomic.Int64{})
		defer server.Close()
		relays[name] = server
		flag, carry := &atomic.Bool{}, server.Config.Handler
		stalled[name] = flag
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !flag.Load() {
				carry.ServeHTTP(w, r)
				return
			}
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				<-over
				c.Close()
			}
		})
		out = append(out, subscribe.Outbound{"type": "trojan", "tag": name, "server": "127.0.0.1", "server_port": server.Listener.Addr().(*net.TCPAddr).Port, "password": "lab"})
	}
	kill := func(name string) {
		if fault == "refuse" {
			relays[name].Close()
			return
		}
		stalled[name].Store(true)
	}
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(dir, "config.yaml")}
	cfg.ApplyDefaults()
	cfg.DNS.ProxyDoH = []string{tls.URL + "/dns-query#dns-out"}
	cfg.URLTest.NodePattern = ""
	cfg.URLTest.ProbeURL = "http://192.0.2.10/pulse"
	// The engine's own health check is slow on purpose: what moves traffic
	// in this test has to be the forwarder and the controller.
	cfg.URLTest.HealthCheckInterval = 5 * time.Minute
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "127.0.0.0/16"}).WithLoadBalance(true).WithHedge(config.HedgeConfig{Mode: "hedge"})
	fixture := func(data []byte) []byte {
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["turnout"] == nil {
			t.Fatal("rendered configuration has no turnout section")
		}
		for _, k := range []string{"dns", "rule-providers", "sniffer", "tproxy-port"} {
			delete(doc, k)
		}
		doc["rules"] = []string{"SUB-RULE,(NETWORK,TCP),perterm", "MATCH,REJECT"}
		for _, raw := range doc["proxies"].([]any) {
			p := raw.(map[string]any)
			p["type"] = "http"
			delete(p, "password")
		}
		b, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	data, _, err := r.Compile(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg.ConfigPath, fixture(data), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-d", dir)
	log, err := os.Create(filepath.Join(dir, "engine.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			data, _ := os.ReadFile(log.Name())
			t.Log(string(data[max(0, len(data)-1500):]))
		}
	}()
	dp := dataplane.NewController(cfg.ClashAPI)
	for i := 0; i < 80 && dp.Health(ctx) != nil; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if err = dp.Health(ctx); err != nil {
		t.Fatal(err)
	}
	apply := func(ctx context.Context, path string) error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err = os.WriteFile(path, fixture(raw), 0600); err != nil {
			return err
		}
		return dp.Apply(ctx, path)
	}
	controller, err := New(r, config.TakeoverConfig{Enabled: true, Targets: []string{tls.URL + "/x", tls.URL + "/y"}, DailyMiB: 64}, cfg.ClashAPI, nil, apply, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = controller.Publish(ctx, out); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40 && !controller.Check(ctx).OK; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !controller.Check(ctx).OK {
		t.Fatal("guard not ready")
	}
	plan := controller.view.Load().plan
	u := mihomo.UnitName("", mihomo.PerTerminalKey("127.0.0.1", plan.Subnet))
	choice := func() string { return controller.view.Load().choices[u] }
	// Loopback clients are not counted as activity; this unit is the one
	// the test's client uses.
	controller.work.active[u] = time.Now().Add(time.Hour)

	// The client: a new connection every 250ms, to three destinations in
	// turn, like a browser working through a page. The relays carry every
	// destination to the same origin; the forwarder only sees the names.
	dests := []string{tls.URL, "https://127.0.0.1:444", "https://127.0.0.1:445"}
	var turn atomic.Int64
	var mu sync.Mutex
	type result struct {
		at time.Time
		ok bool
	}
	var results []result
	stop := make(chan struct{})
	var clients sync.WaitGroup
	clients.Add(1)
	go func() {
		defer clients.Done()
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case at := <-tick.C:
				clients.Add(1)
				go func() {
					defer clients.Done()
					c, done := context.WithTimeout(ctx, 8*time.Second)
					defer done()
					s := measure(c, mihomo.TurnoutInternalProxyPort, dests[int(turn.Add(1))%len(dests)], screenBytes)
					mu.Lock()
					results = append(results, result{at, s.Valid})
					mu.Unlock()
				}()
			}
		}
	}()
	count := func(from, to time.Time) (n, failed int, firstOK time.Time) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range results {
			if r.at.Before(from) || !r.at.Before(to) {
				continue
			}
			n++
			if !r.ok {
				failed++
			} else if firstOK.IsZero() || r.at.Before(firstOK) {
				firstOK = r.at
			}
		}
		return
	}
	run, halt := context.WithCancel(ctx)
	var loop sync.WaitGroup
	loop.Add(1)
	go func() { defer loop.Done(); controller.Run(run) }()
	defer func() { halt(); loop.Wait() }()
	wait := func(limit time.Duration, cond func() bool) (time.Duration, bool) {
		began := time.Now()
		for !cond() {
			if time.Since(began) > limit {
				return limit, false
			}
			time.Sleep(200 * time.Millisecond)
		}
		return time.Since(began), true
	}
	time.Sleep(12 * time.Second)
	began := time.Now()
	if n, failed, _ := count(began.Add(-11*time.Second), began.Add(-9*time.Second)); n == 0 || failed != 0 {
		t.Fatalf("healthy baseline: %d of %d failed", failed, n)
	}
	arm := "forwarder"
	if s := controller.TakeoverStatus().Lines; s.Forwarder == "" {
		arm = "stock engine"
	} else if s.Mode != "hedge" {
		t.Fatalf("controller did not read the line report: %+v", s)
	}

	// 1. The preferred line dies. Clients must not notice, and the unit
	// must end up on a pair led by the line that carried it.
	before := choice()
	primary, backup := plan.Pairs[before][0], plan.Pairs[before][1]
	kill(primary)
	killed := time.Now()
	held, ok := wait(3*time.Minute, func() bool {
		p := plan.Pairs[choice()]
		return choice() != before && p[0] == backup && controller.pending(u) == nil
	})
	if !ok {
		t.Fatalf("unit not moved to the surviving line within %v; status %+v", held, controller.TakeoverStatus())
	}
	time.Sleep(9 * time.Second)
	n, failed, _ := count(killed, time.Now().Add(-9*time.Second))
	t.Logf("HOLD   %-12s %-6s preferred line %s lost: %d of %d client requests failed; unit moved to %s (led by %s) after %v; avoided=%v", arm, fault, primary, failed, n, choice(), backup, held.Round(100*time.Millisecond), controller.TakeoverStatus().Lines.Avoided)
	if arm == "forwarder" && failed != 0 {
		t.Errorf("%d client requests failed while the other line of the pair was fine", failed)
	}

	// 2. Both lines of the unit's pair die. Nothing can hide that; the
	// controller has to move the unit, and it learns about it from the
	// clients' failures rather than from its own patrol.
	pair := choice()
	for _, n := range plan.Pairs[pair] {
		kill(n)
	}
	killed = time.Now()
	rescued, ok := wait(4*time.Minute, func() bool {
		p := plan.Pairs[choice()]
		return choice() != pair && p[0] != plan.Pairs[pair][0] && p[0] != plan.Pairs[pair][1] && p[0] != primary
	})
	time.Sleep(3 * time.Second)
	close(stop)
	clients.Wait()
	n, failed, _ = count(killed, time.Now())
	if !ok {
		// The control arm may simply not get there; that is its result.
		t.Logf("RESCUE %-12s %-6s both lines of %s lost: unit NOT moved within %v; %d of %d client requests failed; last event %q", arm, fault, pair, rescued, failed, n, controller.TakeoverStatus().LastEvent)
		if arm == "forwarder" {
			t.Errorf("no rescue within %v; status %+v", rescued, controller.TakeoverStatus())
		}
		return
	}
	_, _, firstOK := count(killed, time.Now())
	t.Logf("RESCUE %-12s %-6s both lines of %s lost: unit moved to %s after %v; %d of %d client requests failed; first success %v after the loss", arm, fault, pair, choice(), rescued.Round(100*time.Millisecond), failed, n, firstOK.Sub(killed).Round(100*time.Millisecond))
	if firstOK.IsZero() || arm == "forwarder" && rescued > 40*time.Second {
		t.Errorf("rescue took %v", rescued)
	}
}
