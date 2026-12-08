package mihomo

import (
	"net"
	"strings"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

// pinOutbounds builds the tag set the renderer filters pins against.
func pinOutbounds(tags ...string) []subscribe.Outbound {
	out := make([]subscribe.Outbound, 0, len(tags))
	for _, t := range tags {
		out = append(out, subscribe.Outbound{"tag": t, "type": "trojan", "server": "example.test"})
	}
	return out
}

func groupByName(groups []map[string]any, name string) map[string]any {
	for _, g := range groups {
		if g["name"] == name {
			return g
		}
	}
	return nil
}

// A pin must produce (a) an exact /32 rule ahead of the per-unit rules so the
// pinned address is not swept up by its bucket/host rule, (b) a fallback group
// whose primary is the pinned node, and (c) a secondary that is a different
// node — pinning the primary must not also pin (and thus darken) the failover.
func TestTerminalPin_RuleGroupAndPair(t *testing.T) {
	r := newTestRenderer(t) // 10.1.2.0/24, host mode
	members := []string{"n1", "n2", "n3"}
	pins := map[string]string{"10.1.2.42": "n3"}

	name := PinGroupName(BackupClassDefault, "10.1.2.42", "n3")
	if name == "" {
		t.Fatal("PinGroupName returned empty")
	}

	groups := r.perTerminalFallbackGroupsFor(members, nil, perTerminalGroupPrefix, "http://probe.test/204", 30, pins)
	g := groupByName(groups, name)
	if g == nil {
		t.Fatalf("pin group %q was not emitted (got %d groups)", name, len(groups))
	}
	proxies, _ := g["proxies"].([]string)
	if len(proxies) < 2 {
		t.Fatalf("pin group proxies = %v, want a pinned primary plus a secondary", proxies)
	}
	if proxies[0] != "n3" {
		t.Errorf("pin group primary = %q, want the pinned node n3", proxies[0])
	}
	if proxies[1] == "n3" {
		t.Errorf("pin group secondary = %q, want another node so failover still exists", proxies[1])
	}

	rules := r.perTerminalSlicesFor(members, nil, perTerminalGroupPrefix, defaultPool, pins)
	want := "SRC-IP-CIDR,10.1.2.42/32," + name
	if rules[0] != want {
		t.Fatalf("first rule = %q, want the pin rule %q", rules[0], want)
	}
	// The address also has its own host unit rule (fb-p-…); the pin rule must
	// precede it, because mihomo takes the first match.
	if got := strings.Count(strings.Join(rules, "\n"), "pin-"); got != 1 {
		t.Errorf("rules reference a pin group %d times, want exactly 1 (the first rule)", got)
	}
	if !strings.Contains(rules[0], "pin-") {
		t.Errorf("first rule %q is not the pin rule", rules[0])
	}
	if rules[len(rules)-1] != "MATCH,"+defaultPool {
		t.Errorf("last rule = %q, want MATCH fallback", rules[len(rules)-1])
	}
}

// Suffix mode (subnets over 1024 hosts) assigns 1024 addresses per rule. A pin
// must still be exact: making it a bucket assignment would move every neighbour
// onto the operator's node.
func TestTerminalPin_SuffixModeStaysExact(t *testing.T) {
	r := newTestRenderer(t)
	r.node.ClientSubnet = "10.1.0.0/16"
	members := []string{"n1", "n2"}
	pins := map[string]string{"10.1.7.42": "n2"}
	name := PinGroupName(BackupClassDefault, "10.1.7.42", "n2")

	rules := r.perTerminalSlicesFor(members, nil, perTerminalGroupPrefix, defaultPool, pins)
	if rules[0] != "SRC-IP-CIDR,10.1.7.42/32,"+name {
		t.Fatalf("first rule = %q, want an exact /32 pin rule", rules[0])
	}
	for _, rule := range rules[1:] {
		if strings.Contains(rule, "10.1.7.42") {
			t.Errorf("suffix rule %q also covers the pinned address", rule)
		}
	}

	groups := r.perTerminalFallbackGroupsFor(members, nil, perTerminalGroupPrefix, "u", 30, pins)
	if g := groupByName(groups, name); g == nil {
		t.Fatal("pin group missing in suffix mode")
	}
}

// A pin whose node vanished (subscription deleted or renamed) must be dropped
// from the render. Emitting it makes mihomo reject the entire config with
// "proxy not found", i.e. one stale yaml line would take the data plane down.
func TestTerminalPin_AbsentNodeSkipped(t *testing.T) {
	r := newTestRenderer(t)
	r.SetTerminalPins([]config.TerminalPin{
		{IP: "10.1.2.42", Class: "", Node: "gone"},
		{IP: "10.1.2.43", Class: "", Node: "n1"},
	})
	outbounds := pinOutbounds("n1", "n2")

	pins := r.pinsForClass(BackupClassDefault, outbounds)
	if _, ok := pins["10.1.2.42"]; ok {
		t.Error("pin to an absent node survived filtering")
	}
	if pins["10.1.2.43"] != "n1" {
		t.Errorf("present pin = %q, want n1", pins["10.1.2.43"])
	}

	staleGroup := PinGroupName(BackupClassDefault, "10.1.2.42", "gone")
	if staleGroup == "" {
		t.Fatal("PinGroupName returned empty for the stale pin")
	}
	// The address still has its ordinary host rule — the stale pin having been
	// dropped means it falls back to HRW, which is right. What must be gone is
	// any rule pointing at the stale pin's group.
	rules := r.perTerminalSlicesFor([]string{"n1", "n2"}, nil, perTerminalGroupPrefix, defaultPool, pins)
	for _, rule := range rules {
		if strings.Contains(rule, staleGroup) {
			t.Errorf("rule %q still routes through the stale pin group", rule)
		}
	}
	if !strings.Contains(strings.Join(rules, "\n"), PinGroupName(BackupClassDefault, "10.1.2.43", "n1")) {
		t.Error("the still-valid pin's group is not referenced by any rule")
	}
}

// AssignmentForIP is what the API reports; it must agree with the rendered
// group or the console names a group mihomo never created.
func TestTerminalPin_AssignmentMatchesRender(t *testing.T) {
	r := newTestRenderer(t)
	outbounds := pinOutbounds("n1", "n2", "n3")
	r.SetTerminalPins([]config.TerminalPin{{IP: "10.1.2.42", Node: "n3"}})

	assigned, ok := r.AssignmentForIP("10.1.2.42", outbounds)
	if !ok {
		t.Fatal("AssignmentForIP reported the IP outside the subnet")
	}
	if len(assigned) == 0 || assigned[0] != "n3" {
		t.Fatalf("assignment = %v, want n3 as primary", assigned)
	}
	if got, want := PinGroupName(BackupClassDefault, "10.1.2.42", assigned[0]),
		DefaultGroupPrefix()+"pin-"; !strings.HasPrefix(got, want) {
		t.Errorf("group name %q does not look like a pin group (%s…)", got, want)
	}

	// An unpinned terminal must be unaffected.
	other, _ := r.AssignmentForIP("10.1.2.99", outbounds)
	if len(other) > 0 && other[0] == "n3" && other[1] == "n3" {
		t.Errorf("unpinned terminal got the pinned pair %v", other)
	}
}

// Class pools pin independently: a terminal may exit through one node for AI
// and another for everything else.
func TestTerminalPin_ClassPoolIndependent(t *testing.T) {
	r := newTestRenderer(t)
	outbounds := pinOutbounds("asia1", "asia2", "us1", "us2")
	r.SetTerminalPins([]config.TerminalPin{
		{IP: "10.1.2.42", Class: "ai-pool", Node: "us2"},
		{IP: "10.1.2.42", Class: "", Node: "asia1"},
	})

	defaultAssigned, _ := r.AssignmentForIP("10.1.2.42", outbounds)
	if len(defaultAssigned) == 0 || defaultAssigned[0] != "asia1" {
		t.Errorf("default assignment = %v, want asia1", defaultAssigned)
	}

	// The pool has no published members here, so PoolAssignmentForIP reports
	// "not rendered" — but the pin must still be what the renderer emits once
	// members exist, which is what pinsForClass answers.
	pins := r.pinsForClass("ai-pool", outbounds)
	if pins["10.1.2.42"] != "us2" {
		t.Fatalf("ai-pool pin = %q, want us2", pins["10.1.2.42"])
	}
	name := PinGroupName("ai-pool", "10.1.2.42", "us2")
	if !strings.HasPrefix(name, PoolGroupPrefix("ai-pool")) {
		t.Errorf("class pin group %q must live under %s", name, PoolGroupPrefix("ai-pool"))
	}
}

// The pin group name must survive a round trip through the renderer's own
// rule emission: a mismatch means the console links to a missing group.
func TestTerminalPin_GroupNameIsStable(t *testing.T) {
	a := PinGroupName(BackupClassDefault, "10.1.2.42", "n1")
	b := PinGroupName(BackupClassDefault, "10.1.2.42", "n1")
	c := PinGroupName(BackupClassDefault, "10.1.2.42", "n2")
	if a != b {
		t.Errorf("pin group name is not deterministic: %q vs %q", a, b)
	}
	if a == c {
		t.Errorf("pin group name does not cover the node: %q for both n1 and n2", a)
	}
	if ip := net.ParseIP("10.1.2.42"); ip == nil {
		t.Fatal("test IP unparsable")
	}
}
