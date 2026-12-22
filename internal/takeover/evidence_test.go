package takeover

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

func TestControlLookupExcludedFromTransferDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "data") }))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	start := time.Now()
	got := measureTransfer(context.Background(), port, "http://example.org/fixture", 4, 250*time.Millisecond, func(httptrace.GotConnInfo) { time.Sleep(400 * time.Millisecond) })
	if !got.Valid || got.Timeout || got.Duration >= 250*time.Millisecond || time.Since(start) < 400*time.Millisecond {
		t.Fatal(got)
	}
	ctx, stop := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer stop()
	interrupted := measureTransfer(ctx, port, "http://example.org/fixture", 4, time.Second, func(httptrace.GotConnInfo) { <-ctx.Done() })
	if interrupted.Failed || interrupted.Valid || interrupted.Timeout {
		t.Fatal("controller deadline blamed on exit", interrupted)
	}
}

func TestIndependentSuccessContradictsOnlyOneMatchingSweep(t *testing.T) {
	c, e, p, _ := fixture(t)
	p.DoH = []string{"resolver"}
	e.ps[mihomo.DNSSelector] = proxy{Now: "A", All: []string{"A", "B", "C"}}
	c.engine = liveEngine{e, func(context.Context, int, string, string) sample { return sample{Failed: true} }}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := c.checkDNS(ctx, p); err != nil {
			t.Fatal(err)
		}
		if r := c.Check(ctx); !r.OK {
			t.Fatal("ignored successful transaction", r)
		}
	}
	if r := c.Check(ctx); r.OK || r.Unknown {
		t.Fatal("reused evidence", r)
	}
	c.recordProof("old")
	if r := c.Check(ctx); r.OK || r.Unknown {
		t.Fatal("credited foreign generation", r)
	}
	c.positive.Store(&proof{p.Generation, c.now().Add(-maxSweepAge - time.Second)})
	if r := c.Check(ctx); r.OK || r.Unknown {
		t.Fatal("credited expired evidence", r)
	}
	if !c.reachable(ctx, "u") || !c.Check(ctx).OK {
		t.Fatal("ignored routed probe")
	}
}
func TestLastSuccessfulTargetIsFastPath(t *testing.T) {
	c, e, p, _ := fixture(t)
	p.LiveLanes = 1
	var calls atomic.Int32
	c.engine = liveEngine{e, func(_ context.Context, _ int, node, target string) sample {
		calls.Add(1)
		if node == "C" && target == "two" {
			return sample{Reachable: true}
		}
		return sample{Failed: true}
	}}
	if !c.Check(context.Background()).OK {
		t.Fatal("no success")
	}
	calls.Store(0)
	if !c.Check(context.Background()).OK || calls.Load() != 1 {
		t.Fatal("lost node and target", calls.Load())
	}
}

type slowDNS struct {
	*simulation
	attempts []string
}

func (e *slowDNS) doh(ctx context.Context, node, endpoint string) bool {
	e.attempts = append(e.attempts, node+endpoint)
	if node == "C" && endpoint == "2" {
		return true
	}
	select {
	case <-time.After(3 * time.Second):
	case <-ctx.Done():
	}
	return false
}
func TestDNSCandidateResumesAfterDeadPrimaryAndStandby(t *testing.T) {
	t.Parallel()
	c, e, p, _ := fixture(t)
	p.DoH = []string{"1", "2"}
	e.ps[mihomo.DNSSelector] = proxy{Now: "A", All: p.Members[""]}
	slow := &slowDNS{simulation: e}
	c.engine = slow
	c.dns = dnsHealth{generation: p.Generation, standby: "B"}
	ctx := context.Background()
	_ = c.checkDNS(ctx, p)
	if c.dns.standby == "B" {
		t.Fatal("dead standby retained", slow.attempts)
	}
	if e.ps[mihomo.DNSSelector].Now != "C" {
		_ = c.checkDNS(ctx, p)
	}
	if e.ps[mihomo.DNSSelector].Now != "C" || e.writes != 1 {
		t.Fatal("healthy resolver starved", slow.attempts)
	}
}
