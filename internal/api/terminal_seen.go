package api

import (
	"context"
	"sync"
	"time"
)

// terminalSeen remembers which terminals the gateway has proxied recently, so
// the console's terminal list does not collapse to "whoever has a flow open
// this second".
//
// The live source (/connections) is a point-in-time snapshot: a laptop that
// closed its last tab 10 seconds before the page loaded is invisible, even
// though it is plainly a terminal on this segment. ARP cannot help either —
// when the clients sit behind the office firewall, this node's neighbour table
// holds the router, not the laptops (verified on the prod node: neighbour_read
// true, zero client entries).
//
// So the control plane samples /connections on a short interval and keeps each
// source address for a window. Sampling is cheap (loopback, one JSON document)
// and the window is what makes the list useful: "seen in the last 30 minutes"
// covers a terminal that is idle right now but was working a minute ago.
//
// This is memory only, and deliberately so: a restart forgets the window and
// the list rebuilds as traffic is observed. Persisting it would create a
// second inventory that disagrees with the first (DHCP, subscriptions) and
// would have to be pruned forever.
const (
	// terminalSeenWindow is how long a terminal stays in the list after its
	// last observed traffic. 30 minutes covers a lunch break or a meeting;
	// longer would keep machines that left hours ago looking current.
	terminalSeenWindow = 30 * time.Minute
	// terminalSampleInterval is the /connections poll cadence. Short-lived
	// flows between two samples are missed, but a terminal that is being used
	// opens flows continuously, and a missed sample only delays first
	// appearance by one interval.
	terminalSampleInterval = 20 * time.Second
)

type terminalSeen struct {
	window time.Duration
	now    func() time.Time

	mu   sync.Mutex
	last map[string]time.Time
}

func newTerminalSeen(window time.Duration) *terminalSeen {
	return &terminalSeen{window: window, now: time.Now, last: make(map[string]time.Time)}
}

// record marks ips as seen at t (zero t = now). Expired entries are dropped on
// the way so the map cannot grow without bound.
func (s *terminalSeen) record(ips []string, t time.Time) {
	if s == nil || len(ips) == 0 {
		return
	}
	if t.IsZero() {
		t = s.now()
	}
	cutoff := t.Add(-s.window)

	s.mu.Lock()
	defer s.mu.Unlock()
	for ip, at := range s.last {
		if at.Before(cutoff) {
			delete(s.last, ip)
		}
	}
	for _, ip := range ips {
		if prev, ok := s.last[ip]; !ok || t.After(prev) {
			s.last[ip] = t
		}
	}
}

// snapshot returns a copy of the unexpired entries.
func (s *terminalSeen) snapshot() map[string]time.Time {
	if s == nil {
		return nil
	}
	now := s.now()
	cutoff := now.Add(-s.window)
	out := make(map[string]time.Time, len(s.last))

	s.mu.Lock()
	defer s.mu.Unlock()
	for ip, at := range s.last {
		if at.Before(cutoff) {
			delete(s.last, ip)
			continue
		}
		out[ip] = at
	}
	return out
}

// sampleTerminals polls mihomo's live connections until ctx ends and records
// their source addresses. The first round runs immediately; a failing round is
// ignored — the endpoint already reports live_read=false with a reason, and a
// stale-but-useful window is better than clearing it on one blip.
func (s *Server) sampleTerminals(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 20 * time.Second
	}
	sample := func() {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		ips, err := s.activeSourceIPs(sctx)
		if err != nil || len(ips) == 0 {
			return
		}
		subnet := s.deps.Cfg.Node.ClientSubnet
		kept := ips[:0]
		for _, ip := range ips {
			if inSubnet(ip, subnet) {
				kept = append(kept, ip)
			}
		}
		s.seenTerminals.record(kept, time.Time{})
	}
	sample()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sample()
		}
	}
}
