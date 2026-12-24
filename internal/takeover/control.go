package takeover

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

func (c *Controller) pending(unit string) *trial {
	if p := c.state.Pending; p != nil && p.Unit == unit {
		return p
	}
	return c.state.Repairs[unit]
}

func (c *Controller) step(ctx context.Context, t *mihomo.Topology) (err error) {
	ps, connections, telemetryErr := c.engine.inspect(ctx)
	if ps == nil {
		return errors.Join(errors.New("proxy graph unavailable"), telemetryErr)
	}
	if _, ok := ps[t.Generation]; !ok {
		c.retry = true
		return errors.New("applied generation missing")
	}
	if telemetryErr != nil {
		defer func() { err = errors.Join(err, fmt.Errorf("connection telemetry: %w", telemetryErr)) }()
	}
	c.observe(t, ps)
	c.readLines(ctx, t)
	now := c.now()
	w := &c.work
	w.init()
	w.round++
	active := c.activity(t, connections, now)
	// A cache reset is an observation, not a reason to exclude the affected units.
	changed := false
	for u, class := range t.Units {
		observed := ps[u].Now
		if !slices.Contains(t.Choices[class], observed) || !slices.Equal(ps[observed].All, t.Pairs[observed]) {
			return c.drift(u)
		}
		p := c.pending(u)
		if p != nil && (p.After == observed || p.Before == observed) || p == nil && observed == c.state.Choices[u] {
			continue
		}
		before := c.state.Choices[u]
		if p != nil {
			before = p.Before
			c.clear(p)
		}
		c.state.Repairs[u] = &trial{Unit: u, Before: before, After: observed, Reason: "recheck", Task: c.taskID(), Started: now, Applied: now, Recover: true}
		c.state.Choices[u] = observed
		changed = true
	}
	if changed {
		c.updateView(t)
		if err := c.persist(); err != nil {
			return err
		}
	}
	check := func(p *trial) error { return c.verify(ctx, t, ps, connections, p, c.now(), telemetryErr == nil) }
	if c.urgent && !c.state.Unverified && !c.rescueOnly {
		c.relieving.Store(true)
		acted, soon, e := c.relieve(ctx, t, ps, connections, now, telemetryErr == nil)
		c.relieving.Store(false)
		// With a rescue only seconds away, nothing slow is started.
		if e != nil || acted || soon {
			return e
		}
	}
	if p := c.state.Pending; p != nil {
		leaf := ps[p.After].Now
		if ps[p.Unit].Now != p.After || leaf != t.Pairs[p.After][0] || !now.Before(p.Started.Add(lease)) || c.state.Unverified || c.rescueOnly {
			return check(p)
		}
		if telemetryErr == nil && p.Verification.Rounds > 0 {
			if !now.Before(p.Verification.Next) {
				return check(p)
			}
			// Auxiliary work cannot consume the reserved start of a post-cutover round.
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, p.Verification.Next.Sub(now))
			defer stop()
		}
		if !ps[leaf].Alive && c.testPath(ctx, p.Unit) == disconnected {
			return c.recoverRoute(ctx, t, ps, p)
		}
	}
	// A slow restoration and an unrelated outage must each get a fresh window.
	if len(c.state.Repairs) > 0 && (w.round%2 == 1 || len(c.state.Repairs) == len(t.Units) || c.hasUrgentRepair()) {
		p := c.nextRepair()
		before := ps[p.Unit].Now
		if e := check(p); e != nil {
			return e
		}
		if c.state.Choices[p.Unit] != before || c.now().Sub(now) > 8*time.Second {
			return nil
		}
	}
	if acted, e := c.patrol(ctx, t, ps, c.now()); e != nil || acted {
		return e
	}
	if p := c.state.Pending; p != nil {
		if ctx.Err() != nil || now.Before(p.Verification.Next) && !c.now().Before(p.Verification.Next) {
			return ctx.Err()
		}
		return check(p)
	}
	if c.state.Unverified || c.rescueOnly || ctx.Err() != nil {
		return ctx.Err()
	}
	seen := map[string]bool{}
	for _, u := range active {
		pair := ps[u].Now
		nodes := t.Pairs[pair]
		r := w.route(pair)
		if c.pending(u) != nil || len(nodes) < 2 || seen[pair] || !r.failedAt.IsZero() {
			continue
		}
		seen[pair] = true
		current := ps[pair].Now
		if !ps[current].Alive {
			continue
		}
		if current != nodes[0] && slices.Contains(nodes, current) {
			if dest := c.findPair(t, ps, u, current); dest != "" && c.reachable(ctx, dest) {
				return c.begin(ctx, t, u, pair, dest, "hold")
			}
		} else if current == nodes[0] && !ps[nodes[1]].Alive && !now.Before(r.backupDue) {
			r.backupDue = now.Add(time.Minute)
			if dest := c.findPair(t, ps, u, current); dest != "" && dest != pair && len(t.Pairs[dest]) > 1 && c.reachable(ctx, t.Pairs[dest][1]) {
				return c.begin(ctx, t, u, pair, dest, "standby")
			}
		}
	}
	if telemetryErr != nil || ctx.Err() != nil {
		return ctx.Err()
	}
	return c.quality(ctx, t, ps, active, c.now())
}

func (c *Controller) activity(t *mihomo.Topology, cs []connection, now time.Time) []string {
	w := &c.work
	for _, conn := range cs {
		if ip := net.ParseIP(conn.Metadata.SourceIP); ip == nil || ip.IsLoopback() {
			continue
		}
		for _, name := range conn.Chains {
			if _, ok := t.Units[name]; ok {
				w.active[name] = now
			}
		}
	}
	var active []string
	for u, when := range w.active {
		if _, ok := t.Units[u]; !ok || now.Sub(when) > 5*time.Minute {
			delete(w.active, u)
		} else {
			active = append(active, u)
		}
	}
	sort.Strings(active)
	c.statusMu.Lock()
	c.status.Active = len(active)
	c.statusMu.Unlock()
	return active
}

func (c *Controller) hasUrgentRepair() bool {
	for _, p := range c.state.Repairs {
		if !p.Recover || !p.FailedAt.IsZero() && c.now().Sub(p.FailedAt) <= time.Minute {
			return true
		}
	}
	return false
}
func (c *Controller) nextRepair() *trial {
	var ids, staged []string
	for u, p := range c.state.Repairs {
		ids = append(ids, u)
		if !p.FailedAt.IsZero() && c.now().Sub(p.FailedAt) <= time.Minute {
			staged = append(staged, u)
		}
	}
	if len(staged) > 0 {
		ids = staged
	}
	sort.Strings(ids)
	p := c.state.Repairs[ids[c.work.repairCursor%len(ids)]]
	c.work.repairCursor++
	return p
}

func bothDown(ps map[string]proxy, nodes []string) bool {
	for _, n := range nodes {
		if p, ok := ps[n]; !ok || p.Alive {
			return false
		}
	}
	return len(nodes) > 0
}
func (c *Controller) reachable(ctx context.Context, via string) bool {
	if via == "" {
		return false
	}
	for _, target := range c.cfg.Targets {
		if c.probe(ctx, via, target, 0).Valid {
			return true
		}
	}
	return false
}

type pathHealth int

const (
	unknown pathHealth = iota
	forwarding
	disconnected
)

func (c *Controller) testPath(ctx context.Context, via string) pathHealth {
	if len(c.cfg.Targets) != 2 || via == "" {
		return unknown
	}
	hard := true
	for _, target := range c.cfg.Targets {
		s := c.probe(ctx, via, target, 0)
		if s.Valid {
			return forwarding
		}
		hard = hard && s.Failed
	}
	if hard && ctx.Err() == nil {
		return disconnected
	}
	return unknown
}

// Group by the immutable fallback, not by the presence of a sampled connection.
// Every fourth pass selects the least recently checked due path without priority.
func (c *Controller) patrol(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, now time.Time) (bool, error) {
	w := &c.work
	groups := map[string][]string{}
	for u, pair := range c.state.Choices {
		if c.pending(u) == nil {
			groups[pair] = append(groups[pair], u)
		}
	}
	best := ""
	priority := -1
	for pair, units := range groups {
		r := w.route(pair)
		leaf := ps[pair].Now
		down := bothDown(ps, t.Pairs[pair])
		if leaf != r.leaf || down && !r.down {
			r.hardDue = time.Time{}
		}
		if leaf != r.leaf {
			r.failedAt = time.Time{}
			r.wave = nil
		}
		if now.Before(r.hardDue) {
			continue
		}
		score := 0
		for _, u := range units {
			if _, ok := w.active[u]; ok {
				score = 1
				break
			}
		}
		if down || !ps[leaf].Alive {
			score += 2
		}
		if !r.failedAt.IsZero() && now.Sub(r.failedAt) <= time.Minute {
			score += 4
			if r.wave == nil && r.awaiting {
				score += 4
			}
		}
		if w.round%4 == 0 {
			score = 0
		}
		if best == "" || score > priority || score == priority && (r.checked.Before(w.route(best).checked) || r.checked.Equal(w.route(best).checked) && pair < best) {
			priority, best = score, pair
		}
	}
	if best == "" {
		return false, nil
	}
	units := groups[best]
	c.sortByActivity(units)
	return c.inspectRoute(ctx, t, ps, best, units, now, nil)
}

func (c *Controller) sortByActivity(units []string) {
	w := &c.work
	slices.SortFunc(units, func(a, b string) int {
		if n := w.active[b].Compare(w.active[a]); n != 0 {
			return n
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
}

// inspectRoute probes the line a pair is on and, once its loss is confirmed,
// moves the pair's units elsewhere. Without a line report the loss is
// confirmed by two failed probes at least ten seconds apart. distress, when
// set, is since when real connections have been failing on both lines of the
// pair: ten seconds of that and one failed probe confirm it as well.
func (c *Controller) inspectRoute(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, best string, units []string, now time.Time, distress *time.Time) (bool, error) {
	u := units[0]
	r := c.work.route(best)
	leaf := ps[best].Now
	if leaf != r.leaf {
		r.failedAt = time.Time{}
		r.wave = nil
	}
	r.checked, r.leaf, r.down = now, leaf, bothDown(ps, t.Pairs[best])
	r.hardDue = now.Add(time.Minute)
	if !slices.Contains(t.Pairs[best], leaf) {
		return false, c.drift(u)
	}
	// A probe that failed at any point of the same distress stands: real
	// connections have kept failing on both lines ever since.
	probed := distress != nil && !r.failedAt.IsZero() && !r.failedAt.Before(*distress)
	began := now
	if !probed {
		if c.testPath(ctx, leaf) != disconnected {
			r.failedAt = time.Time{}
			r.wave = nil
			return false, ctx.Err()
		}
		now = c.now()
	}
	r.hardDue = now.Add(10 * time.Second)
	failed := []string{leaf}
	if distress != nil {
		// Real connections failed on every line of the pair.
		failed = t.Pairs[best]
		if age := c.lines.At.Sub(*distress); age < distressFor {
			if !probed {
				r.failedAt, r.awaiting = now, true
			}
			// Come back when the ten seconds are up, with a fresh report.
			c.setDistressDue(best, maxTime(now, began.Add(distressFor-age)))
			return true, nil
		}
	} else {
		if r.failedAt.IsZero() || now.Sub(r.failedAt) > time.Minute {
			r.failedAt = now
			r.awaiting = true
			r.wave = nil
			return true, nil
		}
		if now.Sub(r.failedAt) < 10*time.Second {
			return true, nil
		}
	}
	r.failedAt = now
	r.awaiting = false
	if wave := r.wave; wave != nil {
		leader := c.pending(wave.leader)
		if distress == nil && now.Before(wave.due) || leader != nil && !leader.Recover && leader.After == wave.dest {
			return true, nil
		}
		if leader == nil && ps[wave.leader].Now == wave.dest && ps[wave.dest].Now == t.Pairs[wave.dest][0] && c.reachable(ctx, wave.leader) {
			return true, c.expand(ctx, t, best, units[:min(len(units), wave.width)], wave)
		}
		r.wave = nil
	}
	dest := c.rescueChoice(ctx, t, ps, u, best, failed)
	if dest != "" {
		if err := c.begin(ctx, t, u, best, dest, "rescue"); err != nil {
			return true, err
		}
		r.wave = &rescueWave{leader: u, dest: dest, width: 4, due: c.now().Add(20 * time.Second)}
		if distress != nil {
			c.setDistressDue(best, c.now())
		}
		return true, nil
	}
	r.hardDue = c.now().Add(20 * time.Second)
	c.setDistressDue(best, r.hardDue)
	if !now.Before(r.alertDue) {
		c.event("rescue_failed", u, "no verified rescue for "+best, true)
		r.alertDue = now.Add(5 * time.Minute)
	}
	return false, ctx.Err()
}

// One journal barrier covers a wave. A crash at any individual PUT is settled
// by the observed selector; unattempted members are still on Before.
func (c *Controller) expand(ctx context.Context, t *mihomo.Topology, before string, units []string, wave *rescueWave) error {
	for _, u := range units {
		c.state.Repairs[u] = &trial{Unit: u, Before: before, After: wave.dest, Reason: "rescue", Task: c.taskID(), Started: c.now()}
	}
	if err := c.persist(); err != nil {
		for _, u := range units {
			delete(c.state.Repairs, u)
		}
		return err
	}
	wave.leader = units[0]
	wave.width = min(32, wave.width*2)
	wave.due = c.now().Add(10 * time.Second)
	for _, u := range units {
		if err := c.move(ctx, t, u, before, wave.dest); err != nil {
			return err
		}
		c.state.Repairs[u].Applied = c.now()
	}
	c.event("rescue_wave", wave.leader, fmt.Sprintf("%d units: %s -> %s", len(units), before, wave.dest), false)
	return c.persist()
}

func (c *Controller) rescueChoice(ctx context.Context, t *mihomo.Topology, ps map[string]proxy, u, before string, failed []string) string {
	var options []string
	for _, p := range c.candidates(t, ps, u, before, true) {
		if !slices.Contains(failed, t.Pairs[p][0]) {
			options = append(options, p)
		}
	}
	r := c.work.route(before)
	for i := range options {
		if ctx.Err() != nil {
			return ""
		}
		if d, ok := ctx.Deadline(); ok && i > 0 && time.Until(d) < 15*time.Second {
			return ""
		}
		p := options[r.rescue%len(options)]
		r.rescue++
		if c.reachable(ctx, p) {
			return p
		}
	}
	return ""
}
func (c *Controller) findPair(t *mihomo.Topology, ps map[string]proxy, unit, node string) string {
	first := ""
	for _, p := range t.Choices[t.Units[unit]] {
		if t.Pairs[p][0] == node && ps[p].Now == node {
			if len(t.Pairs[p]) > 1 && ps[t.Pairs[p][1]].Alive {
				return p
			}
			if first == "" {
				first = p
			}
		}
	}
	return first
}
func (c *Controller) candidates(t *mihomo.Topology, ps map[string]proxy, unit, before string, emergency bool) []string {
	var other, same, unproven []string
	from := t.Pairs[before]
	for _, name := range t.Choices[t.Units[unit]] {
		node := t.Pairs[name][0]
		if before == name || node == ps[before].Now || c.findPair(t, ps, unit, node) != name {
			continue
		}
		if !ps[node].Alive || c.state.Isolated[node].After(c.now()) {
			if emergency {
				unproven = append(unproven, name)
			}
			continue
		}
		if mihomo.SubscriptionOf(node) != mihomo.SubscriptionOf(from[0]) {
			other = append(other, name)
		} else {
			same = append(same, name)
		}
	}
	return append(append(other, same...), unproven...)
}
