// Package lab compares the forwarder with the stock engine as running
// processes. Every test starts real binaries against relays and origins on
// loopback, so it runs only inside an isolated network namespace; see
// scripts/forwarder-lab.sh. Without the two binaries the tests skip.
package lab

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
)

const (
	envOfficial  = "FORWARDER_LAB_OFFICIAL"
	envForwarder = "FORWARDER_LAB_FORWARDER"
	pulseURL     = "http://192.0.2.10/pulse"
)

const (
	fOK int32 = iota
	// fRefuse answers the CONNECT with an error.
	fRefuse
	// fStall accepts the connection and never answers the CONNECT.
	fStall
	// fFlaky stalls half of the connections.
	fFlaky
	// fMute answers the CONNECT and never returns a byte from the origin.
	fMute
)

type relay struct {
	mode         atomic.Int32
	hits, pulses atomic.Int64
	// firstLag delays the first bytes coming back from the origin.
	firstLag atomic.Int64
	mu       sync.Mutex
	rnd      *rand.Rand
	// A relay reaches every allowed destination through its own port, so
	// the origin can tell which relay carried a request.
	dest map[string]string
}

func (st *relay) fault() int32 {
	m := st.mode.Load()
	if m == fFlaky {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.rnd.Intn(2) == 0 {
			return fStall
		}
		return fOK
	}
	return m
}

func relayServer(st *relay) *httptest.Server {
	hold := func(c net.Conn) {
		_ = c.SetDeadline(time.Now().Add(40 * time.Second))
		_, _ = io.Copy(io.Discard, c)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pulse := strings.HasPrefix(r.Host, "192.0.2.10")
		if pulse {
			st.pulses.Add(1)
		}
		m := st.fault()
		if m == fRefuse {
			w.WriteHeader(502)
			return
		}
		if m == fStall {
			if cli, _, err := w.(http.Hijacker).Hijack(); err == nil {
				hold(cli)
				cli.Close()
			}
			return
		}
		if r.Method != http.MethodConnect {
			w.WriteHeader(204)
			return
		}
		target, ok := st.dest[r.Host]
		if !pulse && !ok {
			w.WriteHeader(403)
			return
		}
		cli, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer cli.Close()
		fmt.Fprint(cli, "HTTP/1.1 200 Connection established\r\n\r\n")
		if pulse {
			if m == fMute {
				hold(cli)
				return
			}
			_ = cli.SetDeadline(time.Now().Add(time.Second))
			if _, err = http.ReadRequest(rw.Reader); err == nil {
				fmt.Fprint(cli, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
			}
			return
		}
		up, err := net.DialTimeout("tcp", target, time.Second)
		if err != nil {
			return
		}
		defer up.Close()
		st.hits.Add(1)
		go func() {
			_, _ = io.Copy(up, cli)
			up.Close()
		}()
		if m == fMute {
			_, _ = io.Copy(io.Discard, up)
			return
		}
		buf := make([]byte, 64<<10)
		first := true
		for {
			n, err := up.Read(buf)
			// A line that goes mute takes its open tunnels with it.
			if n > 0 && st.mode.Load() != fMute {
				if first {
					first = false
					time.Sleep(time.Duration(st.firstLag.Load()))
				}
				if _, werr := cli.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}))
}

// world is the destination side: one TLS origin and one plain origin, each
// listening once per relay, plus a destination that never answers.
type world struct {
	tlsAddr, plainAddr, deadAddr string
	perRelay                     [2]map[string]string
	pool                         *x509.CertPool
	close                        []func()
}

func newWorld(t *testing.T) *world {
	w := &world{pool: x509.NewCertPool()}
	blob := bytes.Repeat([]byte("k"), 1<<20)
	handler := func(exit string) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("X-Exit", exit)
			switch r.URL.Path {
			case "/slow":
				rw.(http.Flusher).Flush()
				time.Sleep(2 * time.Second)
				_, _ = rw.Write(blob[:2048])
			case "/poll":
				// A long poll: the request is answered only after a wait.
				time.Sleep(9 * time.Second)
				_, _ = rw.Write(blob[:2048])
			case "/blob":
				for i := 0; i < 384; i++ {
					if _, err := rw.Write(blob); err != nil {
						return
					}
				}
			default:
				_, _ = rw.Write(blob[:2048])
			}
		})
	}
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := dead.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	w.deadAddr = dead.Addr().String()
	w.close = append(w.close, func() { dead.Close() })
	var cert []tls.Certificate
	for i, exit := range []string{"A", "B"} {
		ts := httptest.NewUnstartedServer(handler(exit))
		// A client that gives up mid-handshake is part of every fault test.
		ts.Config.ErrorLog = log.New(io.Discard, "", 0)
		ts.EnableHTTP2 = true
		if cert != nil {
			ts.TLS = &tls.Config{Certificates: cert}
		}
		ts.StartTLS()
		ps := httptest.NewServer(handler(exit))
		w.close = append(w.close, ts.Close, ps.Close)
		if i == 0 {
			cert = ts.TLS.Certificates
			w.pool.AddCert(ts.Certificate())
			w.tlsAddr, w.plainAddr = ts.Listener.Addr().String(), ps.Listener.Addr().String()
		}
		w.perRelay[i] = map[string]string{w.tlsAddr: ts.Listener.Addr().String(), w.plainAddr: ps.Listener.Addr().String(), w.deadAddr: w.deadAddr}
	}
	t.Cleanup(func() {
		for _, f := range w.close {
			f()
		}
	})
	return w
}

// arm is one way of running the data plane.
type arm struct {
	name string
	bin  string
	// hedge is the `turnout.hedge` section; nil leaves it out.
	hedge map[string]any
}

var (
	official = arm{name: "official", bin: envOfficial}
	off      = arm{name: "fwd-off", bin: envForwarder}
	observe  = arm{name: "fwd-observe", bin: envForwarder, hedge: map[string]any{"mode": "observe"}}
	hedge    = arm{name: "fwd-hedge", bin: envForwarder, hedge: map[string]any{"mode": "hedge"}}
	allArms  = []arm{official, off, observe, hedge}
)

func (a arm) with(name string, kv map[string]any) arm {
	h := map[string]any{}
	for k, v := range a.hedge {
		h[k] = v
	}
	for k, v := range kv {
		h[k] = v
	}
	return arm{name: name, bin: a.bin, hedge: h}
}

// races groups the race detector's reports in an engine log by the two
// accesses that raced (top three frames each). A kind is the forwarder's when
// one of the two accesses is made by forwarder code itself. A kind whose
// accesses are both made by engine functions is the engine's, including when
// the forwarder is further up the stack: reloading through the engine's own
// ApplyConfig is what the stock binary does too.
func races(log []byte) (ours, engine map[string]int) {
	ours, engine = map[string]int{}, map[string]int{}
	for _, block := range strings.Split(string(log), "WARNING: DATA RACE")[1:] {
		if end := strings.Index(block, "=================="); end >= 0 {
			block = block[:end]
		}
		var sig []string
		access, depth, mine, found := false, 0, false, false
		for _, line := range strings.Split(block, "\n") {
			switch {
			case line == "":
			case !strings.HasPrefix(line, " "):
				access = !strings.HasPrefix(line, "Goroutine")
				depth, found = 0, false
				if access {
					sig = append(sig, strings.Fields(line)[0]+":")
				}
			case access && !strings.HasPrefix(line, "      "):
				fn := strings.TrimSpace(line)
				if i := strings.Index(fn, "("); i > 0 && !strings.HasPrefix(fn, "(") {
					if j := strings.LastIndex(fn[:i], "/"); j >= 0 {
						fn = fn[j+1:]
					}
				}
				// The accessing function is the first frame outside the
				// runtime and the standard library's own primitives.
				if raw := strings.TrimSpace(line); !found && !strings.HasPrefix(raw, "runtime.") && !strings.HasPrefix(raw, "sync.") && !strings.HasPrefix(raw, "sync/") && !strings.HasPrefix(raw, "internal/") {
					found = true
					mine = mine || strings.Contains(raw, "turnout-gateway/internal/forwarder")
				}
				if depth++; depth <= 3 {
					sig = append(sig, fn)
				}
			}
		}
		if key := strings.Join(sig, " "); mine {
			ours[key]++
		} else {
			engine[key]++
		}
	}
	return ours, engine
}

type engine struct {
	arm
	a, b    *relay
	port    int
	api     string
	dir     string
	cmd     *exec.Cmd
	cleanup []func()
}

func (e *engine) stop() {
	for j := len(e.cleanup) - 1; j >= 0; j-- {
		e.cleanup[j]()
	}
	e.cleanup = nil
}

// need skips without the binaries and refuses to run outside an isolated
// namespace: the lab starts proxies and breaks them on purpose.
func need(t *testing.T) {
	if os.Getenv(envForwarder) == "" || os.Getenv(envOfficial) == "" {
		t.Skipf("set %s and %s to run the forwarder lab (scripts/forwarder-lab.sh)", envOfficial, envForwarder)
	}
	ifs, err := net.Interfaces()
	if runtime.GOOS != "linux" || err != nil || len(ifs) != 1 || ifs[0].Name != "lo" || os.Geteuid() == 0 {
		t.Fatal("the forwarder lab runs only as a non-root user in a loopback-only Linux namespace")
	}
}

type options struct {
	sniff bool
	// doc edits the configuration before it is written.
	doc func(doc map[string]any)
}

var nextPort atomic.Int32

func startEngine(t *testing.T, w *world, a arm, opt options) *engine {
	dir := t.TempDir()
	e := &engine{arm: a, dir: dir}
	var proxies []map[string]any
	for i, tag := range []string{"labA", "labB"} {
		st := &relay{rnd: rand.New(rand.NewSource(int64(7 + i))), dest: w.perRelay[i]}
		s := relayServer(st)
		e.cleanup = append(e.cleanup, s.Close)
		proxies = append(proxies, map[string]any{"name": tag, "type": "http", "server": "127.0.0.1", "port": s.Listener.Addr().(*net.TCPAddr).Port})
		if i == 0 {
			e.a = st
		} else {
			e.b = st
		}
	}
	groups := []map[string]any{
		{"name": "pair", "type": "fallback", "url": pulseURL, "interval": 10, "lazy": true, "proxies": []string{"labA", "labB"}},
		{"name": "unit", "type": "select", "proxies": []string{"pair", "labB"}},
		{"name": "warm", "type": "load-balance", "strategy": "consistent-hashing", "url": pulseURL, "interval": 10, "lazy": false, "proxies": []string{"labA", "labB"}},
	}
	base := 12100 + int(nextPort.Add(1))*10
	// Clients reach their unit through the rule table, as production
	// traffic does. A listener bound to a group is how the control program
	// probes, and the forwarder deliberately leaves probes alone; the second
	// listener is one of those.
	listeners := []map[string]any{
		{"name": "in-client", "type": "http", "listen": "127.0.0.1", "port": base},
		{"name": "in-probe", "type": "http", "listen": "127.0.0.1", "port": base + 1, "proxy": "unit"},
	}
	doc := map[string]any{"external-controller": fmt.Sprintf("127.0.0.1:%d", base+9), "log-level": "warning", "mode": "rule", "proxies": proxies, "proxy-groups": groups, "listeners": listeners, "rules": []string{"MATCH,unit"}}
	if a.hedge != nil {
		doc["turnout"] = map[string]any{"hedge": a.hedge}
	}
	if opt.sniff {
		doc["sniffer"] = map[string]any{"enable": true, "parse-pure-ip": true, "override-destination": false, "sniff": map[string]any{"TLS": map[string]any{"ports": []string{"1-65535"}}}}
	}
	if opt.doc != nil {
		opt.doc(doc)
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	e.cmd = exec.Command(os.Getenv(a.bin), "-d", dir)
	logf, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	e.cmd.Stdout, e.cmd.Stderr = logf, logf
	if err = e.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	e.cleanup = append(e.cleanup, func() {
		_ = e.cmd.Process.Kill()
		_ = e.cmd.Wait()
		d, _ := os.ReadFile(logf.Name())
		if keep := os.Getenv("FORWARDER_LAB_LOGDIR"); keep != "" {
			_ = os.WriteFile(filepath.Join(keep, fmt.Sprintf("%s-%d.log", a.name, time.Now().UnixNano())), d, 0600)
		}
		if n := bytes.Count(d, []byte("WARNING: DATA RACE")); n > 0 {
			ours, engine := races(d)
			t.Logf("RACE %s: %d reports; %d kinds have an access in forwarder code, %d kinds are between engine functions", a.name, n, len(ours), len(engine))
			for sig, c := range ours {
				t.Logf("RACE   forwarder x%d %s", c, sig)
			}
			for sig, c := range engine {
				t.Logf("RACE   engine    x%d %s", c, sig)
			}
			if len(ours) > 0 {
				t.Errorf("%s: the race detector reported an access in forwarder code", a.name)
			}
		} else if t.Failed() {
			t.Log(a.name, string(d[max(0, len(d)-1500):]))
		}
		logf.Close()
	})
	e.port, e.api = base, fmt.Sprintf("http://127.0.0.1:%d", base+9)
	ready := false
	for i := 0; i < 150 && !ready; i++ {
		ready, _, _ = task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 3*time.Second, "")
		if !ready {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !ready {
		e.stop()
		t.Fatal("engine not ready: ", a.name)
	}
	return e
}

func startAll(t *testing.T, w *world, arms []arm, opt options) []*engine {
	var es []*engine
	for _, a := range arms {
		es = append(es, startEngine(t, w, a, opt))
	}
	t.Cleanup(func() {
		for _, e := range es {
			e.stop()
		}
	})
	return es
}

func stopAll(es []*engine) {
	for _, e := range es {
		e.stop()
	}
}

func transport(port int, pool *x509.CertPool, from string, keepAlive bool) *http.Transport {
	u := url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	tr := &http.Transport{Proxy: http.ProxyURL(&u), DisableKeepAlives: !keepAlive, TLSClientConfig: &tls.Config{RootCAs: pool}}
	if from != "" {
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
		tr.DialContext = d.DialContext
	}
	return tr
}

// task fetches one small page through the engine, on a new connection, from
// the given loopback source address.
func task(port int, target string, pool *x509.CertPool, timeout time.Duration, from string) (bool, time.Duration, string) {
	tr := transport(port, pool, from, false)
	defer tr.CloseIdleConnections()
	hc := http.Client{Transport: tr, Timeout: timeout}
	start := time.Now()
	r, err := hc.Get(target)
	if err != nil {
		return false, time.Since(start), ""
	}
	defer r.Body.Close()
	d, err := io.ReadAll(r.Body)
	return err == nil && r.StatusCode == 200 && len(d) == 2048, time.Since(start), r.Header.Get("X-Exit")
}

func (e *engine) call(method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, e.api+path, rd)
	req.Header.Set("Content-Type", "application/json")
	hc := http.Client{Timeout: 15 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && len(data) > 0 {
		_ = json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

// lines reads the forwarder's line report. The stock engine has none.
func (e *engine) lines() (linestat.Snapshot, int) {
	var s linestat.Snapshot
	code, _ := e.call("GET", linestat.Path, nil, &s)
	return s, code
}

func keys(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

type rec struct {
	at   time.Duration
	ok   bool
	d    time.Duration
	exit string
}

type summary struct {
	n, failed, over1s, over500 int
	p50, p95, max              float64
	lastBad                    float64
	exitChanges                int
	finalExit                  string
}

func summarize(rs []rec, from time.Duration) summary {
	sort.Slice(rs, func(a, b int) bool { return rs[a].at < rs[b].at })
	s := summary{lastBad: -1}
	var ok []float64
	prev := ""
	for _, r := range rs {
		if r.at < from {
			if r.ok {
				prev = r.exit
			}
			continue
		}
		s.n++
		switch {
		case !r.ok:
			s.failed++
		case r.d > time.Second:
			s.over1s++
		case r.d > 500*time.Millisecond:
			s.over500++
		}
		if !r.ok || r.d > time.Second {
			s.lastBad = (r.at - from).Seconds()
		}
		if r.ok {
			ok = append(ok, float64(r.d.Milliseconds()))
			if prev != "" && r.exit != prev {
				s.exitChanges++
			}
			prev = r.exit
		}
	}
	sort.Float64s(ok)
	q := func(p float64) float64 {
		if len(ok) == 0 {
			return -1
		}
		return ok[min(len(ok)-1, int(p*float64(len(ok))))]
	}
	s.p50, s.p95, s.max, s.finalExit = q(0.5), q(0.95), q(1), prev
	return s
}

func (s summary) String() string {
	return fmt.Sprintf("n=%d failed=%d over1s=%d 0.5-1s=%d okP50=%.0fms okP95=%.0fms okMax=%.0fms lastBadAt=%.1fs exitChanges=%d finalExit=%s", s.n, s.failed, s.over1s, s.over500, s.p50, s.p95, s.max, s.lastBad, s.exitChanges, s.finalExit)
}

func lineNote(e *engine) string {
	s, code := e.lines()
	if code != 200 {
		return fmt.Sprintf(" lines=%d", code)
	}
	a, g := s.Members["labA"], s.Groups["pair"]
	avoided := a.AvoidedAt != nil
	return fmt.Sprintf(" | mode=%s now=%s conns=%d hedgedDials=%d hedgedFirst=%d altWon=%d bothDead=%d unhedged=%d | labA lead=%d ok=%d slow=%d dead=%d noResponse=%d wouldHedge=%d dialFails=%d reaped=%d avoided=%v firstP99=%.0fms", s.Mode, g.Now, g.Conns, g.HedgedDials, g.HedgedFirst, g.AltWon, g.BothDead, g.Unhedged, a.Lead, a.OK, a.Slow, a.Dead, a.NoResponse, a.WouldHedge, a.DialFails, a.Reaped, avoided, a.FirstP99)
}

// run issues one request every 250ms to each engine and applies the actions
// at their times.
func run(es []*engine, target string, pool *x509.CertPool, span time.Duration, actions map[time.Duration]func()) [][]rec {
	recs := make([][]rec, len(es))
	var mu sync.Mutex
	var wg sync.WaitGroup
	t0 := time.Now()
	for at := time.Duration(0); at < span; at += 250 * time.Millisecond {
		time.Sleep(time.Until(t0.Add(at)))
		if f := actions[at]; f != nil {
			f()
		}
		for i, e := range es {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, d, exit := task(e.port, target, pool, 10*time.Second, "")
				mu.Lock()
				recs[i] = append(recs[i], rec{at, ok, d, exit})
				mu.Unlock()
			}()
		}
	}
	wg.Wait()
	return recs
}

func only(env string, name string) bool {
	v := os.Getenv(env)
	return v == "" || strings.Contains(","+v+",", ","+name+",")
}

// TestFaults breaks the preferred line of a pair in six ways and counts what
// a client sees on each arm.
func TestFaults(t *testing.T) {
	need(t)
	w := newWorld(t)
	const warm, span = 10 * time.Second, 70 * time.Second
	for _, sc := range []struct {
		name  string
		mode  int32
		clear time.Duration
	}{{"healthy", fOK, 0}, {"refuse", fRefuse, 0}, {"stall", fStall, 0}, {"stall-20s", fStall, 20 * time.Second}, {"flaky-50%", fFlaky, 0}, {"mute", fMute, 0}} {
		if !only("FORWARDER_LAB_ONLY", sc.name) {
			continue
		}
		es := startAll(t, w, allArms, options{})
		time.Sleep(1500 * time.Millisecond)
		actions := map[time.Duration]func(){warm: func() {
			for _, e := range es {
				e.a.mode.Store(sc.mode)
			}
		}}
		if sc.clear > 0 {
			actions[warm+sc.clear] = func() {
				for _, e := range es {
					e.a.mode.Store(fOK)
				}
			}
		}
		recs := run(es, "https://"+w.tlsAddr+"/task", w.pool, span, actions)
		for i, e := range es {
			s := summarize(recs[i], warm)
			t.Logf("FAULT %-10s %-12s %s pulsesA=%d pulsesB=%d%s", sc.name, e.name, s, e.a.pulses.Load(), e.b.pulses.Load(), lineNote(e))
			if e.name == hedge.name && s.failed != 0 {
				t.Errorf("%s: %d requests failed with hedging on", sc.name, s.failed)
			}
		}
		stopAll(es)
	}
}

type connList struct {
	Connections []struct {
		Chains []string `json:"chains"`
	} `json:"connections"`
}

// inflight opens one slow request, reads the engine's connection table while
// it is open, and returns the chain the engine reports next to the exit the
// origin actually saw.
func inflight(e *engine, w *world) (chain string, exit string, ok bool) {
	type out struct {
		ok   bool
		exit string
	}
	done := make(chan out, 1)
	go func() {
		ok, _, exit := task(e.port, "https://"+w.tlsAddr+"/slow", w.pool, 6*time.Second, "")
		done <- out{ok, exit}
	}()
	time.Sleep(1200 * time.Millisecond)
	var cs connList
	_, _ = e.call("GET", "/connections", nil, &cs)
	var chains []string
	for _, c := range cs.Connections {
		chains = append(chains, strings.Join(c.Chains, "<"))
	}
	o := <-done
	return strings.Join(chains, " | "), o.exit, o.ok
}

func connectVia(port int, target string) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 || br.Buffered() != 0 {
		c.Close()
		return nil, fmt.Errorf("connect: %v", err)
	}
	return c, nil
}
