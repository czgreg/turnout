package nodescorer

import (
	"slices"
	"sort"
	"time"
)

// Observe populates the existing health API without running the legacy
// rebalance, persistence or reload loops. The controller owns membership.
func (s *Scorer) Observe(nodes map[string]map[string]interface{}, candidates, members []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	snap := Snapshot{LastScoredAt: now, LastPoolUpdate: s.snap.LastPoolUpdate, Thresholds: s.cfg, PoolMode: "takeover", Total: len(candidates), RoutingPool: append([]string(nil), members...)}
	active := map[string]bool{}
	for _, tag := range members {
		active[tag] = true
	}
	for name, data := range nodes {
		n := s.scoreNode(name, data, 0)
		n.InPool = active[name]
		if n.InPool {
			snap.Qualified++
		}
		if n.Qualified && slices.Contains(candidates, name) {
			snap.PoolSizing.Tier1Count++
		}
		snap.Nodes = append(snap.Nodes, n)
	}
	sort.Slice(snap.Nodes, func(i, j int) bool { return snap.Nodes[i].Name < snap.Nodes[j].Name })
	if !slices.Equal(snap.RoutingPool, s.snap.RoutingPool) {
		snap.LastPoolUpdate = now
	}
	snap.PoolSizing.KCurrent = snap.Qualified
	snap.PoolSizing.KTarget = snap.Qualified
	s.snap = snap
}
