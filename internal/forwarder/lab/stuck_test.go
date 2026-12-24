package lab

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

// TestStuckConnections follows clients that keep their connection open and
// reuse it, the way browsers and apps do, when the line under it dies. New
// connections can be hedged; a connection that is already open cannot.
func TestStuckConnections(t *testing.T) {
	need(t)
	w := newWorld(t)
	reap := hedge.with("fwd-reap", map[string]any{"stall-after-ms": 3000})
	const warm, span, limit = 10 * time.Second, 60 * time.Second, 20 * time.Second
	for _, proto := range []string{"http/1.1", "h2"} {
		es := startAll(t, w, []arm{official, hedge, reap}, options{})
		recs := make([][]rec, len(es))
		var mu sync.Mutex
		var wg sync.WaitGroup
		clients := make([]*http.Client, len(es))
		for i, e := range es {
			tr := transport(e.port, w.pool, "", true)
			tr.ForceAttemptHTTP2 = proto == "h2"
			clients[i] = &http.Client{Transport: tr}
		}
		t0 := time.Now()
		for at := time.Duration(0); at < span; at += 500 * time.Millisecond {
			time.Sleep(time.Until(t0.Add(at)))
			if at == warm {
				for _, e := range es {
					e.a.mode.Store(fMute)
				}
			}
			for i := range es {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ctx, cancel := context.WithTimeout(context.Background(), limit)
					defer cancel()
					req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+w.tlsAddr+"/task", nil)
					start := time.Now()
					r := rec{at: at}
					if resp, err := clients[i].Do(req); err == nil {
						d, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						r.ok, r.exit = err == nil && len(d) == 2048 && resp.Proto == map[string]string{"h2": "HTTP/2.0", "http/1.1": "HTTP/1.1"}[proto], resp.Header.Get("X-Exit")
					}
					r.d = time.Since(start)
					mu.Lock()
					recs[i] = append(recs[i], r)
					mu.Unlock()
				}()
			}
		}
		wg.Wait()
		for i, e := range es {
			s := summarize(recs[i], warm)
			t.Logf("STUCK %-8s %-11s reused connection, line A mute at 10s, client gives up after 20s: %s%s", proto, e.name, s, lineNote(e))
			clients[i].CloseIdleConnections()
		}
		stopAll(es)
	}
}

// TestLongPollSurvives checks the other side: a request that legitimately
// waits longer than the stall limit, on a line that is fine.
func TestLongPollSurvives(t *testing.T) {
	need(t)
	w := newWorld(t)
	reap := hedge.with("fwd-reap", map[string]any{"stall-after-ms": 3000})
	es := startAll(t, w, []arm{official, reap}, options{})
	for _, e := range es {
		tr := transport(e.port, w.pool, "", true)
		hc := &http.Client{Transport: tr, Timeout: 20 * time.Second}
		ok := 0
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := hc.Get("https://" + w.tlsAddr + "/poll")
				if err != nil {
					return
				}
				d, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err == nil && len(d) == 2048 {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		t.Logf("POLL  %-11s four requests answered after 9s on a healthy line: %d ok%s", e.name, ok, lineNote(e))
		if ok != 4 {
			t.Errorf("%s: %d of 4 long polls completed", e.name, ok)
		}
	}
}
