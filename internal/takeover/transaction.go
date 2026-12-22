package takeover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

func (c *Controller) begin(ctx context.Context, t *mihomo.Topology, u, before, after, reason string) error {
	if c.pending(u) != nil || before == after || c.state.Choices[u] != before || !slices.Contains(t.Choices[t.Units[u]], after) {
		return c.drift(u)
	}
	p := &trial{Unit: u, Before: before, After: after, Reason: reason, Started: c.now(), Task: c.taskID()}
	if p.Reason == "quality" {
		if c.state.Unverified || c.rescueOnly || c.state.Install != nil {
			return errors.New("topology not admitted")
		}
		pair, err := c.engine.read(ctx, after)
		if err != nil {
			return err
		}
		if pair.Now != t.Pairs[after][0] || !c.reachable(ctx, after) {
			return ctx.Err()
		}
		p.Started = c.now()
		if c.state.Pending != nil || !c.charge(3*roundBytes, false) {
			return nil
		}
		p.BudgetDay = c.state.Date
		p.Credits = 3
		p.Verification = comparison{Unit: u, Before: before, After: after, Task: p.Task}
		c.state.Pending = p
	} else {
		c.state.Repairs[u] = p
	}
	if err := c.persist(); err != nil {
		c.clear(p)
		return err
	}
	if err := c.move(ctx, t, u, before, after); err != nil {
		return err
	}
	p.Applied = c.now()
	c.event(reason, u, fmt.Sprintf("%s: %s -> %s", u, before, after), reason == "rescue")
	return c.persist()
}
func (c *Controller) move(ctx context.Context, t *mihomo.Topology, u, from, to string) error {
	if _, err := c.engine.read(ctx, t.Generation); err != nil {
		return errors.Join(c.drift(u), err)
	}
	actual, err := c.engine.read(ctx, u)
	if err != nil {
		return err
	}
	if actual.Now != from || !slices.Contains(actual.All, to) || !slices.Contains(t.Choices[t.Units[u]], to) || !c.authorized(t) {
		return c.drift(u)
	}
	pair, err := c.engine.read(ctx, to)
	if err != nil {
		return err
	}
	if !slices.Equal(pair.All, t.Pairs[to]) {
		return c.drift(u)
	}
	if p := c.pending(u); p != nil && !p.Recover && pair.Now != t.Pairs[to][0] {
		return c.drift(u)
	}
	if p := c.pending(u); p != nil && p.Reason == "quality" && !p.Recover {
		old, readErr := c.engine.read(ctx, from)
		if readErr != nil {
			return readErr
		}
		if old.Now != t.Pairs[from][0] || !slices.Equal(old.All, t.Pairs[from]) || !c.now().Before(p.Started.Add(lease)) {
			return c.drift(u)
		}
	}
	if p := c.pending(u); p != nil && p.Reason == "rescue" && !p.Recover {
		old, e := c.engine.read(ctx, from)
		if e != nil {
			return e
		}
		if r := c.work.route(from); !r.failedAt.IsZero() && (old.Now != r.leaf || c.now().Sub(r.failedAt) > time.Minute) {
			return c.drift(u)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !c.authorized(t) {
		return c.drift(u)
	}
	if err = c.engine.selectMember(ctx, u, to); err != nil {
		return err
	}
	if _, err = c.engine.read(ctx, t.Generation); err != nil {
		return errors.Join(c.drift(u), err)
	}
	c.state.Choices[u] = to
	c.updateView(t)
	return nil
}
func (c *Controller) clear(p *trial) {
	if c.state.Pending == p {
		c.state.Pending = nil
	}
	delete(c.state.Repairs, p.Unit)
}
func (c *Controller) verify(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, connections []connection, p *trial, now time.Time, telemetry bool) error {
	u := p.Unit
	actual := ps[u].Now
	if actual != p.After && actual != p.Before {
		return c.drift(u)
	}
	if c.state.Choices[u] != actual {
		c.state.Choices[u] = actual
		c.updateView(t)
	}
	if actual == p.Before {
		c.clear(p)
		return c.persist()
	}
	if p.Applied.IsZero() {
		p.Applied = now
		if err := c.persist(); err != nil {
			return err
		}
	}
	if p.Recover || !now.Before(p.Started.Add(lease)) || p.Reason == "quality" && (p.Task != c.taskID() || p.Verification.Task != p.Task || c.state.Unverified || c.rescueOnly) {
		return c.recoverRoute(ctx, t, ps, p)
	}
	node := t.Pairs[p.After][0]
	if ps[p.After].Now != node || p.Reason != "quality" && !c.reachable(ctx, u) {
		return c.recoverRoute(ctx, t, ps, p)
	}
	if p.Reason == "quality" {
		for _, conn := range connections {
			if conn.Start.After(p.Applied) && slices.Contains(conn.Chains, u) && conn.Chains[0] != node {
				return c.recoverRoute(ctx, t, ps, p)
			}
		}
		x := &p.Verification
		if !telemetry || now.Before(x.Next) {
			if c.testPath(ctx, u) == disconnected {
				return c.recoverRoute(ctx, t, ps, p)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.Credits == 0 {
			return c.recoverRoute(ctx, t, ps, p)
		}
		// Credit from the previous UTC day cannot pay for today's transfers.
		if day := now.UTC().Format(time.DateOnly); day != p.BudgetDay {
			if !c.charge(int64(p.Credits)*roundBytes, false) {
				return c.recoverRoute(ctx, t, ps, p)
			}
			p.BudgetDay = day
		}
		p.Credits--
		if err := c.persist(); err != nil {
			return err
		}
		if !c.compareRound(ctx, t, x, true) || !c.now().Before(p.Started.Add(lease)) {
			return c.recoverRoute(ctx, t, ps, p)
		}
		if x.Rounds < 3 {
			return c.persist()
		}
		if !x.won() {
			return c.recoverRoute(ctx, t, ps, p)
		}
		c.state.Cooldown[u] = c.now().Add(30 * time.Minute)
	}
	if p.Reason == "rescue" {
		// They share exactly the same immutable path and received a confirmed
		// selector write. The routed probe is the post-load check for the wave.
		for unit, q := range c.state.Repairs {
			if q.Reason == p.Reason && !q.Recover && q.Before == p.Before && q.After == p.After && !q.Applied.IsZero() && ps[unit].Now == p.After {
				c.clear(q)
			}
		}
	}
	c.clear(p)
	c.event("confirmed", u, "confirmed "+u+" on "+p.After, false)
	return c.persist()
}

// The recovery obligation survives a lost response and can end at any
// verified legal path. No performance credits are spent during recovery.
func (c *Controller) recoverRoute(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, p *trial) error {
	u := p.Unit
	if !p.Recover {
		p.Recover = true
		if c.state.Pending == p {
			c.state.Pending = nil
			c.state.Repairs[u] = p
		}
		if p.Reason == "quality" {
			c.state.Isolated[t.Pairs[p.After][0]] = c.now().Add(10 * time.Minute)
		}
		if err := c.persist(); err != nil {
			return err
		}
		c.event("recovery", u, "verification failed; recovery pending for "+u, true)
	}
	now := c.now()
	if !p.FailedAt.IsZero() && now.Sub(p.FailedAt) <= time.Minute && p.FailedLeaf == ps[p.After].Now {
		return c.escape(ctx, t, ps, p)
	}
	p.FailedAt = time.Time{}
	// Do not switch away from sustained working service on a late, single good
	// sample of a long-lost original route.
	stable := !p.StableSince.IsZero() && now.Sub(p.StableSince) >= 30*time.Second
	if !stable && p.Before != "" && c.reachable(ctx, p.Before) {
		if err := c.move(ctx, t, u, p.After, p.Before); err != nil {
			return err
		}
		c.clear(p)
		c.event("rollback", u, "rolled back "+u+" to "+p.Before, false)
		return c.persist()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch c.testPath(ctx, u) {
	case forwarding:
		if p.StableSince.IsZero() || p.StableLeaf != ps[p.After].Now || now.Sub(p.StableSince) > 2*time.Minute {
			p.StableSince, p.StableLeaf = c.now(), ps[p.After].Now
		} else if stable {
			c.clear(p)
			c.event("recovered", u, "stable forwarding on "+p.After, false)
		}
	case disconnected:
		p.StableSince = time.Time{}
		p.FailedAt, p.FailedLeaf = c.now(), ps[p.After].Now
		if err := c.persist(); err != nil {
			return err
		}
		// If both checks were slow, start the candidate search with a fresh
		// deadline rather than repeating them at the beginning of the next pass.
		if d, ok := ctx.Deadline(); ok && time.Until(d) < 20*time.Second {
			return nil
		}
		return c.escape(ctx, t, ps, p)
	default:
		p.StableSince = time.Time{}
	}
	return errors.Join(ctx.Err(), c.persist())
}

func (c *Controller) escape(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, p *trial) error {
	dest := c.rescueChoice(ctx, t, ps, p.Unit, p.After, []string{p.FailedLeaf})
	if dest == "" {
		p.FailedAt = time.Time{}
		return errors.Join(ctx.Err(), c.persist())
	}
	if c.now().Sub(p.FailedAt) > time.Minute {
		return nil
	}
	c.clear(p)
	err := c.begin(ctx, t, p.Unit, p.After, dest, "rescue")
	if err != nil && c.pending(p.Unit) == nil {
		c.state.Repairs[p.Unit] = p
	}
	return err
}
