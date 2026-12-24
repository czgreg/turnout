package forwarder

import (
	"context"
	"time"

	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/log"
	"github.com/metacubex/mihomo/tunnel/statistic"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
)

// A connection that is already open cannot be hedged. When its line dies
// while a request is outstanding, the client waits until its own timeout,
// and a client that keeps one long connection per site (HTTP/2) keeps
// sending new requests into it. Closing that connection makes the client
// reconnect, and the new connection goes to a line that works.
//
// A connection is closed only when all of this holds:
//   - it sent something after the last bytes it received, and has received
//     nothing for StallAfter;
//   - no client connection on the same member received anything in that time;
//   - a probe through the member, made now, fails. If nothing else says the
//     member is dead (it is not passed over and the engine's health check
//     still passes), a second probe has to fail as well: a request that
//     simply takes long on a quiet line must not be cut by one lost probe.
//
// Idle connections are never touched: nothing is waiting on them.

const (
	sweepEvery = time.Second
	probeEvery = 5 * time.Second
	probeLimit = 2 * time.Second
)

// flow is the engine's byte count for one client connection.
type flow struct {
	up, down int64
	start    time.Time
	close    func() error
}

// stall is the sweeper's view of one connection.
type stall struct {
	seen     bool
	up, down int64
	// pending is when the connection first sent something that has not been
	// answered; zero when nothing is outstanding.
	pending, downAt time.Time
}

func engineFlows() map[string]flow {
	flows := map[string]flow{}
	statistic.DefaultManager.Range(func(t statistic.Tracker) bool {
		info := t.Info()
		if info.Metadata != nil && info.Metadata.NetWork == C.TCP {
			flows[info.Metadata.SourceAddress()] = flow{info.UploadTotal.Load(), info.DownloadTotal.Load(), info.Start, t.Close}
		}
		return true
	})
	return flows
}

func engineProbe(c *lineConn) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeLimit)
	defer cancel()
	_, err := c.curP.URLTest(ctx, c.g.testURL, c.g.expected)
	return err == nil
}

// reap runs the sweeper until ctx ends.
func (r *registry) reap(ctx context.Context) {
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if set := r.live.Load().settings; set.Mode == lineconf.ModeHedge && set.StallAfter > 0 {
			r.sweep(r.now(), engineFlows(), engineProbe)
		}
	}
}

// sweep updates every tracked connection from the engine's byte counts and
// closes the ones that meet all the conditions. It returns how many it
// closed.
func (r *registry) sweep(now time.Time, flows map[string]flow, probe func(*lineConn) bool) int {
	after := r.live.Load().settings.StallAfter
	type line struct {
		downAt time.Time
		stuck  []*lineConn
	}
	lines := map[*member]*line{}
	r.conns.Range(func(k, _ any) bool {
		c := k.(*lineConn)
		f, ok := flows[c.key]
		if !ok || !c.settled.Load() {
			return true
		}
		st := &c.stall
		switch {
		case !st.seen:
			// A connection met for the first time has an unknown past. If it
			// has received something, assume that was just now; if it has
			// only sent, its request has been waiting since it was opened.
			st.seen = true
			if f.down > 0 {
				st.downAt = now
			} else if f.up > 0 {
				st.pending = f.start
			}
		case f.down != st.down:
			st.pending, st.downAt = time.Time{}, now
		case f.up != st.up && st.pending.IsZero():
			st.pending = now
		}
		st.up, st.down = f.up, f.down
		l := lines[c.curM]
		if l == nil {
			l = &line{}
			lines[c.curM] = l
		}
		if st.downAt.After(l.downAt) {
			l.downAt = st.downAt
		}
		if !st.pending.IsZero() && now.Sub(st.pending) >= after {
			l.stuck = append(l.stuck, c)
		}
		return true
	})
	closed := 0
	for m, l := range lines {
		if len(l.stuck) == 0 || now.Sub(l.downAt) < after {
			continue
		}
		c := l.stuck[0]
		if !m.probeDue(now) || probe(c) {
			continue
		}
		doubted := m.avoided(now, c.g.hold) || !c.curP.AliveForTestUrl(c.g.testURL)
		if !doubted && probe(c) {
			continue
		}
		for _, c := range l.stuck {
			if f, ok := flows[c.key]; ok {
				_ = f.close()
				closed++
			}
		}
		m.reaped.Add(int64(len(l.stuck)))
		log.Warnln("[Turnout] %s is dead and %d connections were waiting on it; closed them so the clients reconnect", m.name, len(l.stuck))
	}
	return closed
}
