package lab

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// drive issues four requests a second and runs the given actions on the way.
func drive(e *engine, w *world, dur time.Duration, actions map[time.Duration]func()) (n, failed int, worst time.Duration) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	t0 := time.Now()
	for at := time.Duration(0); at < dur; at += 250 * time.Millisecond {
		time.Sleep(time.Until(t0.Add(at)))
		if f := actions[at]; f != nil {
			go f()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, d, _ := task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 10*time.Second, "")
			mu.Lock()
			n++
			if !ok {
				failed++
			}
			if d > worst {
				worst = d
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return
}

// TestManagement checks what the control program depends on: the management
// API fields, the connection table, reloads and the engine's health checks.
func TestManagement(t *testing.T) {
	need(t)
	w := newWorld(t)
	var mu sync.Mutex
	fields := map[string]string{}
	t.Run("arms", func(t *testing.T) {
		for _, a := range allArms {
			t.Run(a.name, func(t *testing.T) {
				t.Parallel()
				mu.Lock()
				e := startEngine(t, w, a, options{})
				mu.Unlock()
				defer e.stop()
				managementArm(t, w, e, func(f string) {
					mu.Lock()
					fields[a.name] = f
					mu.Unlock()
				})
			})
		}
	})
	for name, f := range fields {
		if f != fields[official.name] {
			t.Errorf("%s: management API fields differ from the stock engine: %q vs %q", name, f, fields[official.name])
		}
	}
}

func managementArm(t *testing.T, w *world, e *engine, record func(string)) {
	{
		log := func(format string, args ...any) { t.Logf("MGMT %-11s "+format, append([]any{e.name}, args...)...) }
		pair := func() map[string]any {
			m := map[string]any{}
			_, _ = e.call("GET", "/proxies/pair", nil, &m)
			return m
		}
		alive := func(name string) any {
			m := map[string]any{}
			_, _ = e.call("GET", "/proxies/"+name, nil, &m)
			return m["alive"]
		}
		p := pair()
		record(keys(p))
		log("fields  /proxies/pair keys=[%s] type=%v now=%v all=%v alive=%v", keys(p), p["type"], p["now"], p["all"], p["alive"])
		all := struct {
			Proxies map[string]map[string]any `json:"proxies"`
		}{}
		_, _ = e.call("GET", "/proxies", nil, &all)
		ver := map[string]any{}
		_, _ = e.call("GET", "/version", nil, &ver)
		log("fields  /proxies has %d entries; unit.now=%v unit.type=%v pair.type=%v; /version=%v", len(all.Proxies), all.Proxies["unit"]["now"], all.Proxies["unit"]["type"], all.Proxies["pair"]["type"], ver["version"])
		chain, exit, ok := inflight(e, w)
		log("chain   healthy: engine reports [%s], origin saw exit %s, ok=%v", chain, exit, ok)

		delay := map[string]any{}
		code, _ := e.call("GET", "/group/pair/delay?url="+url.QueryEscape(pulseURL)+"&timeout=2000", nil, &delay)
		log("api     GET /group/pair/delay -> %d members=%s", code, keys(delay))
		code, _ = e.call("PUT", "/proxies/pair", map[string]string{"name": "labB"}, nil)
		p = pair()
		log("api     PUT /proxies/pair labB -> %d fixed=%v now=%v", code, p["fixed"], p["now"])
		code, _ = e.call("DELETE", "/proxies/pair", nil, nil)
		p = pair()
		log("api     DELETE /proxies/pair -> %d fixed=%q now=%v", code, p["fixed"], p["now"])
		code, _ = e.call("PUT", "/proxies/unit", map[string]string{"name": "labB"}, nil)
		ok, _, exit = task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 5*time.Second, "")
		log("api     PUT /proxies/unit labB -> %d, next request ok=%v exit=%s", code, ok, exit)
		code, _ = e.call("PUT", "/proxies/unit", map[string]string{"name": "pair"}, nil)
		ok, _, exit = task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 5*time.Second, "")
		log("api     PUT /proxies/unit pair -> %d, next request ok=%v exit=%s", code, ok, exit)

		reload := func(how string) func() {
			return func() {
				switch how {
				case "path":
					code, err := e.call("PUT", "/configs?force=true", map[string]string{"path": filepath.Join(e.dir, "config.yaml")}, nil)
					if err != nil || code != 204 {
						t.Errorf("%s reload by path: %d %v", e.name, code, err)
					}
				case "payload":
					data, _ := os.ReadFile(filepath.Join(e.dir, "config.yaml"))
					code, err := e.call("PUT", "/configs?force=true", map[string]string{"payload": string(data)}, nil)
					if err != nil || code != 204 {
						t.Errorf("%s reload by payload: %d %v", e.name, code, err)
					}
				case "hup":
					_ = e.cmd.Process.Signal(syscall.SIGHUP)
				}
			}
		}
		three := map[time.Duration]func(){3 * time.Second: reload("path"), 6 * time.Second: reload("payload"), 9 * time.Second: reload("hup")}
		n, failed, worst := drive(e, w, 12*time.Second, three)
		// Rebuilding the listeners on reload drops the odd in-flight
		// connection on every arm, the stock engine included. That floor is
		// what the dead-line run below is compared against.
		reloadFloor := failed
		p = pair()
		log("reload  healthy, 3 reloads under traffic: n=%d failed=%d worst=%dms; after: type=%v now=%v", n, failed, worst.Milliseconds(), p["type"], p["now"])
		bad := map[string]any{}
		code, _ = e.call("PUT", "/configs?force=true", map[string]string{"payload": "proxies: [oops"}, &bad)
		ok, _, _ = task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 5*time.Second, "")
		log("reload  invalid config -> %d (%v); still serving ok=%v", code, bad["message"] != nil, ok)
		if code != 400 || !ok {
			t.Errorf("%s: invalid config: %d, serving=%v", e.name, code, ok)
		}
		code, _ = e.call("PUT", "/configs?force=true", map[string]string{"path": "relative.yaml"}, nil)
		code2, _ := e.call("PUT", "/configs?force=true", map[string]string{"path": "/etc/passwd"}, nil)
		log("reload  relative path -> %d, path outside the safe directories -> %d", code, code2)
		if code != 400 || code2 != 400 {
			t.Errorf("%s: unsafe reload paths answered %d and %d", e.name, code, code2)
		}
		code, _ = e.call("PATCH", "/configs", map[string]string{"log-level": "warning"}, nil)
		code2, _ = e.call("GET", "/configs", nil, nil)
		log("api     PATCH /configs -> %d, GET /configs -> %d", code, code2)

		ls, lcode := e.lines()
		up := map[string]any{}
		ucode, _ := e.call("POST", "/upgrade", nil, &up)
		ucode2, _ := e.call("POST", "/upgrade/", nil, nil)
		log("own     GET /turnout/lines -> %d mode=%q reloads=%d groups=%d members=%d; POST /upgrade -> %d, /upgrade/ -> %d", lcode, ls.Mode, ls.Reloads, len(ls.Groups), len(ls.Members), ucode, ucode2)
		if e.bin == envForwarder {
			want := "off"
			if e.hedge != nil {
				want = e.hedge["mode"].(string)
			}
			if lcode != 200 || ls.Mode != want || ls.Reloads != 4 || ucode != 403 || ucode2 != 403 {
				t.Errorf("%s: lines %d mode=%q reloads=%d, upgrade %d/%d", e.name, lcode, ls.Mode, ls.Reloads, ucode, ucode2)
			}
			if _, wrapped := ls.Groups["pair"]; wrapped != (want != "off") {
				t.Errorf("%s: pair wrapped=%v", e.name, wrapped)
			}
		} else if lcode != 404 {
			t.Errorf("stock engine answered %d on the line report", lcode)
		}

		pa, pb := e.a.pulses.Load(), e.b.pulses.Load()
		time.Sleep(21 * time.Second)
		log("health  idle 21s after reloads: pulses A +%d, B +%d", e.a.pulses.Load()-pa, e.b.pulses.Load()-pb)

		// Relay A now accepts connections and never answers. The engine's
		// own health state needs a check cycle to notice.
		e.a.mode.Store(fMute)
		for k := 1; k <= 3; k++ {
			chain, exit, ok = inflight(e, w)
			p = pair()
			log("chain   mute #%d: engine reports [%s], origin saw exit %s, ok=%v; pair.now=%v labA.alive=%v", k, chain, exit, ok, p["now"], alive("labA"))
			if e.name == hedge.name && (!ok || !strings.HasPrefix(chain, "labB") || exit != "B") {
				t.Errorf("hedge arm: chain %q exit %s ok=%v", chain, exit, ok)
			}
		}
		n, failed, worst = drive(e, w, 12*time.Second, three)
		p = pair()
		log("reload  relay A mute, 3 reloads under traffic: n=%d failed=%d worst=%dms (healthy reloads lost %d); after: now=%v%s", n, failed, worst.Milliseconds(), reloadFloor, p["now"], lineNote(e))
		if e.name == hedge.name && failed > reloadFloor {
			t.Errorf("hedge arm lost %d requests across reloads with a dead line, more than the %d its reloads cost on a healthy line", failed, reloadFloor)
		}
	}
}

// TestCommandLine checks the flags the deployment uses: -v, -t and -d.
func TestCommandLine(t *testing.T) {
	need(t)
	for _, bin := range []string{envOfficial, envForwarder} {
		out, err := exec.Command(os.Getenv(bin), "-v").CombinedOutput()
		first := strings.SplitN(string(out), "\n", 2)[0]
		t.Logf("CLI   %-24s -v: %q err=%v", bin, strings.TrimSpace(string(out)), err)
		if f := strings.Fields(first); err != nil || len(f) < 3 || f[0] != "Mihomo" || f[2] != "v1.19.26" {
			t.Errorf("%s: version line %q", bin, first)
		}
		for name, c := range map[string]struct {
			text string
			ok   bool
		}{
			"valid":            {"mode: rule\nproxies: []\nrules: [\"MATCH,DIRECT\"]\n", true},
			"valid with ours":  {"mode: rule\nrules: [\"MATCH,DIRECT\"]\nturnout: {hedge: {mode: hedge, scope: [10.0.0.0/8]}}\n", true},
			"broken yaml":      {"proxies: [oops", false},
			"unknown group":    {"mode: rule\nproxy-groups: [{name: g, type: fallback, proxies: [missing]}]\n", false},
			"bad turnout mode": {"mode: rule\nrules: [\"MATCH,DIRECT\"]\nturnout: {hedge: {mode: sometimes}}\n", bin == envOfficial},
		} {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(c.text), 0600)
			out, err := exec.Command(os.Getenv(bin), "-d", dir, "-t").CombinedOutput()
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			t.Logf("CLI   %-24s -t %-17s exit-ok=%v last=%q", bin, name, err == nil, lines[len(lines)-1])
			if (err == nil) != c.ok {
				t.Errorf("%s -t %s: err=%v", bin, name, err)
			}
		}
	}
}

// TestThroughput measures the relay path after the first exchange. The plain
// download keeps TLS out of the test process so the engine dominates.
func TestThroughput(t *testing.T) {
	need(t)
	w := newWorld(t)
	es := startAll(t, w, allArms, options{})
	plain := func(e *engine) (float64, error) {
		c, err := connectVia(e.port, w.plainAddr)
		if err != nil {
			return 0, err
		}
		defer c.Close()
		start := time.Now()
		fmt.Fprintf(c, "GET /blob HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		n, _ := io.Copy(io.Discard, c)
		if n < 384<<20 {
			return 0, fmt.Errorf("short read %d", n)
		}
		return float64(n) / (1 << 20) / time.Since(start).Seconds(), nil
	}
	secure := func(e *engine) (float64, error) {
		tr := transport(e.port, w.pool, "", false)
		defer tr.CloseIdleConnections()
		start := time.Now()
		r, err := (&http.Client{Transport: tr}).Get("https://" + w.tlsAddr + "/blob")
		if err != nil {
			return 0, err
		}
		defer r.Body.Close()
		n, _ := io.Copy(io.Discard, r.Body)
		if n != 384<<20 {
			return 0, fmt.Errorf("short read %d", n)
		}
		return float64(n) / (1 << 20) / time.Since(start).Seconds(), nil
	}
	for _, kind := range []struct {
		name string
		f    func(*engine) (float64, error)
	}{{"plain", plain}, {"tls", secure}} {
		res := make([][]float64, len(es))
		for round := 0; round < 15; round++ {
			for i, e := range es {
				v, err := kind.f(e)
				if err != nil {
					t.Fatal(e.name, err)
				}
				res[i] = append(res[i], v)
			}
		}
		for i, e := range es {
			sort.Float64s(res[i])
			t.Logf("SPEED %-6s %-12s 384MiB x15: median=%.0f MiB/s min=%.0f max=%.0f", kind.name, e.name, res[i][7], res[i][0], res[i][14])
		}
	}
}

// splitConn sends the first write in two pieces, the way a ClientHello larger
// than one segment can reach the gateway.
type splitConn struct {
	net.Conn
	done bool
}

func (c *splitConn) Write(p []byte) (int, error) {
	if c.done || len(p) < 64 {
		return c.Conn.Write(p)
	}
	c.done = true
	if _, err := c.Conn.Write(p[:len(p)/2]); err != nil {
		return 0, err
	}
	time.Sleep(40 * time.Millisecond)
	n, err := c.Conn.Write(p[len(p)/2:])
	return len(p)/2 + n, err
}

func splitTask(e *engine, w *world) bool {
	c, err := connectVia(e.port, w.tlsAddr)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	tc := tls.Client(&splitConn{Conn: c}, &tls.Config{RootCAs: w.pool, ServerName: "example.com"})
	if err = tc.Handshake(); err != nil {
		return false
	}
	fmt.Fprintf(tc, "GET /task HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	d, err := io.ReadAll(resp.Body)
	return err == nil && len(d) == 2048
}

// TestSplitHello checks the first-flight hedge when the ClientHello arrives in
// two pieces, with and without the engine's sniffer (production runs with it).
func TestSplitHello(t *testing.T) {
	need(t)
	w := newWorld(t)
	for _, a := range []arm{official, hedge} {
		for _, sniff := range []bool{true, false} {
			e := startEngine(t, w, a, options{sniff: sniff})
			warm := 0
			for i := 0; i < 4; i++ {
				if splitTask(e, w) {
					warm++
				}
			}
			e.a.mode.Store(fMute)
			okN := 0
			for i := 0; i < 8; i++ {
				if splitTask(e, w) {
					okN++
				}
				time.Sleep(200 * time.Millisecond)
			}
			t.Logf("SPLIT %-11s sniffer=%-5v healthy %d/4 ok; relay A mute: %d/8 ok%s", e.name, sniff, warm, okN, lineNote(e))
			if e.name == hedge.name && sniff && okN != 8 {
				t.Errorf("with the sniffer on, %d of 8 split hellos were rescued", okN)
			}
			e.stop()
		}
	}
}

// TestScale reloads a topology of production size: 232 nodes, 258 fallback
// pairs and 2,048 selector units.
func TestScale(t *testing.T) {
	need(t)
	w := newWorld(t)
	big := func(doc map[string]any) {
		base := doc["proxies"].([]map[string]any)
		var proxies []map[string]any
		for i := 0; i < 232; i++ {
			proxies = append(proxies, map[string]any{"name": fmt.Sprintf("n%03d", i), "type": "http", "server": "127.0.0.1", "port": base[i%2]["port"]})
		}
		var groups []map[string]any
		for i := 0; i < 258; i++ {
			groups = append(groups, map[string]any{"name": fmt.Sprintf("p%03d", i), "type": "fallback", "url": pulseURL, "interval": 10, "lazy": true, "proxies": []string{fmt.Sprintf("n%03d", (2*i)%232), fmt.Sprintf("n%03d", (2*i+1)%232)}})
		}
		for i := 0; i < 2048; i++ {
			groups = append(groups, map[string]any{"name": fmt.Sprintf("u%04d", i), "type": "select", "proxies": []string{fmt.Sprintf("p%03d", i%258), fmt.Sprintf("p%03d", (i+1)%258)}})
		}
		groups = append(groups, map[string]any{"name": "unit", "type": "select", "proxies": []string{"u0000"}})
		doc["proxies"], doc["proxy-groups"] = proxies, groups
	}
	for _, a := range allArms {
		e := startEngine(t, w, a, options{doc: big})
		rss := func() string {
			d, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", e.cmd.Process.Pid))
			for _, l := range strings.Split(string(d), "\n") {
				if strings.HasPrefix(l, "VmRSS:") {
					return strings.Join(strings.Fields(l)[1:], "")
				}
			}
			return "?"
		}
		before := rss()
		var ds []float64
		for k := 0; k < 7; k++ {
			start := time.Now()
			code, err := e.call("PUT", "/configs?force=true", map[string]string{"path": filepath.Join(e.dir, "config.yaml")}, nil)
			if err != nil || code != 204 {
				t.Fatal(e.name, code, err)
			}
			ds = append(ds, float64(time.Since(start).Milliseconds()))
			time.Sleep(300 * time.Millisecond)
		}
		sort.Float64s(ds)
		start := time.Now()
		all := struct {
			Proxies map[string]map[string]any `json:"proxies"`
		}{}
		_, _ = e.call("GET", "/proxies", nil, &all)
		list := time.Since(start)
		start = time.Now()
		ls, lcode := e.lines()
		report := time.Since(start)
		ok, _, exit := task(e.port, "https://"+w.tlsAddr+"/task", w.pool, 5*time.Second, "")
		t.Logf("SCALE %-12s reload x7: median=%.0fms min=%.0fms max=%.0fms; GET /proxies %d entries in %dms; line report -> %d, %d groups, %d members in %dms; RSS %s -> %s; request ok=%v exit=%s", e.name, ds[3], ds[0], ds[6], len(all.Proxies), list.Milliseconds(), lcode, len(ls.Groups), len(ls.Members), report.Milliseconds(), before, rss(), ok, exit)
		if a.hedge != nil && (len(ls.Groups) != 258 || len(ls.Members) != 232) {
			t.Errorf("%s: report covers %d groups and %d members", e.name, len(ls.Groups), len(ls.Members))
		}
		e.stop()
	}
}

// TestScope turns hedging on for one client address only. The other client,
// and the control program's probe listener, must see exactly what the stock
// engine gives them.
func TestScope(t *testing.T) {
	need(t)
	w := newWorld(t)
	scoped := hedge.with("fwd-scoped", map[string]any{"scope": []string{"127.0.0.2/32"}})
	for _, a := range []arm{official, scoped, hedge} {
		e := startEngine(t, w, a, options{})
		e.a.mode.Store(fMute)
		// Everything is sent within two seconds, before the engine's own
		// health check can notice the line and move everybody.
		var mu sync.Mutex
		var wg sync.WaitGroup
		res := map[string]int{}
		for i := 0; i < 8; i++ {
			for name, c := range map[string]struct {
				port int
				from string
			}{"in scope": {e.port, "127.0.0.2"}, "outside": {e.port, "127.0.0.3"}, "probe": {e.port + 1, "127.0.0.2"}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if ok, _, _ := task(c.port, "https://"+w.tlsAddr+"/task", w.pool, 1500*time.Millisecond, c.from); ok {
						mu.Lock()
						res[name]++
						mu.Unlock()
					}
				}()
			}
			time.Sleep(200 * time.Millisecond)
		}
		wg.Wait()
		t.Logf("SCOPE %-11s relay A mute, 8 requests each in the first 2s: client 127.0.0.2 %d ok, client 127.0.0.3 %d ok, probe listener %d ok%s", e.name, res["in scope"], res["outside"], res["probe"], lineNote(e))
		switch e.name {
		case scoped.name:
			if res["in scope"] != 8 || res["outside"] != 0 {
				t.Errorf("scoped: in scope %d of 8, outside %d of 8", res["in scope"], res["outside"])
			}
		case hedge.name:
			if res["in scope"] != 8 || res["outside"] != 8 {
				t.Errorf("unscoped: %d and %d of 8", res["in scope"], res["outside"])
			}
		}
		e.stop()
	}
}

// TestSlowLine runs a pair whose preferred line is healthy but slower than
// the default delay: 300ms to the first byte. A fixed delay races every
// connection; a delay that follows the line leaves it alone.
func TestSlowLine(t *testing.T) {
	need(t)
	w := newWorld(t)
	fixed := hedge.with("fwd-fixed", map[string]any{"delay-min-ms": 150, "delay-max-ms": 150})
	es := startAll(t, w, []arm{official, fixed, hedge}, options{})
	for _, e := range es {
		e.a.firstLag.Store(int64(300 * time.Millisecond))
	}
	const warm = 15 * time.Second
	recs := run(es, "https://"+w.tlsAddr+"/task", w.pool, 60*time.Second, nil)
	for i, e := range es {
		s := summarize(recs[i], warm)
		t.Logf("SLOW  %-11s line A answers after 300ms: %s relayA=%d relayB=%d%s", e.name, s, e.a.hits.Load(), e.b.hits.Load(), lineNote(e))
	}
}

// TestDeadDestination mixes requests to a destination that never answers
// with normal ones, then breaks the preferred line.
func TestDeadDestination(t *testing.T) {
	need(t)
	w := newWorld(t)
	es := startAll(t, w, []arm{official, hedge}, options{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Millisecond):
				}
				go func() { _, _, _ = task(e.port, "https://"+w.deadAddr+"/", w.pool, 1500*time.Millisecond, "") }()
			}
		}()
	}
	const warm = 10 * time.Second
	recs := run(es, "https://"+w.tlsAddr+"/task", w.pool, 40*time.Second, map[time.Duration]func(){warm: func() {
		for _, e := range es {
			e.a.mode.Store(fMute)
		}
	}})
	close(stop)
	wg.Wait()
	for i, e := range es {
		s := summarize(recs[i], warm)
		t.Logf("DEAD  %-11s 10 requests/s to a silent destination, line A mute at 10s: %s relayA=%d relayB=%d%s", e.name, s, e.a.hits.Load(), e.b.hits.Load(), lineNote(e))
		if e.name == hedge.name && s.failed != 0 {
			t.Errorf("%d requests failed", s.failed)
		}
	}
}
