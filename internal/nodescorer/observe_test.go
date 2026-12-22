package nodescorer

import "testing"

func TestTakeoverDefaultPoolCounts(t *testing.T) {
	s := &Scorer{}
	nodes := map[string]map[string]any{"default/dead": {"alive": false}, "class/x": {"alive": true}, "class/y": {"alive": true}}
	s.Observe(nodes, []string{"default/dead"}, []string{"default/dead"})
	snap := s.GetSnapshot()
	if snap.Total != 1 || snap.Qualified != 1 || snap.PoolSizing.KCurrent != 1 || snap.PoolSizing.Tier1Count != 0 || len(snap.Nodes) != 3 {
		t.Fatal(snap)
	}
	for _, n := range snap.Nodes {
		if n.InPool != (n.Name == "default/dead") {
			t.Fatal(n)
		}
	}
	s.Observe(nodes, []string{"class/x", "class/y"}, []string{"class/x"})
	snap = s.GetSnapshot()
	if snap.Total != 2 || snap.Qualified != 1 || snap.PoolSizing.Tier1Count != 2 {
		t.Fatal(snap)
	}
}
