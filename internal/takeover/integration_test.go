package takeover

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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

// The relay can connect only to this test's TLS fixture, never to the
// host supplied by a CONNECT request.
func fakeRelay(t *testing.T, dest string, counter *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(204)
			return
		}
		upstream, err := net.DialTimeout("tcp", dest, time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		counter.Add(1)
		fmt.Fprint(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go io.Copy(upstream, client)
		io.Copy(client, upstream)
	}))
}

// Only run in a fresh, non-root, loopback-only Linux namespace. Stock tests
// never bind the gateway's ports or require an installed mihomo.
func TestIsolatedMihomo(t *testing.T) {
	binary := os.Getenv("TAKEOVER_TEST_MIHOMO")
	if binary == "" {
		t.Skip("requires isolated loopback namespace")
	}
	ifs, err := net.Interfaces()
	if err != nil || runtime.GOOS != "linux" || os.Geteuid() == 0 || len(ifs) != 1 || ifs[0].Name != "lo" || !filepath.IsAbs(binary) {
		t.Fatal("not isolated")
	}
	dir := t.TempDir()
	requestStarted, release := make(chan struct{}, 1), make(chan struct{})
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dns-query" {
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPost || string(body) != string(dnsQuestion) {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Content-Type", "application/dns-message")
			w.Write(testDNSAnswer())
			return
		}
		if r.URL.Path == "/closed" {
			panic(http.ErrAbortHandler)
		}
		if r.URL.Path == "/hold" {
			requestStarted <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(testBytes))
		if r.Method != "HEAD" {
			io.WriteString(w, strings.Repeat("x", testBytes))
		}
	}))
	defer tls.Close()
	ca := filepath.Join(dir, "test.crt")
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", ca)
	var out []subscribe.Outbound
	relays := map[string]*httptest.Server{}
	counters := map[string]*atomic.Int64{}
	for _, name := range []string{"red/a", "green/b", "blue/c"} {
		counters[name] = &atomic.Int64{}
		server := fakeRelay(t, tls.Listener.Addr().String(), counters[name])
		defer server.Close()
		relays[name] = server
		out = append(out, subscribe.Outbound{"type": "trojan", "tag": name, "server": "127.0.0.1", "server_port": server.Listener.Addr().(*net.TCPAddr).Port, "password": "lab"})
	}
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(dir, "config.yaml")}
	cfg.ApplyDefaults()
	cfg.DNS.ProxyDoH = []string{tls.URL + "/dns-query#dns-out"}
	cfg.URLTest.NodePattern = ""
	cfg.URLTest.ProbeURL = "http://192.0.2.10/pulse"
	cfg.URLTest.HealthCheckInterval = time.Second
	enabled := true
	r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "127.0.0.0/16"}).WithLoadBalance(true).WithPools([]config.PoolConfig{{Name: "work", PerTerminal: &enabled, NodePattern: ".*", DomainSuffix: []string{"example.org"}}})
	// Preserve all Go-rendered groups, sub-rules, selectors and listeners. The
	// lab has neither the production rule-set files nor real provider credentials.
	fixture := func(data []byte) []byte {
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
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
	ctx, cancel := context.WithTimeout(context.Background(), 155*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-d", dir)
	log, err := os.Create(filepath.Join(dir, "engine.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout = log
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			data, _ := os.ReadFile(log.Name())
			t.Log(string(data[max(0, len(data)-1000):]))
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
	v := controller.view.Load()
	u := mihomo.UnitName("", mihomo.PerTerminalKey("127.0.0.1", v.plan.Subnet))
	before := v.choices[u]
	first := v.plan.Pairs[before][0]
	if len(v.plan.Units) != 2048 {
		t.Fatal(len(v.plan.Units))
	}
	for i := 0; i < 40 && !controller.Check(ctx).OK; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !controller.Check(ctx).OK {
		t.Fatal("guard not ready")
	}
	if controller.TakeoverStatus().DNSNode == "" {
		t.Fatal("no verified DoH path")
	}
	if s := controller.engine.probe(ctx, first, tls.URL+"/closed", 0, false); !s.Reachable || s.Failed || s.Valid {
		t.Fatalf("HTTP EOF after verified TLS: %+v", s)
	}
	if s := controller.engine.probe(ctx, u, tls.URL, testBytes, false); !s.Valid || s.Leaf != first {
		t.Fatalf("routed leaf: want %s, got %+v", first, s)
	}
	t.Log("verified DoH, HTTP EOF after TLS and actual routed probe leaf")
	for _, node := range v.plan.Members[""] {
		n := counters[node].Load()
		s := controller.engine.probe(ctx, node, tls.URL, testBytes, false)
		if !s.Valid || counters[node].Load() <= n {
			t.Fatalf("wrong path %s %+v", node, s)
		}
	}
	after := ""
	for _, pair := range v.plan.Choices[""] {
		if v.plan.Pairs[pair][0] != first {
			after = pair
			break
		}
	}
	if err = controller.begin(ctx, v.plan, u, before, after, "hold"); err != nil {
		t.Fatal(err)
	}
	controller = restart(t, controller)
	if controller.pending(u) == nil || controller.UnitPool(u) != "default-pool" {
		t.Fatal("lost unconfirmed selector across restart")
	}
	v = controller.view.Load()
	if err = controller.step(ctx, v.plan); err != nil {
		t.Fatal(err)
	}
	t.Log("controller restart reconciled the unconfirmed selector")
	chosen := v.plan.Pairs[after][0]
	n := counters[chosen].Load()
	if s := measure(ctx, mihomo.TurnoutInternalProxyPort, tls.URL, screenBytes); !s.Valid || counters[chosen].Load() <= n || controller.pending(u) != nil || controller.state.Choices[u] != after {
		t.Fatalf("routed check %+v pending=%+v", s, controller.state.Pending)
	}
	t.Logf("%d units, %s -> %s, fixed and routed TLS verified", len(v.plan.Units), first, chosen)
	done := make(chan sample, 1)
	go func() { done <- measure(ctx, mihomo.TurnoutInternalProxyPort, tls.URL+"/hold", screenBytes) }()
	select {
	case <-requestStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("no routed request")
	}
	_, live, err := controller.engine.inspect(ctx)
	close(release)
	if s := <-done; !s.Valid || err != nil {
		t.Fatal(err, s)
	}
	found := false
	for _, conn := range live {
		if len(conn.Chains) >= 3 && conn.Chains[0] == chosen && conn.Chains[1] == after && conn.Chains[2] == u {
			found = true
		}
	}
	if !found {
		t.Fatalf("cannot associate traffic to selected unit: %+v", live)
	}
	relays[chosen].Close()
	s := controller.engine.probe(ctx, chosen, tls.URL, 0, false)
	t.Logf("stopped relay: %+v", s)
	if !s.Failed || s.Valid {
		t.Fatal("hard loss not classified")
	}
	if !controller.Check(ctx).OK {
		t.Fatal("global outage despite working backup")
	}
	relays[v.plan.Pairs[after][1]].Close()
	deadline := time.Now().Add(8 * time.Second)
	for {
		ps, _, err := controller.engine.inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if bothDown(ps, v.plan.Pairs[after]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both relays stopped but not marked down %v %v", ps[chosen], ps[v.plan.Pairs[after][1]])
		}
		time.Sleep(300 * time.Millisecond)
	}
	controller.work.active[u] = time.Now()
	clock := time.Now()
	controller.now = func() time.Time { return clock }
	for _, sec := range []int{0, 11, 22} {
		clock = clock.Add(time.Duration(sec) * time.Second)
		if err := controller.step(ctx, v.plan); err != nil {
			t.Fatal(err)
		}
	}
	if controller.state.Choices[u] == after || controller.pending(u) != nil {
		t.Fatalf("failed to rescue routed unit: %s %+v", controller.state.Choices[u], controller.state.Pending)
	}
	if got := measure(ctx, mihomo.TurnoutInternalProxyPort, tls.URL, screenBytes); !got.Valid {
		t.Fatal("rescue did not transfer bytes", got)
	}
	t.Log("routed TLS verified after double loss")
	for _, server := range relays {
		server.Close()
	}
	controller.now = time.Now
	started := time.Now()
	until := false
	for i := 1; i <= 3; i++ {
		r := controller.Check(ctx)
		if r.OK || r.Unknown && !r.Collecting {
			t.Fatalf("unclassified full outage: %+v", r)
		}
		if !r.Unknown {
			t.Logf("full outage verified across %d lanes in %d checks (%s)", v.plan.LiveLanes, i, time.Since(started))
			until = true
			break
		}
	}
	if !until {
		t.Fatal("failed to complete full outage sweep")
	}

	t.Run("expanded lanes", func(t *testing.T) {
		relay := fakeRelay(t, tls.Listener.Addr().String(), &atomic.Int64{})
		defer relay.Close()
		port := relay.Listener.Addr().(*net.TCPAddr).Port
		var aliases []subscribe.Outbound
		for i := 0; i < config.MaxTakeoverNodes; i++ {
			class := "default"
			if i >= config.MaxTakeoverNodes/2 {
				class = "work"
			}
			aliases = append(aliases, subscribe.Outbound{"type": "trojan", "tag": fmt.Sprintf("%s/edge-%03d", class, i), "server": "127.0.0.1", "server_port": port, "password": "lab"})
		}
		cfg.URLTest.NodePattern = "^default/"
		cfg.URLTest.HealthCheckInterval = 10 * time.Second
		r := mihomo.NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "127.0.0.0/16"}).WithLoadBalance(true).WithPools([]config.PoolConfig{{Name: "work", PerTerminal: &enabled, NodePattern: "^work/", DomainSuffix: []string{"example.org"}}})
		c, err := New(r, controller.cfg, cfg.ClashAPI, nil, apply, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Publish(ctx, aliases); err != nil {
			t.Fatal(err)
		}
		plan := c.view.Load().plan
		if len(plan.Units) != 2048 || plan.LiveLanes != 64 || len(plan.Members[""])+len(plan.Members["work"]) != 256 {
			t.Fatalf("wrong expanded topology: %d units, %d lanes", len(plan.Units), plan.LiveLanes)
		}
		for _, lane := range []int{31, 32, 63} {
			node := aliases[len(aliases)-1].Tag()
			p, err := c.engine.read(ctx, mihomo.LiveSelector(lane))
			if err != nil || !slices.Contains(p.All, node) || len(p.All) != config.MaxTakeoverNodes {
				t.Fatalf("lane %d: %d members, %v", lane, len(p.All), err)
			}
			got := c.engine.live(ctx, lane, node, tls.URL)
			if !got.Valid {
				t.Fatalf("lane %d could not forward: %+v", lane, got)
			}
		}
		if err = c.checkDNS(ctx, plan); err != nil || c.TakeoverStatus().DNSNode == "" {
			t.Fatalf("expanded lane overwrote DNS: %v", err)
		}
		relay.Close()
		c.positive.Store(nil)
		c.lastLive = aliases[0].Tag()
		clock := time.Now()
		c.now = func() time.Time { return clock }
		began := time.Now()
		for i := 1; i <= config.TakeoverSweepBatches+1; i++ {
			result := c.Check(ctx)
			if result.OK || result.Unknown && !result.Collecting {
				t.Fatalf("incomplete or conflicting sweep at %d: %+v", i, result)
			}
			if !result.Unknown {
				t.Logf("%d candidates x 2 targets via %d lanes; full outage in %d checks (%s)", len(aliases), plan.LiveLanes, i, time.Since(began))
				return
			}
			clock = clock.Add(10 * time.Second)
		}
		t.Fatal("expanded sweep did not finish")
	})
}
