package config

import (
	"fmt"
	"slices"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
	"gopkg.in/yaml.v3"
)

// HedgeConfig controls the forwarder's line group: racing the second line of
// a pair when the first one fails or stalls. It takes effect only on a data
// plane staged with ENGINE=embedded; the stock engine ignores the section it
// renders to, so the same gateway.yaml is valid on both.
type HedgeConfig struct {
	// Mode is off (default), observe (count only) or hedge.
	Mode string `yaml:"mode"`
	// Scope limits observe and hedge to these client CIDRs. Empty means
	// every client.
	Scope []string `yaml:"scope"`
	// StickyPools are the pools whose exit should change only when a line
	// is clearly down: they wait longer before racing and stay away longer
	// from a line that failed.
	StickyPools []string `yaml:"sticky_pools"`
	// The remaining fields override the forwarder's defaults; zero keeps
	// the default.
	DelayMinMS        int `yaml:"delay_min_ms"`
	DelayMaxMS        int `yaml:"delay_max_ms"`
	StickyDelayMinMS  int `yaml:"sticky_delay_min_ms"`
	HoldSeconds       int `yaml:"hold_seconds"`
	StickyHoldSeconds int `yaml:"sticky_hold_seconds"`
	// StallAfterMS closes a connection that has waited this long for a
	// reply on a line confirmed dead. Zero leaves open connections alone.
	StallAfterMS int `yaml:"stall_after_ms"`
}

// Active reports whether anything is rendered for the forwarder.
func (h HedgeConfig) Active() bool { return h.Mode != "" && h.Mode != string(lineconf.ModeOff) }

// Section is the `turnout:` key of the engine configuration, or nil when the
// line group is off. stickyGroups are the fallback groups of the sticky pools.
func (h HedgeConfig) Section(stickyGroups []string) map[string]any {
	if !h.Active() {
		return nil
	}
	s := map[string]any{"mode": h.Mode}
	if len(h.Scope) > 0 {
		s["scope"] = slices.Clone(h.Scope)
	}
	if len(stickyGroups) > 0 {
		s["sticky-groups"] = stickyGroups
	}
	for key, v := range map[string]int{
		"delay-min-ms": h.DelayMinMS, "delay-max-ms": h.DelayMaxMS, "sticky-delay-min-ms": h.StickyDelayMinMS,
		"hold-seconds": h.HoldSeconds, "sticky-hold-seconds": h.StickyHoldSeconds, "stall-after-ms": h.StallAfterMS,
	} {
		if v != 0 {
			s[key] = v
		}
	}
	return map[string]any{"hedge": s}
}

func (h HedgeConfig) validate(pools []PoolConfig) error {
	for _, v := range []int{h.DelayMinMS, h.DelayMaxMS, h.StickyDelayMinMS, h.HoldSeconds, h.StickyHoldSeconds, h.StallAfterMS} {
		if v < 0 {
			return fmt.Errorf("takeover.hedge: negative values are not allowed")
		}
	}
	for _, name := range h.StickyPools {
		if !slices.ContainsFunc(pools, func(p PoolConfig) bool { return p.Name == name }) {
			return fmt.Errorf("takeover.hedge.sticky_pools: unknown pool %q", name)
		}
	}
	probe := h
	if !probe.Active() {
		// Check the rest of the section even while it is switched off.
		probe.Mode = string(lineconf.ModeObserve)
	}
	text, err := yaml.Marshal(map[string]any{"turnout": probe.Section(nil)})
	if err != nil {
		return err
	}
	// The forwarder parses the rendered section with the same code.
	if _, err = lineconf.Parse(text); err != nil {
		return fmt.Errorf("takeover.hedge: %w", err)
	}
	return nil
}
