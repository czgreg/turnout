package forwarder

import (
	"testing"
	"time"

	C "github.com/metacubex/mihomo/constant"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
)

type reapBench struct {
	*bench
	flows  map[string]flow
	closed map[string]bool
	probes int
	alive  bool
	t0     time.Time
}

func newReapBench(t *testing.T) *reapBench {
	set := testSettings(lineconf.ModeHedge)
	set.StallAfter = 3 * time.Second
	r := &reapBench{bench: newBench(t, set), flows: map[string]flow{}, closed: map[string]bool{}, t0: time.Now()}
	return r
}

// open makes a client connection that ends up on line A and has exchanged
// one request and reply.
func (r *reapBench) open() (C.Conn, string) {
	r.t.Helper()
	md := r.meta(client)
	c, err := r.dial(md)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { c.Close() })
	if _, err = c.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		r.t.Fatal(err)
	}
	buf := make([]byte, 64)
	if _, err = c.Read(buf); err != nil || c.Chains()[0] != "A" {
		r.t.Fatalf("setup: %v on %v", err, c.Chains())
	}
	key := md.SourceAddress()
	r.flows[key] = flow{up: 18, down: 9, start: r.t0, close: func() error { r.closed[key] = true; return nil }}
	return c, key
}

func (r *reapBench) add(key string, up, down int64) {
	f := r.flows[key]
	f.up, f.down = f.up+up, f.down+down
	r.flows[key] = f
}

func (r *reapBench) sweep(at time.Duration) int {
	return r.reg.sweep(r.t0.Add(at), r.flows, func(*lineConn) bool { r.probes++; return r.alive })
}

func (r *reapBench) kill() {
	m := r.reg.member("A")
	m.judge(verdictDead, r.t0)
	m.judge(verdictDead, r.t0)
}

func TestStuckConnectionOnADeadLineIsClosed(t *testing.T) {
	r := newReapBench(t)
	_, waiting := r.open()
	_, idle := r.open()
	r.sweep(0)
	r.add(waiting, 300, 0)
	r.kill()
	for at := time.Second; at <= 3*time.Second; at += time.Second {
		if n := r.sweep(at); n != 0 {
			t.Fatalf("closed %d connections after %v", n, at)
		}
	}
	if n := r.sweep(4 * time.Second); n != 1 || !r.closed[waiting] || r.closed[idle] || r.probes != 1 {
		t.Fatalf("closed=%d waiting=%v idle=%v probes=%d", n, r.closed[waiting], r.closed[idle], r.probes)
	}
	if got := r.reg.member("A").report().Reaped; got != 1 {
		t.Fatalf("reaped=%d", got)
	}
}

func TestWaitingOnAHealthyLineIsLeftAlone(t *testing.T) {
	r := newReapBench(t)
	_, poll := r.open()
	r.sweep(0)
	r.add(poll, 300, 0)
	r.alive = true
	for at := time.Second; at <= 40*time.Second; at += time.Second {
		if n := r.sweep(at); n != 0 {
			t.Fatalf("closed a long poll after %v", at)
		}
	}
	if r.probes < 6 || r.probes > 8 {
		t.Fatalf("%d probes in 40s, want one every %v", r.probes, probeEvery)
	}
}

func TestOneLostProbeDoesNotCutALongRequest(t *testing.T) {
	// Nothing else says the line is dead, so one failed probe is not enough.
	r := newReapBench(t)
	_, poll := r.open()
	r.sweep(0)
	r.add(poll, 300, 0)
	flaky := func(*lineConn) bool { r.probes++; return r.probes%2 == 0 }
	for at := time.Second; at <= 30*time.Second; at += time.Second {
		if n := r.reg.sweep(r.t0.Add(at), r.flows, flaky); n != 0 {
			t.Fatalf("closed a long request after one lost probe, at %v", at)
		}
	}
	// Two failures in a row are.
	r = newReapBench(t)
	_, stuck := r.open()
	r.sweep(0)
	r.add(stuck, 300, 0)
	for at := time.Second; at <= 3*time.Second; at += time.Second {
		r.sweep(at)
	}
	if n := r.sweep(4 * time.Second); n != 1 || !r.closed[stuck] || r.probes != 2 {
		t.Fatalf("closed=%d probes=%d", n, r.probes)
	}
}

func TestDeadLineConditionsAllHaveToHold(t *testing.T) {
	// Another connection on the same line is still receiving.
	r := newReapBench(t)
	_, waiting := r.open()
	_, busy := r.open()
	r.sweep(0)
	r.add(waiting, 300, 0)
	r.kill()
	for at := time.Second; at <= 10*time.Second; at += time.Second {
		r.add(busy, 0, 1000)
		if n := r.sweep(at); n != 0 {
			t.Fatalf("closed a connection on a line that still delivers, after %v", at)
		}
	}
	if r.probes != 0 {
		t.Fatalf("probes=%d", r.probes)
	}

	// The probe through the line succeeds.
	r = newReapBench(t)
	_, waiting = r.open()
	r.sweep(0)
	r.add(waiting, 300, 0)
	r.kill()
	r.alive = true
	for at := time.Second; at <= 12*time.Second; at += time.Second {
		if n := r.sweep(at); n != 0 {
			t.Fatalf("closed a connection although the probe passed, after %v", at)
		}
	}
	if r.probes < 1 || r.probes > 2 {
		t.Fatalf("probes=%d, want one every %v", r.probes, probeEvery)
	}

	// A request and its reply inside one sweep leave nothing outstanding.
	r = newReapBench(t)
	_, quick := r.open()
	r.sweep(0)
	r.add(quick, 300, 900)
	r.kill()
	for at := time.Second; at <= 10*time.Second; at += time.Second {
		if n := r.sweep(at); n != 0 {
			t.Fatalf("closed an idle connection after %v", at)
		}
	}
}

func TestSweepIsOffByDefault(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	c, err := b.dial(b.meta(client))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	n := 0
	b.reg.conns.Range(func(_, _ any) bool { n++; return true })
	if n != 0 {
		t.Fatalf("%d connections tracked with stall-after unset", n)
	}
}
