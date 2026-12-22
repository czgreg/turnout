package takeover

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

// Observation and backoff belong to a path. Intent and cooldown belong to a
// unit. The engine generation is a write fence, not a measurement identity.
type routeWork struct {
	awaiting                                         bool
	hardDue, screenDue, backupDue, alertDue, checked time.Time
	down                                             bool
	failedAt                                         time.Time
	leaf                                             string
	rescue, candidate, screen                        int
	wave                                             *rescueWave
}

type rescueWave struct {
	leader, dest string
	width        int
	due          time.Time
}

type workset struct {
	active       map[string]time.Time
	routes       map[string]*routeWork
	compare      *comparison
	queue        []*comparison
	repairCursor int
	round        int
}

func (w *workset) init() {
	if w.active == nil {
		w.active = map[string]time.Time{}
	}
	if w.routes == nil {
		w.routes = map[string]*routeWork{}
	}
}
func (w *workset) route(pair string) *routeWork {
	w.init()
	if w.routes[pair] == nil {
		w.routes[pair] = &routeWork{}
	}
	return w.routes[pair]
}
func (c *Controller) taskID() string {
	data, _ := json.Marshal([]any{c.cfg.Targets, screenBytes, testBytes, candidateLimit, minGain, minGainPercent, evidenceSpan, transferLimit})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (c *Controller) rebase(t *mihomo.Topology, choices map[string]string) {
	old := c.state.Plan
	stable := func(pair string) bool {
		if old == nil || len(t.Pairs[pair]) == 0 || !slices.Equal(old.Pairs[pair], t.Pairs[pair]) {
			return false
		}
		for _, n := range t.Pairs[pair] {
			if old.Identity[n] != t.Identity[n] {
				return false
			}
		}
		return true
	}
	w := &c.work
	w.init()
	for pair, r := range w.routes {
		if !stable(pair) {
			delete(w.routes, pair)
			continue
		}
		if r.wave != nil && !stable(r.wave.dest) {
			r.wave = nil
		}
	}
	for u := range w.active {
		if choices[u] == "" {
			delete(w.active, u)
		}
	}
	invalid := func(x *comparison) bool {
		return choices[x.Unit] != x.Before || !slices.Contains(t.Choices[t.Units[x.Unit]], x.After) || !stable(x.Before) || !stable(x.After) || x.Task != c.taskID()
	}
	if w.compare != nil && invalid(w.compare) {
		w.compare = nil
	}
	w.queue = slices.DeleteFunc(w.queue, invalid)
	for n, until := range c.state.Isolated {
		if old == nil || old.Identity[n] != t.Identity[n] || !until.After(c.now()) {
			delete(c.state.Isolated, n)
		}
	}
	for u, until := range c.state.Cooldown {
		if !stable(choices[u]) || !until.After(c.now()) {
			delete(c.state.Cooldown, u)
		}
	}
	// Never turn invalidated evidence into a successful confirmation. If the
	// rollback target is no longer legal, re-qualify the observed route only.
	rebaseTrial := func(p *trial) {
		if p == nil {
			return
		}
		u := p.Unit
		actual := choices[u]
		if actual == "" || actual == p.Before {
			c.clear(p)
			return
		}
		legalBefore := slices.Contains(t.Choices[t.Units[u]], p.Before) && stable(p.Before)
		sameTask := p.Task == c.taskID() && (p.Reason != "quality" || p.Verification.Task == p.Task)
		if actual == p.After && (p.Before == "" || legalBefore) && stable(p.After) && sameTask {
			return
		}
		c.clear(p)
		before := p.Before
		if !legalBefore {
			before = ""
		}
		c.state.Repairs[u] = &trial{Unit: u, Before: before, After: actual, Reason: "recheck", Task: c.taskID(), Started: c.now(), Applied: c.now(), Recover: true}
	}
	for _, p := range c.state.Repairs {
		rebaseTrial(p)
	}
	rebaseTrial(c.state.Pending)
}
