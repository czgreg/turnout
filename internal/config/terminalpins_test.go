package config

import (
	"strings"
	"testing"
)

func TestVIPConfig_IsVIP(t *testing.T) {
	v := VIPConfig{
		NodePattern: `美国_(BGP|IEPL)`,
		Nodes:       []string{"hutao/香港_独享"},
	}
	cases := []struct {
		tag  string
		want bool
	}{
		{"hutao/美国_BGP_A", true},
		{"ash/美国_IEPL-01", true},
		{"hutao/香港_独享", true},     // explicit list
		{"hutao/日本_BGP_A", false}, // same subscription, wrong region
		{"fishcloud/🇺🇸 美国02 境外中转", false},
		{"", false},
	}
	for _, c := range cases {
		if got := v.IsVIP(c.tag); got != c.want {
			t.Errorf("IsVIP(%q) = %v, want %v", c.tag, got, c.want)
		}
	}
}

// An empty VIPConfig must classify nothing — the common case for a node that
// has not adopted VIP marking.
func TestVIPConfig_Empty(t *testing.T) {
	var v VIPConfig
	for _, tag := range []string{"a/b", "", "hutao/美国_BGP_A"} {
		if v.IsVIP(tag) {
			t.Errorf("empty VIPConfig classified %q as VIP", tag)
		}
	}
}

// A pattern that does not compile must yield false rather than panicking:
// validateVIP rejects it at load time, but IsVIP is also reachable from a
// config assembled in memory (tests, tools).
func TestVIPConfig_BadPatternIsFalse(t *testing.T) {
	v := VIPConfig{NodePattern: `(?=lookahead)`} // RE2 has no lookahead
	if v.IsVIP("hutao/美国_BGP_A") {
		t.Error("uncompilable pattern matched")
	}
}

func TestValidateVIP(t *testing.T) {
	ok := &Config{VIP: VIPConfig{NodePattern: `美国_(BGP|IEPL)`, Nodes: []string{"hutao/香港_独享"}}}
	if err := ok.validateVIP(); err != nil {
		t.Errorf("valid VIP config rejected: %v", err)
	}

	empty := &Config{}
	if err := empty.validateVIP(); err != nil {
		t.Errorf("empty VIP config rejected: %v", err)
	}

	badRe := &Config{VIP: VIPConfig{NodePattern: `(?=x)`}}
	if err := badRe.validateVIP(); err == nil {
		t.Error("uncompilable node_pattern accepted")
	} else if !strings.Contains(err.Error(), "node_pattern") {
		t.Errorf("error %q does not name the offending field", err)
	}

	badList := &Config{VIP: VIPConfig{Nodes: []string{"ok", "  "}}}
	if err := badList.validateVIP(); err == nil {
		t.Error("empty vip.nodes entry accepted")
	}
}

func TestPinsByClass(t *testing.T) {
	pins := []TerminalPin{
		{IP: "10.1.2.42", Class: "", Node: "asia1"},
		{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
		{IP: "10.1.2.43", Class: "", Node: "asia2"},
		{IP: "", Class: "", Node: "ignored"},
		{IP: "10.1.2.44", Class: "", Node: ""},
	}
	got := PinsByClass(pins)
	if got[""]["10.1.2.42"] != "asia1" || got[""]["10.1.2.43"] != "asia2" {
		t.Errorf("default class = %v", got[""])
	}
	if got["ai-pool"]["10.1.2.42"] != "us1" {
		t.Errorf("ai-pool class = %v", got["ai-pool"])
	}
	if _, ok := got[""]["10.1.2.44"]; ok {
		t.Error("pin with an empty node was kept")
	}
	if _, ok := got[""][""]; ok {
		t.Error("pin with an empty ip was kept")
	}

	if PinsByClass(nil) != nil {
		t.Error("PinsByClass(nil) should be nil so the renderer skips the map")
	}
}

func TestValidateTerminalPins(t *testing.T) {
	base := func(pins ...TerminalPin) *Config {
		return &Config{
			Pools:        []PoolConfig{{Name: "ai-pool", NodePattern: "美国"}},
			TerminalPins: pins,
		}
	}

	ok := base(
		TerminalPin{IP: "10.1.2.42", Class: "", Node: "asia1"},
		TerminalPin{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
	)
	if err := ok.validateTerminalPins(); err != nil {
		t.Fatalf("valid pins rejected: %v", err)
	}

	cases := []struct {
		name string
		cfg  *Config
		want string
	}{
		{"bad ip", base(TerminalPin{IP: "10.1.2", Node: "n"}), "not an IPv4"},
		{"ipv6", base(TerminalPin{IP: "2001:db8::1", Node: "n"}), "not an IPv4"},
		{"empty node", base(TerminalPin{IP: "10.1.2.42", Node: ""}), "node is required"},
		{"unknown class", base(TerminalPin{IP: "10.1.2.42", Class: "nope", Node: "n"}), "not a configured pool"},
		{"duplicate", base(
			TerminalPin{IP: "10.1.2.42", Class: "", Node: "a"},
			TerminalPin{IP: "10.1.2.42", Class: "", Node: "b"},
		), "duplicate"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.cfg.validateTerminalPins()
			if err == nil {
				t.Fatalf("%s: accepted", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not contain %q", err, c.want)
			}
		})
	}

	// Same IP in two different classes is the point of the feature, not a
	// duplicate.
	twoClasses := base(
		TerminalPin{IP: "10.1.2.42", Class: "", Node: "a"},
		TerminalPin{IP: "10.1.2.42", Class: "ai-pool", Node: "b"},
	)
	if err := twoClasses.validateTerminalPins(); err != nil {
		t.Errorf("one IP pinned in two classes rejected: %v", err)
	}
}
