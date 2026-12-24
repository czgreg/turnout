package forwarder

import (
	"hash/maphash"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
)

const (
	ringSize = 256
	// A member's own latency is trusted only once it has this many samples.
	minSamples = 20
	// The delay used before a member has enough samples of its own.
	coldDelay = 400 * time.Millisecond
	// Two failures in a row, with the other member answering both times,
	// put a member aside.
	avoidAfter = 2
)

// ring keeps the most recent durations in microseconds.
type ring struct {
	v    [ringSize]uint32
	n, i int
}

func (r *ring) add(d time.Duration) {
	us := d.Microseconds()
	if us < 0 {
		us = 0
	}
	if us > 1<<31 {
		us = 1 << 31
	}
	r.v[r.i] = uint32(us)
	r.i = (r.i + 1) % ringSize
	if r.n < ringSize {
		r.n++
	}
}

func (r *ring) quantiles(qs ...float64) []time.Duration {
	out := make([]time.Duration, len(qs))
	if r.n == 0 {
		return out
	}
	s := slices.Clone(r.v[:r.n])
	slices.Sort(s)
	for k, q := range qs {
		out[k] = time.Duration(s[min(r.n-1, int(q*float64(r.n)))]) * time.Microsecond
	}
	return out
}

type verdict int

const (
	verdictOK verdict = iota
	verdictSlow
	verdictDead
)

type phase int

const (
	phaseDial phase = iota
	phaseFirst
)

// member is one line. A node appears in several groups; what real traffic
// learns about it in one group applies to all of them.
type member struct {
	name string

	dials, dialFails, lead             atomic.Int64
	ok, slow, dead, noResponse         atomic.Int64
	hedges, wouldHedge, reaped         atomic.Int64
	mu                                 sync.Mutex
	rings                              [2]ring
	p99                                [2]time.Duration
	fresh                              [2]int
	streak                             int
	avoidAt, lastOK, lastDead, probeAt time.Time
}

func newMember(name string) *member { return &member{name: name} }

func (m *member) sample(p phase, d time.Duration) {
	m.mu.Lock()
	m.rings[p].add(d)
	if m.fresh[p]++; m.fresh[p] >= 16 || m.rings[p].n == minSamples {
		m.fresh[p] = 0
		m.p99[p] = m.rings[p].quantiles(0.99)[0]
	}
	m.mu.Unlock()
}

// delay is how long to wait for this member before trying another one.
func (m *member) delay(p phase, floor, ceil time.Duration) time.Duration {
	m.mu.Lock()
	d := coldDelay
	if m.rings[p].n >= minSamples {
		d = m.p99[p]
	}
	m.mu.Unlock()
	return min(max(d, floor), ceil)
}

// judge records a verdict and reports whether it put the member aside.
func (m *member) judge(v verdict, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch v {
	case verdictOK:
		m.ok.Add(1)
		m.streak, m.lastOK = 0, now
	case verdictSlow:
		m.slow.Add(1)
		m.streak = 0
	case verdictDead:
		m.dead.Add(1)
		m.lastDead = now
		if m.streak++; m.streak >= avoidAfter {
			m.streak, m.avoidAt = 0, now
			return true
		}
	}
	return false
}

// probeDue limits how often a member is probed on behalf of connections that
// are stuck on it.
func (m *member) probeDue(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now.Sub(m.probeAt) < probeEvery {
		return false
	}
	m.probeAt = now
	return true
}

// answered notes that the member carried a connection as the second choice.
func (m *member) answered(now time.Time) {
	m.mu.Lock()
	m.streak, m.lastOK = 0, now
	m.mu.Unlock()
}

func (m *member) avoided(now time.Time, hold time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.avoidAt.IsZero() && now.Sub(m.avoidAt) < hold
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func stamp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (m *member) report() linestat.Member {
	m.mu.Lock()
	defer m.mu.Unlock()
	dq := m.rings[phaseDial].quantiles(0.5, 0.99)
	fq := m.rings[phaseFirst].quantiles(0.5, 0.99)
	return linestat.Member{
		Dials: m.dials.Load(), DialFails: m.dialFails.Load(), Lead: m.lead.Load(),
		OK: m.ok.Load(), Slow: m.slow.Load(), Dead: m.dead.Load(), NoResponse: m.noResponse.Load(),
		Hedges: m.hedges.Load(), WouldHedge: m.wouldHedge.Load(), Reaped: m.reaped.Load(),
		DialP50: ms(dq[0]), DialP99: ms(dq[1]), FirstP50: ms(fq[0]), FirstP99: ms(fq[1]),
		Samples:   m.rings[phaseFirst].n,
		AvoidedAt: stamp(m.avoidAt), LastOK: stamp(m.lastOK), LastDead: stamp(m.lastDead),
	}
}

// groupState outlives a reload: the engine rebuilds every group object, and
// what was learned from real connections must not be forgotten with it.
type groupState struct {
	conns, hedgedDials, hedgedFirst atomic.Int64
	altWon, bothDead, unhedged      atomic.Int64

	troubled    atomic.Bool
	mu          sync.Mutex
	since, last time.Time
	count       int
	dests       []uint64
	lastConn    uint64
}

var destSeed = maphash.MakeSeed()

// failed records a client connection that got no result from either member.
// The engine retries a failed dial several times for the same client
// connection; those count once. Destinations are kept only as hashes: the
// report says how many distinct ones failed, never which.
func (s *groupState) failed(dest, conn string, now time.Time) {
	s.bothDead.Add(1)
	h, c := maphash.String(destSeed, dest), maphash.String(destSeed, conn+">"+dest)
	s.mu.Lock()
	if s.count == 0 {
		s.since = now
	}
	if s.count == 0 || c != s.lastConn {
		s.count++
	}
	s.lastConn, s.last = c, now
	if len(s.dests) < 8 && !slices.Contains(s.dests, h) {
		s.dests = append(s.dests, h)
	}
	s.mu.Unlock()
	s.troubled.Store(true)
}

func (s *groupState) succeeded() {
	if !s.troubled.Load() {
		return
	}
	s.mu.Lock()
	s.count, s.dests = 0, s.dests[:0]
	s.since, s.last = time.Time{}, time.Time{}
	s.mu.Unlock()
	s.troubled.Store(false)
}

func (s *groupState) report(now string) linestat.Group {
	g := linestat.Group{Now: now, Conns: s.conns.Load(), HedgedDials: s.hedgedDials.Load(), HedgedFirst: s.hedgedFirst.Load(),
		AltWon: s.altWon.Load(), BothDead: s.bothDead.Load(), Unhedged: s.unhedged.Load()}
	s.mu.Lock()
	if s.count > 0 {
		g.Distress = &linestat.Distress{Since: s.since, Last: s.last, Count: s.count, Destinations: len(s.dests)}
	}
	s.mu.Unlock()
	return g
}

// registry holds everything that survives a configuration reload.
type registry struct {
	members sync.Map // name -> *member
	groups  sync.Map // name -> *groupState
	// conns holds the open client connections the sweeper watches.
	conns   sync.Map // *lineConn -> struct{}
	live    atomic.Pointer[liveSet]
	reloads atomic.Int64
	now     func() time.Time
}

// liveSet is what the engine is serving right now.
type liveSet struct {
	settings *lineconf.Settings
	groups   map[string]*lineGroup
}

func newRegistry() *registry {
	r := &registry{now: time.Now}
	r.live.Store(&liveSet{settings: lineconf.Default(), groups: map[string]*lineGroup{}})
	return r
}

func (r *registry) member(name string) *member {
	if m, ok := r.members.Load(name); ok {
		return m.(*member)
	}
	m, _ := r.members.LoadOrStore(name, newMember(name))
	return m.(*member)
}

func (r *registry) group(name string) *groupState {
	if g, ok := r.groups.Load(name); ok {
		return g.(*groupState)
	}
	g, _ := r.groups.LoadOrStore(name, &groupState{})
	return g.(*groupState)
}

// adopt switches the report to a configuration the engine has just applied
// and forgets lines that are no longer part of it.
func (r *registry) adopt(next *liveSet) {
	r.live.Store(next)
	r.reloads.Add(1)
	if next.settings.Mode == lineconf.ModeOff {
		// Nothing is being learned; keep what is known for the next time
		// the mode is switched on.
		return
	}
	keep := map[string]bool{}
	for _, g := range next.groups {
		for _, p := range g.Fallback.GetProxies(false) {
			keep[p.Name()] = true
		}
	}
	r.groups.Range(func(k, _ any) bool {
		if _, ok := next.groups[k.(string)]; !ok {
			r.groups.Delete(k)
		}
		return true
	})
	r.members.Range(func(k, _ any) bool {
		if !keep[k.(string)] {
			r.members.Delete(k)
		}
		return true
	})
}
