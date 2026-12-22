package takeover

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/watchdog"
)

func (c *Controller) Name() watchdog.CheckName { return watchdog.CheckPoolHealthy }

type liveJob struct{ node, target string }
type liveSweep struct {
	generation string
	started    time.Time
	left       []liveJob
	incomplete bool
}

const maxSweepAge = 110 * time.Second

func (c *Controller) newSweep(t *mihomo.Topology) liveSweep {
	s := liveSweep{generation: t.Generation, started: c.now()}
	seen := map[string]bool{}
	var nodes []string
	for _, members := range t.Members {
		for _, node := range members {
			if !seen[node] {
				nodes = append(nodes, node)
				seen[node] = true
			}
		}
	}
	sort.Strings(nodes)
	if seen[c.lastLive] {
		for i, n := range nodes {
			if n == c.lastLive {
				nodes[0], nodes[i] = nodes[i], nodes[0]
				break
			}
		}
	}
	for _, target := range c.cfg.Targets {
		for _, node := range nodes {
			s.left = append(s.left, liveJob{node, target})
		}
	}
	for i, job := range s.left {
		if job.node == c.lastLive && job.target == c.lastTarget {
			s.left[0], s.left[i] = s.left[i], s.left[0]
			break
		}
	}
	return s
}

// Each worker owns a different selector and listener until its request is
// complete. A partial sweep never constitutes another negative sample.
func (c *Controller) Check(parent context.Context) watchdog.CheckResult {
	unknown := watchdog.CheckResult{Name: c.Name(), Unknown: true, Detail: "incomplete route evidence"}
	if !c.liveMu.TryLock() {
		return unknown
	}
	defer c.liveMu.Unlock()
	v := c.view.Load()
	if v == nil || c.publishing.Load() || len(c.cfg.Targets) != config.TakeoverTargetCount {
		c.sweep = liveSweep{}
		return unknown
	}
	gen := v.plan.Generation
	unknown.Generation = gen
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	matches := func() bool { v := c.view.Load(); return v != nil && v.plan.Generation == gen }
	current := func() bool {
		if ctx.Err() != nil || c.publishing.Load() || !matches() || !c.policyMatches(v.plan, v.sourcePolicy) {
			return false
		}
		_, err := c.engine.read(ctx, gen)
		return err == nil && !c.publishing.Load() && matches()
	}
	if !current() {
		c.sweep = liveSweep{}
		return unknown
	}
	if c.sweep.generation != gen || len(c.sweep.left) == 0 {
		c.sweep = c.newSweep(v.plan)
	}
	s := &c.sweep
	if len(s.left) == 0 || c.now().Sub(s.started) > maxSweepAge {
		c.sweep = liveSweep{}
		return unknown
	}
	success := func(job liveJob) watchdog.CheckResult {
		c.sweep = liveSweep{}
		if !current() {
			return unknown
		}
		c.lastLive, c.lastTarget = job.node, job.target
		c.lastSweep = c.now()
		return watchdog.CheckResult{Name: c.Name(), Generation: gen, OK: true, Detail: "at least one live TLS path verified"}
	}
	// On healthy gateways only one tiny request is necessary per tick.
	if c.lastLive != "" && s.left[0].node == c.lastLive {
		j := s.left[0]
		c.lastLive = ""
		r := c.engine.live(ctx, 0, j.node, j.target)
		if r.Reachable {
			return success(j)
		}
		if r.Failed {
			s.left = s.left[1:]
		}
	}
	lanes := min(max(1, v.plan.LiveLanes), len(s.left))
	deadline, _ := ctx.Deadline()
	for len(s.left) > 0 && time.Until(deadline) > 6200*time.Millisecond {
		n := min(lanes, len(s.left))
		results := make([]sample, n)
		batch, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for i, job := range s.left[:n] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = c.engine.live(batch, i, job.node, job.target)
				if results[i].Reachable {
					stop()
				}
			}()
		}
		wg.Wait()
		stop()
		complete := true
		for i, r := range results {
			if r.Reachable {
				return success(s.left[i])
			}
			if !r.Failed {
				complete = false
			}
		}
		if !complete {
			s.incomplete = true
		}
		s.left = s.left[n:]
	}
	if !current() || c.now().Sub(s.started) > maxSweepAge {
		c.sweep = liveSweep{}
		return unknown
	}
	// Count a separate successful transaction at most once, including a DNS
	// request completed between two short sweeps. Never recycle old-generation
	// positives or let them mask an unrelated mandatory check.
	since := s.started
	if c.lastSweep.IsZero() {
		since = since.Add(-10 * time.Second)
	} else if c.lastSweep.Before(since) {
		since = c.lastSweep
	}
	if p := c.positive.Swap(nil); p != nil && p.generation == gen && !p.at.Before(since) && !p.at.After(c.now()) && c.now().Sub(p.at) <= maxSweepAge {
		c.sweep = liveSweep{}
		c.lastSweep = c.now()
		return watchdog.CheckResult{Name: c.Name(), Generation: gen, OK: true, Detail: "independent proxy forwarding verified"}
	}
	if len(s.left) > 0 {
		unknown.Collecting = true
		unknown.Detail = "collecting fresh route evidence"
		return unknown
	}
	c.lastSweep = c.now()
	incomplete := s.incomplete
	c.sweep = liveSweep{}
	if incomplete {
		return unknown
	}
	return watchdog.CheckResult{Name: c.Name(), Generation: gen, Detail: "all eligible paths failed fresh connection tests"}
}
