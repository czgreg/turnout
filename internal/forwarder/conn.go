package forwarder

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	N "github.com/metacubex/mihomo/common/net"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/sing/common/buf"
)

type firstRead struct {
	data []byte
	err  error
	took time.Duration
}

// lineConn is a client connection through a lineGroup. It watches the first
// exchange: the client's first flight and the first bytes that come back. In
// hedge mode it can repeat a TLS ClientHello on the group's other member and
// carry on with whichever answers. After the first exchange it takes itself
// out of the engine's copy loop.
type lineConn struct {
	g     *lineGroup
	md    *C.Metadata
	hedge bool
	// other is the member the first flight may be repeated on. Nil when
	// there is none.
	other C.Proxy

	mu sync.Mutex
	// settled: cur is final. wrote: the first flight has been sent and t0 is
	// valid. seen: the first reply has been accounted for.
	settled, wrote, seen, closed atomic.Bool
	cur                          C.Conn
	curM                         *member
	curP                         C.Proxy
	appended                     []C.ProxyAdapter
	t0                           time.Time
	delay                        time.Duration

	// key identifies the client connection in the engine's connection
	// table; stall belongs to the sweeper.
	key   string
	stall stall

	// Reader side only, valid once settled.
	wait    chan firstRead
	pending []byte
	pendErr error
}

func (c *lineConn) conn() C.Conn {
	if c.settled.Load() {
		return c.cur
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

// A complete TLS ClientHello is the one first flight that is safe to send
// again on a second connection: the server has done nothing yet.
func clientHello(p []byte) bool {
	if len(p) < 9 || p[0] != 0x16 || p[1] != 0x03 || p[5] != 0x01 {
		return false
	}
	record := int(p[3])<<8 | int(p[4])
	return len(p) == 5+record && int(p[6])<<16|int(p[7])<<8|int(p[8])+4 <= record
}

func (c *lineConn) Write(p []byte) (int, error) {
	if c.wrote.Load() {
		return c.cur.Write(p)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wrote.Load() {
		return c.cur.Write(p)
	}
	if len(p) == 0 {
		// The engine hands over whatever the client has sent so far, and
		// that can be nothing. The first flight is still to come.
		if N.NeedHandshake(c.cur) {
			return c.cur.Write(p)
		}
		return 0, nil
	}
	open := c.hedge && !c.settled.Load()
	if open && c.other != nil && clientHello(p) {
		// The losing member may still be sending after this call returns,
		// and p belongs to the caller.
		return c.race(append([]byte(nil), p...))
	}
	c.t0, c.delay = time.Now(), c.curM.delay(phaseFirst, c.g.floor, c.g.set.DelayMax)
	n, err := c.cur.Write(p)
	if err != nil && open && c.other != nil {
		// The same recovery the engine performs itself when the first write
		// fails: open another connection and send again.
		n, err = c.resend(p, n, err)
	}
	if open {
		c.g.st.unhedged.Add(1)
	}
	c.wrote.Store(true)
	c.settled.Store(true)
	return n, err
}

func (c *lineConn) resend(p []byte, n int, err error) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)
	defer cancel()
	m := c.g.reg.member(c.other.Name())
	alt, derr := c.other.DialContext(ctx, c.md)
	m.dials.Add(1)
	if derr != nil {
		m.dialFails.Add(1)
		return n, err
	}
	for _, a := range c.appended {
		alt.AppendToChains(a)
	}
	n2, werr := alt.Write(p)
	if werr != nil {
		_ = alt.Close()
		return n, err
	}
	_ = c.cur.Close()
	c.cur, c.curM, c.curP = alt, m, c.other
	return n2, nil
}

// race sends the ClientHello on the current member and, if that fails or
// stays silent longer than the member normally takes, on the other one too.
// The connection continues on whichever answers first.
func (c *lineConn) race(hello []byte) (int, error) {
	g := c.g
	m0, m1 := c.curM, g.reg.member(c.other.Name())
	delay := m0.delay(phaseFirst, g.floor, g.set.DelayMax)
	start := time.Now()
	c.t0, c.delay = start, delay

	type got struct {
		leg int
		firstRead
	}
	res := [2]chan firstRead{make(chan firstRead, 1), make(chan firstRead, 1)}
	ch := make(chan got, 2)
	run := func(leg int, conn C.Conn, from time.Time) {
		var r firstRead
		if _, r.err = conn.Write(hello); r.err == nil {
			b := make([]byte, 16<<10)
			n := 0
			for n == 0 && r.err == nil {
				n, r.err = conn.Read(b)
			}
			r.data = b[:n]
		}
		r.took = time.Since(from)
		res[leg] <- r
		ch <- got{leg, r}
	}
	var lm sync.Mutex
	var spare C.Conn
	over := false
	appended := append([]C.ProxyAdapter(nil), c.appended...)
	md := *c.md
	launch := func() {
		ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)
		defer cancel()
		conn, err := c.other.DialContext(ctx, &md)
		m1.dials.Add(1)
		if err != nil {
			m1.dialFails.Add(1)
			ch <- got{1, firstRead{err: err}}
			return
		}
		for _, a := range appended {
			conn.AppendToChains(a)
		}
		lm.Lock()
		if over {
			lm.Unlock()
			_ = conn.Close()
			return
		}
		spare = conn
		lm.Unlock()
		run(1, conn, time.Now())
	}

	go run(0, c.cur, start)
	timer, limit := time.NewTimer(delay), time.NewTimer(settleWithin)
	defer timer.Stop()
	defer limit.Stop()
	pending, launched := 1, false
	var failed [2]bool
	hedge := func() {
		if launched {
			return
		}
		launched = true
		pending++
		g.st.hedgedFirst.Add(1)
		m0.hedges.Add(1)
		go launch()
	}
	winner, answered := -1, false
	var first firstRead
	for winner < 0 {
		select {
		case r := <-ch:
			pending--
			if len(r.data) > 0 {
				winner, answered, first = r.leg, true, r.firstRead
				break
			}
			failed[r.leg] = true
			if first.err == nil {
				first.err = r.err
			}
			if r.leg == 0 {
				hedge()
			}
			if pending == 0 {
				winner = 0
			}
		case <-timer.C:
			hedge()
		case <-limit.C:
			// Nobody has answered. Stop racing and wait on a member that is
			// still open, which is what the engine does on its own.
			if winner = 0; failed[0] && launched && !failed[1] {
				winner = 1
			}
		}
	}
	lm.Lock()
	over = true
	alt := spare
	lm.Unlock()
	if winner == 1 && alt == nil {
		winner = 0
	}
	now := g.reg.now()
	lead := c.cur
	if winner == 1 {
		c.cur, c.curM, c.curP = alt, m1, c.other
	} else if alt != nil {
		_ = alt.Close()
	}

	switch {
	case answered && winner == 0:
		m0.sample(phaseFirst, first.took)
		if launched {
			g.judge(m0, verdictOK)
		} else {
			m0.answered(now)
		}
	case answered:
		g.st.altWon.Add(1)
		m1.sample(phaseFirst, first.took)
		m1.answered(now)
		if failed[0] {
			_ = lead.Close()
			g.judge(m0, verdictDead)
		} else {
			go g.graceFirst(m0, lead, res[0], max(delay, minGrace))
		}
	default:
		if winner == 1 {
			_ = lead.Close()
		}
		if launched {
			g.bothFailed(c.md)
		}
	}

	c.wrote.Store(true)
	if answered {
		g.st.succeeded()
		c.pending, c.pendErr = first.data, first.err
		c.seen.Store(true)
		c.settled.Store(true)
		return len(hello), nil
	}
	if failed[winner] {
		// Everything that was tried failed outright.
		c.seen.Store(true)
		c.settled.Store(true)
		if first.err == nil {
			first.err = net.ErrClosed
		}
		return 0, first.err
	}
	c.wait = res[winner]
	c.settled.Store(true)
	return len(hello), nil
}

// graceFirst decides what a member that lost the first-flight race was: slow
// if its reply arrives within the grace period, dead if it does not.
func (g *lineGroup) graceFirst(m *member, conn C.Conn, res <-chan firstRead, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	v := verdictDead
	select {
	case r := <-res:
		if len(r.data) > 0 {
			m.sample(phaseFirst, r.took)
			v = verdictSlow
		}
	case <-timer.C:
	}
	_ = conn.Close()
	g.judge(m, v)
}

func (c *lineConn) Read(p []byte) (int, error) {
	if !c.settled.Load() {
		c.mu.Lock()
		if !c.settled.Load() {
			// The server is being read before the client has sent anything.
			// From here on nothing can safely be repeated on another line.
			c.g.st.unhedged.Add(1)
			c.settled.Store(true)
		}
		c.mu.Unlock()
	}
	n, err := c.read(p)
	if n > 0 && !c.seen.Load() {
		c.first()
	}
	return n, err
}

func (c *lineConn) read(p []byte) (int, error) {
	if c.wait != nil {
		r := <-c.wait
		c.wait, c.pending, c.pendErr = nil, r.data, r.err
	}
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	if c.pendErr != nil {
		err := c.pendErr
		c.pendErr = nil
		return 0, err
	}
	return c.cur.Read(p)
}

// first accounts for the first reply on a connection that was not raced.
func (c *lineConn) first() {
	if c.seen.Swap(true) || !c.wrote.Load() {
		return
	}
	took := time.Since(c.t0)
	c.curM.sample(phaseFirst, took)
	c.curM.answered(c.g.reg.now())
	c.g.st.succeeded()
	if !c.hedge && took > c.delay {
		c.curM.wouldHedge.Add(1)
	}
}

func (c *lineConn) drained() bool {
	return c.wait == nil && len(c.pending) == 0 && c.pendErr == nil
}

func (c *lineConn) ReadBuffer(b *buf.Buffer) error {
	if c.ReaderReplaceable() {
		return c.cur.ReadBuffer(b)
	}
	n, err := c.Read(b.FreeBytes())
	b.Truncate(n)
	return err
}

func (c *lineConn) WriteBuffer(b *buf.Buffer) error {
	if c.wrote.Load() {
		return c.cur.WriteBuffer(b)
	}
	defer b.Release()
	_, err := c.Write(b.Bytes())
	return err
}

// NeedHandshake asks the engine for the client's first flight before it
// registers the connection, so the member the engine records is the one that
// actually carries it. Outside hedge mode the engine's behavior is unchanged.
func (c *lineConn) NeedHandshake() bool {
	if c.hedge && c.other != nil && !c.settled.Load() {
		return true
	}
	return N.NeedHandshake(c.conn())
}

func (c *lineConn) Upstream() any { return c.conn() }

// The engine's copy loop reads and writes the underlying connection directly
// once these report true.
func (c *lineConn) ReaderReplaceable() bool {
	return c.settled.Load() && c.seen.Load() && c.drained()
}
func (c *lineConn) ReaderPossiblyReplaceable() bool { return !c.ReaderReplaceable() }
func (c *lineConn) WriterReplaceable() bool         { return c.wrote.Load() }
func (c *lineConn) WriterPossiblyReplaceable() bool { return !c.wrote.Load() }

// ReadCached hands the bytes that decided the race to the copy loop.
func (c *lineConn) ReadCached() *buf.Buffer {
	if !c.settled.Load() || c.wait != nil || len(c.pending) == 0 {
		return nil
	}
	b := buf.As(c.pending)
	c.pending = nil
	return b
}

func (c *lineConn) Close() error {
	c.mu.Lock()
	cur, m := c.cur, c.curM
	c.mu.Unlock()
	if !c.closed.Swap(true) {
		c.g.reg.conns.Delete(c)
		if c.wrote.Load() && !c.seen.Load() {
			m.noResponse.Add(1)
		}
	}
	return cur.Close()
}

func (c *lineConn) LocalAddr() net.Addr       { return c.conn().LocalAddr() }
func (c *lineConn) RemoteAddr() net.Addr      { return c.conn().RemoteAddr() }
func (c *lineConn) Chains() C.Chain           { return c.conn().Chains() }
func (c *lineConn) ProviderChains() C.Chain   { return c.conn().ProviderChains() }
func (c *lineConn) RemoteDestination() string { return c.conn().RemoteDestination() }

func (c *lineConn) SetDeadline(t time.Time) error      { return c.conn().SetDeadline(t) }
func (c *lineConn) SetReadDeadline(t time.Time) error  { return c.conn().SetReadDeadline(t) }
func (c *lineConn) SetWriteDeadline(t time.Time) error { return c.conn().SetWriteDeadline(t) }

func (c *lineConn) AppendToChains(a C.ProxyAdapter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.appended = append(c.appended, a)
	c.cur.AppendToChains(a)
}

var _ C.Conn = (*lineConn)(nil)
