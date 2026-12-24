package forwarder

import (
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
)

// A client that keeps opening connections to a destination nobody can reach
// must not take rescue away from everybody else on the same line.
func TestDeadDestinationChatterDoesNotDisableRescue(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	dead := ln.Addr().(*net.TCPAddr).AddrPort()
	var wg sync.WaitGroup
	chatter := func(n int) {
		for i := 0; i < n; i++ {
			md := b.meta(client)
			md.DstIP, md.DstPort = netip.Addr(dead.Addr()), dead.Port()
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c, err := b.dial(md); err == nil {
					_, _ = c.Write(hello(300))
					c.Close()
				}
			}()
			time.Sleep(20 * time.Millisecond)
		}
	}
	chatter(40)
	b.a.mode.Store(lineStallData)
	failed := 0
	for i := 0; i < 6; i++ {
		chatter(5)
		start := time.Now()
		if reply, _, err := b.exchange(b.meta(client), hello(300)); err != nil || reply == "" || time.Since(start) > time.Second {
			failed++
		}
	}
	wg.Wait()
	a := b.stat("A")
	t.Logf("after the line stalled: %d of 6 real connections failed or took over 1s; A led %d connections and was hedged on %d", failed, a.lead, a.hedges)
	if failed != 0 {
		t.Fatalf("%d of 6 connections were not rescued", failed)
	}
	// One extra attempt per connection and phase is the most hedging adds.
	if g := b.reg.snapshot().Groups["pair"]; g.HedgedDials+g.HedgedFirst > g.Conns {
		t.Fatalf("more hedges than connections: %+v", g)
	}
}
