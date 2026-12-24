package forwarder

import (
	"testing"
	"time"
)

func TestRing(t *testing.T) {
	var r ring
	if q := r.quantiles(0.5, 0.99); q[0] != 0 || q[1] != 0 {
		t.Fatalf("empty ring: %v", q)
	}
	for i := 1; i <= 100; i++ {
		r.add(time.Duration(i) * time.Millisecond)
	}
	if q := r.quantiles(0.5, 0.99); q[0] != 51*time.Millisecond || q[1] != 100*time.Millisecond {
		t.Fatalf("%v", q)
	}
	// Old samples fall out once the ring is full.
	for i := 0; i < ringSize; i++ {
		r.add(7 * time.Millisecond)
	}
	if q := r.quantiles(0.99); q[0] != 7*time.Millisecond || r.n != ringSize {
		t.Fatalf("%v n=%d", q, r.n)
	}
}

func TestDistressCountsConnectionsNotRetries(t *testing.T) {
	var s groupState
	now := time.Now()
	for i := 0; i < 4; i++ {
		s.failed("203.0.113.1:443", "10.0.0.5:5000", now)
	}
	s.failed("203.0.113.2:443", "10.0.0.5:5001", now.Add(time.Second))
	g := s.report("A")
	if g.Distress == nil || g.Distress.Count != 2 || g.Distress.Destinations != 2 || g.BothDead != 5 || !g.Distress.Since.Equal(now) {
		t.Fatalf("%+v %+v", g, g.Distress)
	}
	s.succeeded()
	if g = s.report("A"); g.Distress != nil || g.BothDead != 5 {
		t.Fatalf("%+v", g)
	}
}
