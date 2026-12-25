package forwarder

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outboundgroup"
	"github.com/metacubex/mihomo/common/utils"
	"github.com/metacubex/mihomo/config"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/log"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
)

// A member that lost a race is given at least this long to answer before it
// is called dead rather than slow.
const minGrace = 500 * time.Millisecond

// How long the first flight waits for any member to answer before it stops
// racing and simply waits, as the engine would.
var settleWithin = 4 * time.Second

// lineGroup is a fallback group whose client connections are opened by this
// program. Membership, health checks, selection through the management API
// and everything else stay with the engine's group.
type lineGroup struct {
	*outboundgroup.Fallback
	reg      *registry
	set      *lineconf.Settings
	st       *groupState
	testURL  string
	expected utils.IntRanges[uint16]
	hold     time.Duration
	floor    time.Duration
}

// wrap installs a lineGroup over every fallback group of a parsed
// configuration. It runs before the engine applies the configuration, so a
// group is never live without its wrapper.
func wrap(cfg *config.Config, set *lineconf.Settings, reg *registry) map[string]*lineGroup {
	groups := map[string]*lineGroup{}
	if set.Mode == lineconf.ModeOff {
		return groups
	}
	for name, p := range cfg.Proxies {
		ap, ok := p.(*adapter.Proxy)
		if !ok {
			continue
		}
		fb, ok := ap.ProxyAdapter.(*outboundgroup.Fallback)
		if !ok {
			continue
		}
		var meta struct {
			TestURL  string `json:"testUrl"`
			Expected string `json:"expectedStatus"`
		}
		if data, err := fb.MarshalJSON(); err == nil {
			_ = json.Unmarshal(data, &meta)
		}
		g := &lineGroup{Fallback: fb, reg: reg, set: set, st: reg.group(name), testURL: meta.TestURL, hold: set.Hold, floor: set.DelayMin}
		g.expected, _ = utils.NewUnsignedRanges[uint16](meta.Expected)
		if set.Sticky[name] {
			g.hold, g.floor = set.StickyHold, set.StickyDelayMin
		}
		// The rule table and the other groups hold this *adapter.Proxy, so
		// the swap has to happen inside it.
		ap.ProxyAdapter = g
		groups[name] = g
	}
	return groups
}

type role int

const (
	// roleNative connections are opened by the engine's own group code.
	roleNative role = iota
	// roleFollow connections use the member client traffic is on, with no
	// racing and no counting: health probes and the engine's own requests.
	roleFollow
	roleClient
)

func (g *lineGroup) role(md *C.Metadata) role {
	if md == nil || !md.SrcIP.IsValid() || md.SpecialProxy != "" {
		if g.set.Mode == lineconf.ModeHedge {
			return roleFollow
		}
		return roleNative
	}
	if !g.set.InScope(md.SrcIP) {
		return roleNative
	}
	return roleClient
}

// pick returns the member to prefer and the one to race against it. The
// engine's choice stands unless real traffic has put that member aside and
// another member is usable.
func (g *lineGroup) pick(md *C.Metadata, touch bool) (lead, alt C.Proxy) {
	members := g.Fallback.GetProxies(touch)
	lead = g.Fallback.Unwrap(md, touch)
	if g.set.Mode != lineconf.ModeHedge {
		return lead, nil
	}
	now := g.reg.now()
	usable := func(m C.Proxy) bool {
		return m.AliveForTestUrl(g.testURL) && !g.reg.member(m.Name()).avoided(now, g.hold)
	}
	if g.reg.member(lead.Name()).avoided(now, g.hold) {
		for _, m := range members {
			if m != lead && usable(m) {
				lead = m
				break
			}
		}
	}
	for _, m := range members {
		if m != lead && usable(m) {
			return lead, m
		}
	}
	for _, m := range members {
		if m != lead {
			return lead, m
		}
	}
	return lead, nil
}

func (g *lineGroup) Now() string {
	lead, _ := g.pick(nil, false)
	return lead.Name()
}

func (g *lineGroup) Unwrap(md *C.Metadata, touch bool) C.Proxy {
	lead, _ := g.pick(md, touch)
	return lead
}

func (g *lineGroup) MarshalJSON() ([]byte, error) {
	inner, err := g.Fallback.MarshalJSON()
	if err != nil || g.set.Mode != lineconf.ModeHedge {
		return inner, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(inner, &m); err != nil {
		return inner, nil
	}
	m["now"] = g.Now()
	return json.Marshal(m)
}

func (g *lineGroup) ListenPacketContext(ctx context.Context, md *C.Metadata) (C.PacketConn, error) {
	// Datagrams are never raced. They only follow the member client traffic
	// is on when that is not the engine's own choice.
	if g.set.Mode == lineconf.ModeHedge && g.role(md) != roleNative {
		if lead, _ := g.pick(md, true); lead != g.Fallback.Unwrap(md, false) {
			pc, err := lead.ListenPacketContext(ctx, md)
			if err == nil {
				pc.AppendToChains(g)
			}
			return pc, err
		}
	}
	return g.Fallback.ListenPacketContext(ctx, md)
}

func (g *lineGroup) DialContext(ctx context.Context, md *C.Metadata) (C.Conn, error) {
	switch g.role(md) {
	case roleClient:
		if g.set.Mode == lineconf.ModeHedge {
			return g.hedgeDial(ctx, md)
		}
		return g.observeDial(ctx, md)
	case roleFollow:
		lead, _ := g.pick(md, true)
		if lead == g.Fallback.Unwrap(md, false) {
			return g.Fallback.DialContext(ctx, md)
		}
		c, err := lead.DialContext(ctx, md)
		if err == nil {
			c.AppendToChains(g)
		}
		return c, err
	}
	return g.Fallback.DialContext(ctx, md)
}

// observeDial lets the engine open the connection and only measures it.
func (g *lineGroup) observeDial(ctx context.Context, md *C.Metadata) (C.Conn, error) {
	m := g.reg.member(g.Fallback.Unwrap(md, false).Name())
	delay := m.delay(phaseDial, g.floor, g.set.DelayMax)
	start := time.Now()
	c, err := g.Fallback.DialContext(ctx, md)
	took := time.Since(start)
	if err == nil {
		// The engine may have chosen another member in the meantime; the
		// connection's own chain says which one carries it.
		if ch := c.Chains(); len(ch) >= 2 {
			m = g.reg.member(ch[len(ch)-2])
		}
	}
	g.st.conns.Add(1)
	m.lead.Add(1)
	m.dials.Add(1)
	if err != nil {
		m.dialFails.Add(1)
		return c, err
	}
	m.sample(phaseDial, took)
	if took > delay {
		m.wouldHedge.Add(1)
	}
	lc := &lineConn{g: g, md: md, cur: c, curM: m}
	lc.settled.Store(true)
	return lc, nil
}

type dialResult struct {
	c   C.Conn
	err error
	leg int
}

// hedgeDial opens the connection on the preferred member and brings in the
// other one when the first fails or takes longer than it normally does.
func (g *lineGroup) hedgeDial(ctx context.Context, md *C.Metadata) (C.Conn, error) {
	lead, alt := g.pick(md, true)
	lm := g.reg.member(lead.Name())
	g.st.conns.Add(1)
	lm.lead.Add(1)
	delay := lm.delay(phaseDial, g.floor, g.set.DelayMax)

	// Each attempt runs on its own context: the engine cancels ctx as soon
	// as this call returns, and a member that lost the race must still get
	// its grace period before it is judged.
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(C.DefaultTCPTimeout)
	}
	base := context.WithoutCancel(ctx)
	ch := make(chan dialResult, 2)
	var cancels [2]context.CancelFunc
	dial := func(leg int, p C.Proxy, md *C.Metadata) {
		dctx, cancel := context.WithDeadline(base, deadline)
		cancels[leg] = cancel
		m := g.reg.member(p.Name())
		go func() {
			start := time.Now()
			c, err := p.DialContext(dctx, md)
			m.dials.Add(1)
			if err != nil {
				// An attempt that was called off because the other member
				// won says nothing about this one.
				if dctx.Err() != context.Canceled {
					m.dialFails.Add(1)
				}
			} else {
				m.sample(phaseDial, time.Since(start))
			}
			ch <- dialResult{c, err, leg}
		}()
	}
	// drain closes whatever the n attempts still running deliver. They are
	// left to finish rather than called off: being interrupted in the middle
	// of a handshake is a path the protocol libraries rarely see, and letting
	// the attempt finish costs one handshake on a line that would otherwise
	// have carried the connection. Every attempt ends at the deadline. The
	// attempt that carries the connection is never cancelled.
	drain := func(n int) {
		go func() {
			for ; n > 0; n-- {
				r := <-ch
				if r.err == nil {
					_ = r.c.Close()
				}
				cancels[r.leg]()
			}
		}()
	}
	cancelAll := func() {
		for _, cancel := range cancels {
			if cancel != nil {
				cancel()
			}
		}
	}

	dial(0, lead, md)
	pending, launched := 1, false
	var failed [2]bool
	launch := func() {
		if launched || alt == nil {
			return
		}
		launched = true
		pending++
		g.st.hedgedDials.Add(1)
		lm.hedges.Add(1)
		// The second attempt gets its own copy: two adapters must not share
		// one metadata value while both are dialing.
		cp := *md
		dial(1, alt, &cp)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var firstErr error
	for {
		select {
		case r := <-ch:
			pending--
			if r.err != nil {
				failed[r.leg] = true
				if firstErr == nil {
					firstErr = r.err
				}
				if r.leg == 0 {
					launch()
				}
				if pending == 0 {
					cancelAll()
					if launched {
						g.bothFailed(md)
					}
					return nil, firstErr
				}
				continue
			}
			lc := &lineConn{g: g, md: md, cur: r.c, hedge: true, key: md.SourceAddress()}
			if r.leg == 0 {
				lc.curM, lc.curP = lm, lead
				lc.other = alt
				drain(pending)
			} else {
				lc.curM, lc.curP = g.reg.member(alt.Name()), alt
				g.st.altWon.Add(1)
				if failed[0] {
					g.judge(lm, verdictDead)
				} else {
					lc.other = lead
					go g.graceDial(lm, ch, cancels[0], max(delay, minGrace))
				}
			}
			lc.AppendToChains(g)
			if g.set.StallAfter > 0 {
				g.reg.conns.Store(lc, struct{}{})
			}
			return lc, nil
		case <-timer.C:
			launch()
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// Time ran out with no member connected. The attempts share
				// this deadline and end by themselves; calling them off here
				// would hide their failures from the members' counts.
				if launched {
					g.bothFailed(md)
				}
			} else {
				// The caller no longer wants the connection, which says
				// nothing about the lines.
				cancelAll()
			}
			drain(pending)
			return nil, ctx.Err()
		}
	}
}

// graceDial decides what a member that lost the dial race was: slow if it
// connects within the grace period, dead if it does not.
func (g *lineGroup) graceDial(m *member, ch <-chan dialResult, cancel context.CancelFunc, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case r := <-ch:
		cancel()
		if r.err == nil {
			_ = r.c.Close()
			g.judge(m, verdictSlow)
			return
		}
		g.judge(m, verdictDead)
	case <-timer.C:
		g.judge(m, verdictDead)
		r := <-ch
		cancel()
		if r.err == nil {
			_ = r.c.Close()
		}
	}
}

// bothFailed records a client connection that neither member could carry.
func (g *lineGroup) bothFailed(md *C.Metadata) {
	g.st.failed(md.RemoteAddress(), md.SourceAddress(), g.reg.now())
}

func (g *lineGroup) judge(m *member, v verdict) {
	if m.judge(v, g.reg.now()) {
		log.Warnln("[Turnout] %s failed real traffic twice in a row while another line answered; passing it over", m.name)
	}
}
