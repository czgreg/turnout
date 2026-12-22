package takeover

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

func testDNSAnswer() []byte {
	b := slices.Clone(dnsQuestion)
	b[2] = 0x81
	b[3] = 0x80
	b[7] = 1
	return append(b, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 1)
}
func TestDoHRequiresAnswerAndSwitches(t *testing.T) {
	b := testDNSAnswer()
	if !validAnswer(b) {
		t.Fatal("A answer rejected")
	}
	for i := 0; i < len(b); i++ {
		if validAnswer(b[:i]) {
			t.Fatal("accepted truncated DNS", i)
		}
	}
	for _, i := range []int{0, 3, 7, 14, len(b) - 13, len(b) - 5} {
		bad := slices.Clone(b)
		bad[i] ^= 1
		if validAnswer(bad) {
			t.Fatal("invalid DNS", i)
		}
	}
	c, e, p, _ := fixture(t)
	p.DoH = []string{"https://example.org/dns-query"}
	e.ps[mihomo.DNSSelector] = proxy{Now: "A", All: []string{"REJECT", "A", "B", "C"}}
	e.lost["A"] = true
	if err := c.checkDNS(context.Background(), p); err != nil || c.TakeoverStatus().DNSNode != "B" {
		t.Fatal(err, e.ps)
	}
	e.lost["B"] = true
	if err := c.checkDNS(context.Background(), p); err != nil || e.ps[mihomo.DNSSelector].Now != "C" {
		t.Fatal(err, e.ps)
	}
	e.lost["C"] = true
	if err := c.checkDNS(context.Background(), p); err == nil || e.writes != 2 {
		t.Fatal("selected unverified DoH path", err, e.ps)
	}
}

type liveEngine struct {
	*simulation
	test func(context.Context, int, string, string) sample
}

func (e liveEngine) live(ctx context.Context, lane int, n, target string) sample {
	return e.test(ctx, lane, n, target)
}
func TestLiveSweepParallelLanesAndPartialResults(t *testing.T) {
	c, e, p, _ := fixture(t)
	p.LiveLanes = 3
	var calls atomic.Int32
	var busy [3]atomic.Bool
	c.engine = liveEngine{e, func(ctx context.Context, lane int, n, target string) sample {
		if busy[lane].Swap(true) {
			t.Error("shared lane")
		}
		defer busy[lane].Store(false)
		calls.Add(1)
		if target == "one" {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return sample{}
			}
		}
		return sample{Failed: true}
	}}
	ctx := context.Background()
	if r := c.Check(ctx); !r.Unknown || !r.Collecting || calls.Load() != 3 {
		t.Fatal(r, calls.Load())
	}
	if r := c.Check(ctx); r.Unknown || r.OK || calls.Load() != 6 {
		t.Fatal(r, calls.Load())
	}
	p.LiveLanes = 1
	c.engine = liveEngine{e, func(ctx context.Context, lane int, n, target string) sample {
		if n == "A" {
			return sample{}
		}
		if n == "C" && target == "two" {
			return sample{Reachable: true}
		}
		return sample{Failed: true}
	}}
	if r := c.Check(ctx); !r.OK {
		t.Fatal("unknown first candidate starved live path", r)
	}
	c.engine = e
	e.down("A", "B", "C")
	c.sweep = c.newSweep(p)
	c.sweep.incomplete = true
	if r := c.Check(ctx); !r.Unknown || r.Collecting {
		t.Fatal("incomplete evidence counted", r)
	}
	c.sweep = c.newSweep(p)
	c.sweep.started = c.now().Add(-maxSweepAge - time.Second)
	if r := c.Check(ctx); !r.Unknown || r.Collecting {
		t.Fatal("stale sweep counted", r)
	}
}
func TestLargeSweepFinishesWithOneBatchPerTick(t *testing.T) {
	for _, size := range []int{18, 128, 129, 232, config.MaxTakeoverNodes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			t.Parallel()
			c, e, p, _ := fixture(t)
			p.LiveLanes = config.TakeoverLiveLanes(size)
			nodes := make([]string, size)
			for i := range nodes {
				nodes[i] = fmt.Sprintf("node-%d", i)
			}
			p.Members[""] = nodes
			c.lastLive = nodes[0]
			var done sync.Map
			var busy [config.MaxLiveLanes]atomic.Bool
			var count atomic.Int32
			c.engine = liveEngine{e, func(ctx context.Context, lane int, n, target string) sample {
				if _, seen := done.LoadOrStore(liveJob{n, target}, true); seen {
					t.Errorf("duplicated %s %s", n, target)
				}
				if lane >= p.LiveLanes || busy[lane].Swap(true) {
					t.Errorf("unexpected busy lane %d", lane)
					return sample{}
				}
				defer busy[lane].Store(false)
				count.Add(1)
				// A reduced deadline models a request leaving no time for another batch.
				select {
				case <-time.After(400 * time.Millisecond):
					return sample{Failed: true}
				case <-ctx.Done():
					return sample{}
				}
			}}
			clock := c.now()
			c.now = func() time.Time { return clock }
			ticks := 1 + (config.TakeoverTargetCount*size-1+p.LiveLanes-1)/p.LiveLanes
			if ticks > 1+config.TakeoverSweepBatches {
				t.Fatal("capacity exceeds batch budget", ticks)
			}
			for i := 1; i <= ticks; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 6450*time.Millisecond)
				r := c.Check(ctx)
				cancel()
				if r.OK || r.Collecting != (i < ticks) || r.Unknown != (i < ticks) {
					t.Fatalf("size %d tick %d: %+v", size, i, r)
				}
				clock = clock.Add(10 * time.Second)
			}
			if int(count.Load()) != config.TakeoverTargetCount*size {
				t.Fatalf("%d probes for %d nodes", count.Load(), size)
			}
		})
	}
}

func TestDecodeGraphKeepsPairPolicyButDropsRepeatedMembers(t *testing.T) {
	var graph map[string]proxy
	raw := `{"proxies":{"ta-u-x":{"now":"AB","all":["AB","CA"]},"AB":{"now":"A","all":["A","B"]}}}`
	if err := decodeGraph(strings.NewReader(raw), &graph); err != nil || graph["ta-u-x"].Now != "AB" || graph["ta-u-x"].All != nil || len(graph["AB"].All) != 2 {
		t.Fatal(err, graph)
	}
	for _, s := range []string{`null`, `{}`, raw[:len(raw)-1]} {
		var g map[string]proxy
		if decodeGraph(strings.NewReader(s), &g) == nil {
			t.Fatal("accepted incomplete graph", s)
		}
	}
}
