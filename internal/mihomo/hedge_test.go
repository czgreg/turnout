package mihomo

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

func TestHedgeSectionIsRenderedOnlyWhenOn(t *testing.T) {
	cfg := config.DataPlaneConfig{ConfigPath: filepath.Join(t.TempDir(), "config.yaml")}
	cfg.ApplyDefaults()
	cfg.URLTest.NodePattern = ""
	enabled := true
	var out []subscribe.Outbound
	for i, tag := range []string{"red/a", "green/b", "blue/c"} {
		out = append(out, subscribe.Outbound{"type": "trojan", "tag": tag, "server": "192.0.2.1", "server_port": 4000 + i, "password": "lab"})
	}
	render := func(h config.HedgeConfig) (map[string]any, *Topology) {
		r := NewRenderer(cfg).WithNode(config.NodeConfig{ClientSubnet: "10.9.0.0/24"}).WithLoadBalance(true).
			WithPools([]config.PoolConfig{{Name: "ai", PerTerminal: &enabled, NodePattern: ".*", DomainSuffix: []string{"example.org"}}}).
			WithTerminalPins([]config.TerminalPin{{IP: "10.9.0.7", Node: "red/a", Class: "ai"}}).WithHedge(h)
		data, topo, err := r.Compile(out, nil)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err = yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		return doc, topo
	}
	plain, base := render(config.HedgeConfig{})
	off, same := render(config.HedgeConfig{Mode: "off", StickyPools: []string{"ai"}})
	if plain["turnout"] != nil || off["turnout"] != nil || base.Generation != same.Generation {
		t.Fatalf("a switched-off line group changed the engine configuration: %s vs %s", base.Generation, same.Generation)
	}
	doc, topo := render(config.HedgeConfig{Mode: "hedge", StickyPools: []string{"ai"}, Scope: []string{"10.9.0.0/25"}})
	if topo.Generation == base.Generation {
		t.Fatal("switching the line group on must publish a new generation")
	}
	text, _ := yaml.Marshal(map[string]any{"turnout": doc["turnout"]})
	set, err := lineconf.Parse(text)
	if err != nil || set.Mode != lineconf.ModeHedge || len(set.Scope) != 1 {
		t.Fatalf("%v %+v", err, set)
	}
	pin := PinGroupName("ai", "10.9.0.7", "red/a")
	if len(topo.Pairs[pin]) == 0 || !set.Sticky[pin] {
		t.Fatalf("pinned group %s of a sticky pool is not sticky", pin)
	}
	for name, pair := range topo.Pairs {
		want := slices.Contains(topo.Choices["ai"], name) || name == pin
		if set.Sticky[name] != want {
			t.Errorf("group %s %v: sticky=%v", name, pair, set.Sticky[name])
		}
	}
	if len(set.Sticky) == 0 {
		t.Fatal("no sticky groups")
	}
}
