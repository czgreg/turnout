package config

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// VIPConfig marks which airport nodes are "VIP" so the console and the
// per-IP pool report can tell them apart from ordinary nodes. It is pure
// classification: nothing in the data path reads it.
//
// Both selectors are operator-owned and OR-ed:
//   - NodePattern is a Go RE2 regexp matched against the rendered node tag
//     ("<subscription>/<name>"). Go RE2 has no lookaround — use alternation.
//   - Nodes is an explicit tag list for the cases a regexp would misfire on
//     (two airports that name a node the same way).
//
// VIP is deliberately NOT derived from the subscription: an airport can add
// or rename nodes without notice, and a rule that silently reclassified half
// the pool would make the console's VIP column lie. An invalid pattern is a
// load error rather than "no VIPs", same reasoning as node_exclude_pattern.
type VIPConfig struct {
	NodePattern string   `yaml:"node_pattern,omitempty"`
	Nodes       []string `yaml:"nodes,omitempty"`
}

// IsVIP reports whether a rendered node tag is classified VIP. The pattern
// is recompiled per call: VIP runs on operator-facing read paths only (a
// few hundred tags per request), and caching it would need an invalidation
// hook on every config edit.
func (v VIPConfig) IsVIP(tag string) bool {
	for _, n := range v.Nodes {
		if n == tag {
			return true
		}
	}
	if v.NodePattern == "" {
		return false
	}
	re, err := regexp.Compile(v.NodePattern)
	if err != nil {
		return false
	}
	return re.MatchString(tag)
}

// TerminalPin pins one terminal IP's egress for ONE class to a named node.
// Class "" is the default ("other", non-AI) class; any other value is a
// pools[].name such as "ai-pool".
//
// Only the primary is pinned. The secondary keeps being drawn by the same
// HRW + cross-subscription rule the unpinned assignment uses, so a pinned
// terminal still fails over to another ingress instead of going dark when
// the chosen node dies. Pinning both would require the operator to name two
// nodes and would leave the terminal with no candidate when either is gone.
//
// Persisted in gateway.yaml because an operator who moves a VIP user onto a
// specific exit expects it to survive a redeploy; the API writes the whole
// list back through configstore.Store, which preserves subscriptions[].
type TerminalPin struct {
	IP    string `yaml:"ip"`
	Class string `yaml:"class"`
	Node  string `yaml:"node"`
}

// PinsByClass groups pins into class → ip → node. Malformed entries are
// skipped rather than trusted: validateTerminalPins rejects them at load
// time, and a pin is never worth failing a render over.
func PinsByClass(pins []TerminalPin) map[string]map[string]string {
	if len(pins) == 0 {
		return nil
	}
	out := make(map[string]map[string]string, 2)
	for _, p := range pins {
		if p.IP == "" || p.Node == "" {
			continue
		}
		m := out[p.Class]
		if m == nil {
			m = make(map[string]string)
			out[p.Class] = m
		}
		m[p.IP] = p.Node
	}
	return out
}

// validateTerminalPins enforces what the renderer and the PUT handler both
// rely on: an IPv4 literal, a class that names a configured pool (or "" for
// the default class), a non-empty node, and no duplicate (ip, class) pair —
// duplicates would make "which pin wins" depend on list order.
//
// The node tag itself is NOT validated here: gateway.yaml loads before any
// subscription is fetched, so the tag set does not exist yet. PUT checks it
// against the live node list; a yaml-authored pin naming a node that never
// shows up is skipped by the renderer (see mihomo.Renderer.pinsForClass).
func (c *Config) validateTerminalPins() error {
	pools := make(map[string]bool, len(c.Pools))
	for _, p := range c.Pools {
		pools[p.Name] = true
	}
	seen := make(map[string]bool, len(c.TerminalPins))
	for i, p := range c.TerminalPins {
		if ip := net.ParseIP(strings.TrimSpace(p.IP)); ip == nil || ip.To4() == nil {
			return fmt.Errorf("terminal_pins[%d]: ip %q is not an IPv4 address", i, p.IP)
		}
		if p.Node == "" {
			return fmt.Errorf("terminal_pins[%d] (%s): node is required", i, p.IP)
		}
		if p.Class != "" && !pools[p.Class] {
			return fmt.Errorf("terminal_pins[%d] (%s): class %q is not a configured pool (use \"\" for the default class)",
				i, p.IP, p.Class)
		}
		key := p.IP + "\x00" + p.Class
		if seen[key] {
			return fmt.Errorf("terminal_pins: duplicate pin for ip %s class %q", p.IP, p.Class)
		}
		seen[key] = true
	}
	return nil
}

// validateVIP rejects an uncompilable node_pattern and empty list entries.
// Same fail-closed reasoning as node_exclude_pattern: a typo that compiles to
// "matches nothing" is undetectable, but one that does not compile is not.
func (c *Config) validateVIP() error {
	return ValidateVIPConfig(c.VIP)
}

// ValidateVIPConfig is the same check for a candidate rule, so
// PUT /api/pools/vip can reject a bad edit before it lands in gateway.yaml
// (where it would become a load error for the next process start).
func ValidateVIPConfig(v VIPConfig) error {
	if v.NodePattern != "" {
		if _, err := regexp.Compile(v.NodePattern); err != nil {
			return fmt.Errorf("vip.node_pattern: invalid regexp: %w", err)
		}
	}
	for i, n := range v.Nodes {
		if strings.TrimSpace(n) == "" {
			return fmt.Errorf("vip.nodes[%d]: empty entry", i)
		}
	}
	return nil
}
