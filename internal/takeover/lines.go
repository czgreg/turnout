package takeover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

// The forwarder reports what real client connections saw on every line. The
// controller uses the report for the one thing it cannot learn by polling in
// time: which pair is failing its users right now. With the stock engine
// there is no report and nothing here applies.
const (
	// A pair is in distress when this many consecutive client connections,
	// to at least this many destinations, failed on both of its lines.
	distressConns = 3
	distressDests = 2
	// The failures must still be happening.
	distressFresh = 15 * time.Second
	// They must have gone on this long before the pair is abandoned. The
	// controller's own probe of the line has to fail within the same time.
	distressFor = 10 * time.Second
	// How often a pair in distress is looked at again when nothing could be
	// done for it.
	distressRetry = 5 * time.Second
	// How often the report is polled between passes.
	linesEvery = 2 * time.Second
	// How long a line stays listed in the status after real traffic put it
	// aside.
	avoidedShown = 30 * time.Minute
)

func (e *clash) lines(ctx context.Context) (*linestat.Snapshot, error) {
	var s linestat.Snapshot
	if err := e.do(ctx, linestat.Path, nil, &s); err != nil {
		if errors.Is(err, errAbsent) {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// LinesStatus is the summary of the line report in the takeover status.
type LinesStatus struct {
	// Forwarder is the forwarder's version; empty with the stock engine.
	Forwarder string    `json:"forwarder,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	At        time.Time `json:"at,omitempty"`
	// Avoided lists lines real traffic has put aside; Distress lists pairs
	// whose users are failing on both lines.
	Avoided  []string `json:"avoided,omitempty"`
	Distress []string `json:"distress,omitempty"`
}

// TakeoverLines returns the forwarder's line report as last read.
func (c *Controller) TakeoverLines() *linestat.Snapshot {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	return c.report_
}

// readLines refreshes the line report for this pass.
func (c *Controller) readLines(ctx context.Context, t *mihomo.Topology) {
	ls, err := c.engine.lines(ctx)
	if err != nil {
		ls = nil
	}
	c.lines = ls
	c.forwarder.Store(ls != nil)
	sum := LinesStatus{}
	c.urgent = false
	if ls != nil {
		sum = LinesStatus{Forwarder: ls.Forwarder, Mode: ls.Mode, At: ls.At}
		for name, m := range ls.Members {
			if m.AvoidedAt == nil {
				continue
			}
			if ls.At.Sub(*m.AvoidedAt) < avoidedShown {
				sum.Avoided = append(sum.Avoided, name)
			}
			if last, seen := c.avoidSeen[name]; !seen || m.AvoidedAt.After(last) {
				if c.avoidSeen == nil {
					c.avoidSeen = map[string]time.Time{}
				}
				c.avoidSeen[name] = *m.AvoidedAt
				// Only what happened while this controller was watching is
				// news; the first report after a start is history.
				if c.linesSeen {
					c.event("line_avoided", name, fmt.Sprintf("%s failed real traffic while the other line of its pair answered; new connections avoid it", name), false)
				}
			}
		}
		for name := range c.avoidSeen {
			if _, ok := ls.Members[name]; !ok {
				delete(c.avoidSeen, name)
			}
		}
		for pair := range t.Pairs {
			if _, ok := c.distressed(pair); ok {
				sum.Distress = append(sum.Distress, pair)
				c.urgent = true
			}
		}
		slices.Sort(sum.Avoided)
		slices.Sort(sum.Distress)
		c.linesSeen = true
	}
	c.statusMu.Lock()
	c.status.Lines, c.report_ = sum, ls
	c.statusMu.Unlock()
}

// distressed reports whether real connections are failing on both lines of
// a pair, and since when.
func (c *Controller) distressed(pair string) (since time.Time, ok bool) {
	if c.lines == nil {
		return
	}
	d := c.lines.Groups[pair].Distress
	if d == nil || d.Count < distressConns || d.Destinations < distressDests || c.lines.At.Sub(d.Last) > distressFresh {
		return
	}
	return d.Since, true
}

// relieve acts on the pair whose users have been failing longest. It runs
// ahead of every other duty of a pass: verification of older moves and the
// patrol can wait, people who cannot connect should not. soon reports that a
// pair becomes actionable within seconds.
func (c *Controller) relieve(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, connections []connection, now time.Time, telemetry bool) (acted, soon bool, err error) {
	w := &c.work
	best := ""
	var first time.Time
	for pair := range t.Pairs {
		since, ok := c.distressed(pair)
		if !ok {
			continue
		}
		if due := w.route(pair).distressDue; now.Before(due) {
			soon = soon || due.Sub(now) <= distressRetry
			continue
		}
		if best == "" || since.Before(first) || since.Equal(first) && pair < best {
			best, first = pair, since
		}
	}
	if best == "" {
		return false, soon, nil
	}
	r := w.route(best)
	c.setDistressDue(best, now.Add(distressRetry))
	var units []string
	for u, pair := range c.state.Choices {
		if pair == best && c.pending(u) == nil {
			units = append(units, u)
		}
	}
	// A rescue already under way for this pair is checked now instead of at
	// its turn in the queue, so the rest of the pair can follow.
	if wave := r.wave; wave != nil {
		if leader := c.pending(wave.leader); leader != nil && !leader.Recover && leader.After == wave.dest && !leader.Applied.IsZero() {
			if err := c.verify(ctx, t, ps, connections, leader, c.now(), telemetry); err != nil {
				return true, false, err
			}
		}
	}
	if len(units) == 0 {
		return false, soon, nil
	}
	c.sortByActivity(units)
	acted, err = c.inspectRoute(ctx, t, ps, best, units, now, &first)
	return acted, soon, err
}

// setDistressDue records when a pair in distress is looked at again. The
// watcher reads it without waiting for a pass to finish.
func (c *Controller) setDistressDue(pair string, at time.Time) {
	c.work.route(pair).distressDue = at
	c.dueMu.Lock()
	if c.due == nil {
		c.due = map[string]time.Time{}
	}
	c.due[pair] = at
	c.dueMu.Unlock()
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// watchLines polls the line report between passes. A pass can spend most of
// a minute on slow probes for work that is not urgent; when users start
// failing on both lines of a pair meanwhile, that pass is cut short and the
// next one starts at once.
func (c *Controller) watchLines(ctx context.Context, wake chan<- struct{}) {
	tick := time.NewTicker(linesEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !c.forwarder.Load() {
			continue
		}
		ls, err := c.engine.lines(ctx)
		if err != nil || ls == nil || !c.needsRelief(ls, c.now()) {
			continue
		}
		if !c.relieving.Load() {
			if cancel := c.cancelPass.Load(); cancel != nil {
				(*cancel)()
			}
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// needsRelief reports whether the report shows a pair in distress that the
// controller has not dealt with or put off.
func (c *Controller) needsRelief(ls *linestat.Snapshot, now time.Time) bool {
	c.dueMu.Lock()
	defer c.dueMu.Unlock()
	for pair, g := range ls.Groups {
		d := g.Distress
		if d == nil || d.Count < distressConns || d.Destinations < distressDests || ls.At.Sub(d.Last) > distressFresh {
			continue
		}
		if due, known := c.due[pair]; !known || !now.Before(due) {
			return true
		}
	}
	return false
}
