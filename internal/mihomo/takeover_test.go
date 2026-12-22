package mihomo

import (
	"fmt"
	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
	"slices"
	"strings"
	"testing"
)

func TestTakeoverInventoryLimitsAndOrder(t *testing.T) {
	r := newTestRenderer(t).WithLoadBalance(true)
	r.cfg.URLTest.NodePattern = ""
	r.node.ClientSubnet = "192.0.2.0/30"
	out := sampleOutbounds()
	one := out[0]
	if _, _, err := r.Compile([]subscribe.Outbound{one, one, one}, nil); err == nil || !strings.Contains(err.Error(), "duplicate proxy") {
		t.Fatal(err)
	}
	a, first, err := r.Compile(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(out)
	b, second, err := r.Compile(out, nil)
	if err != nil || !slices.Equal(a, b) || first.Generation != second.Generation || first.LiveLanes < 2 {
		t.Fatal(err, first.Generation, second.Generation)
	}
	var large []subscribe.Outbound
	for i := 0; i < 500; i++ {
		large = append(large, subscribe.Outbound{"type": "trojan", "server": "relay.example", "server_port": 443, "tag": fmt.Sprintf("test/%d", i), "password": "fake"})
	}
	r.node.ClientSubnet = "192.0.0.0/16"
	if _, _, err = r.Compile(large, nil); err == nil || !strings.Contains(err.Error(), "verification capacity") {
		t.Fatal(err)
	}
	if _, _, err = r.Compile(large[:129], nil); err == nil {
		t.Fatal("live capacity not enforced")
	}
}

func TestTakeoverCompile(t *testing.T) {
	yes := true
	r := newTestRenderer(t).WithLoadBalance(true).WithPools([]config.PoolConfig{{Name: "special", NodePattern: "US", PerTerminal: &yes, DomainSuffix: []string{"example.org"}}, {Name: "empty", NodePattern: "^absent/", PerTerminal: &yes}}).WithTerminalPins([]config.TerminalPin{{IP: "192.0.2.45", Node: "absent/x"}})
	r.cfg.URLTest.NodePattern = ""
	r.node.ClientSubnet = "192.0.0.0/16"
	data, p, err := r.Compile(sampleOutbounds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Units) != 2048 || len(p.Choices["special"]) < 2 || len(p.Choices["empty"]) != 0 {
		t.Fatalf("units %d choices %+v", len(p.Units), p.Choices)
	}
	for _, name := range p.Choices["special"] {
		for _, node := range p.Pairs[name] {
			if !strings.Contains(node, "US") {
				t.Fatal("class escaped")
			}
		}
	}
	var doc struct {
		Groups []struct {
			Name    string   `yaml:"name"`
			Type    string   `yaml:"type"`
			Members []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
		Sub map[string][]string `yaml:"sub-rules"`
	}
	if err = yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	all := map[string][]string{}
	for _, g := range doc.Groups {
		if _, exists := all[g.Name]; exists {
			t.Fatal("duplicate group", g.Name)
		}
		all[g.Name] = g.Members
	}
	if !slices.Equal(all["empty"], []string{"REJECT"}) || doc.Sub["perterm"][1] != "SRC-IP-CIDR,192.0.2.45/32,REJECT" {
		t.Fatal("empty/pinned traffic not closed")
	}
	key := PerTerminalKey("192.0.2.3", p.Subnet)
	u := UnitName("special", key)
	if !slices.Contains(all[QualityProbe], u) || slices.Contains(all[LiveProbe], u) {
		t.Fatal("wrong probe scope")
	}
	next := all[u][1]
	_, p2, err := r.Compile(sampleOutbounds(), map[string]Preference{u: {Pair: next}})
	if err != nil || p2.Initial[u] != next || p.Generation != p2.Generation {
		t.Fatal("runtime migration forced a reload", err)
	}
	if _, p, err = r.Compile(nil, nil); err != nil || len(p.Units) != 0 {
		t.Fatal(err)
	}
}
