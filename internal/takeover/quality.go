package takeover

import (
	"context"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

const (
	lease          = 120 * time.Second
	roundBytes     = 4 * (testBytes + 8192)
	candidateLimit = 3 * time.Second
	minGain        = 500 * time.Millisecond
	minGainPercent = 30
	evidenceSpan   = 90 * time.Second
)

type comparison struct {
	Unit, Before, After, Task string
	Start, Next               time.Time
	Rounds                    int
	Wins                      [2]int
}

// The write-ahead budget includes all four transfers in a round, including
// attempts that time out. A restart must not mint additional credit.
func (c *Controller) charge(n int64, screening bool) bool {
	day := c.now().UTC().Format(time.DateOnly)
	if c.state.Date != day {
		c.state.Date = day
		c.state.Reserved = 0
	}
	limit := int64(c.cfg.DailyMiB) << 20
	if screening {
		limit = limit * 3 / 4
	}
	if n > limit-c.state.Reserved {
		return false
	}
	c.state.Reserved += n
	return true
}

func (c *Controller) quality(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, units []string, now time.Time) error {
	w := &c.work
	if len(c.cfg.Targets) != 2 || c.state.Pending != nil || c.state.Unverified || c.state.Install != nil || c.rescueOnly {
		return nil
	}
	eligible := func(u string) bool {
		_, active := w.active[u]
		pair := ps[u].Now
		nodes := t.Pairs[pair]
		return active && len(nodes) > 0 && c.pending(u) == nil && !c.state.Cooldown[u].After(now) && ps[pair].Now == nodes[0] && w.route(pair).failedAt.IsZero()
	}
	for {
		if w.compare == nil && len(w.queue) > 0 {
			w.compare, w.queue = w.queue[0], w.queue[1:]
		}
		x := w.compare
		if x == nil {
			break
		}
		u := x.Unit
		if !eligible(u) || x.Task != c.taskID() || ps[u].Now != x.Before || ps[x.After].Now != t.Pairs[x.After][0] || !ps[ps[x.After].Now].Alive || c.state.Isolated[ps[x.After].Now].After(now) || !x.Start.IsZero() && now.Sub(x.Start) > 4*time.Minute {
			w.compare = nil
			continue
		}
		if now.Before(x.Next) {
			break
		}
		if !c.charge(roundBytes, false) {
			w.compare = nil
			return nil
		}
		if err := c.persist(); err != nil {
			return err
		}
		if !c.compareRound(ctx, t, x, false) {
			w.compare = nil
			return ctx.Err()
		}
		if x.Rounds == 3 {
			w.compare = nil
			if x.won() && c.now().Sub(x.Start) <= 4*time.Minute {
				return c.begin(ctx, t, u, x.Before, x.After, "quality")
			}
		}
		return nil
	}
	// Only one comparison consumes rounds, but its spacing is useful screening time.
	var pick string
	for _, u := range units {
		if !eligible(u) {
			continue
		}
		before := ps[u].Now
		due := w.route(before).screenDue
		if now.Before(due) || w.compare != nil && w.compare.Before == before || slices.ContainsFunc(w.queue, func(x *comparison) bool { return x.Before == before }) {
			continue
		}
		if pick == "" || due.Before(w.route(ps[pick].Now).screenDue) {
			pick = u
		}
	}
	if pick == "" || !c.charge(screenBytes+8192, true) {
		return nil
	}
	if err := c.persist(); err != nil {
		return err
	}
	before := ps[pick].Now
	r := w.route(before)
	r.screenDue = now.Add(5 * time.Minute)
	target := c.cfg.Targets[r.screen%len(c.cfg.Targets)]
	r.screen++
	s := c.probe(ctx, t.Pairs[before][0], target, screenBytes)
	if s.Valid && s.Duration <= 1500*time.Millisecond {
		return nil
	}
	if s.Failed || ctx.Err() != nil {
		r.hardDue = time.Time{}
		return ctx.Err()
	}
	c.event("slow", pick, "slow or inconclusive transfer on "+before, false)
	options := c.candidates(t, ps, pick, before, false)
	if len(options) > 0 {
		x := &comparison{Unit: pick, Before: before, After: options[r.candidate%len(options)], Task: c.taskID()}
		r.candidate++
		if w.compare == nil {
			w.compare = x
		} else {
			w.queue = append(w.queue, x)
		}
	}
	return nil
}
func (x *comparison) won() bool { return x.Rounds == 3 && x.Wins[0] >= 2 && x.Wins[1] >= 2 }

// A candidate that failed in the latest round, or whose actual leaf isn't
// known, cannot be approved on the strength of earlier measurements.
func (c *Controller) compareRound(ctx context.Context, t *mihomo.Topology, x *comparison, routed bool) bool {
	if len(c.cfg.Targets) != 2 || x.Rounds >= 3 {
		return false
	}
	now := c.now()
	if x.Rounds == 0 {
		x.Start = now
	}
	before, after := t.Pairs[x.Before][0], t.Pairs[x.After][0]
	via := after
	if routed {
		via = x.Unit
	}
	wins := x.Wins
	for i, target := range c.cfg.Targets {
		var a, b sample
		if (x.Rounds+i)%2 == 0 {
			a = c.probe(ctx, before, target, testBytes)
			b = c.probe(ctx, via, target, testBytes)
		} else {
			b = c.probe(ctx, via, target, testBytes)
			a = c.probe(ctx, before, target, testBytes)
		}
		if ctx.Err() != nil || !b.Valid || b.Duration > candidateLimit || (routed && b.Leaf != after) {
			return false
		}
		if (a.Valid || a.Timeout) && a.Duration > candidateLimit && b.Duration*100 <= a.Duration*(100-minGainPercent) && a.Duration-b.Duration >= minGain {
			wins[i]++
		}
	}
	x.Wins = wins
	x.Rounds++
	x.Next = now.Add(30 * time.Second)
	if x.Rounds == 2 && x.Next.Before(x.Start.Add(evidenceSpan)) {
		x.Next = x.Start.Add(evidenceSpan)
	}
	return true
}
