// Package lineconf is the `turnout:` section of the engine configuration: the
// settings of the forwarder's line group. It has no engine dependency, so the
// control program validates with the same code the forwarder runs.
package lineconf

import (
	"fmt"
	"net/netip"
	"time"

	"gopkg.in/yaml.v3"
)

type Mode string

const (
	// ModeOff leaves every group exactly as the engine built it.
	ModeOff Mode = "off"
	// ModeObserve counts what happens on each line and changes nothing.
	ModeObserve Mode = "observe"
	// ModeHedge races the other member of a group when the preferred one
	// does not produce a result in time.
	ModeHedge Mode = "hedge"
)

// Settings is the `turnout:` section of the engine configuration. The stock
// engine ignores that key, so the same file loads on either binary.
type Settings struct {
	Mode Mode
	// Scope limits observation and hedging to these client sources. Empty
	// means every client.
	Scope []netip.Prefix
	// The hedge delay follows each member's own recent latency within these
	// bounds. Sticky groups use the higher floor: their exit should change
	// only when a line is clearly down.
	DelayMin, DelayMax, StickyDelayMin time.Duration
	// How long a member that failed real traffic is passed over.
	Hold, StickyHold time.Duration
	Sticky           map[string]bool
	// StallAfter closes a connection whose request has gone unanswered this
	// long on a line that is confirmed dead. Zero leaves connections alone.
	StallAfter time.Duration
}

// Default is what a configuration without the section means.
func Default() *Settings {
	return &Settings{
		Mode:           ModeOff,
		DelayMin:       150 * time.Millisecond,
		DelayMax:       1500 * time.Millisecond,
		StickyDelayMin: 400 * time.Millisecond,
		Hold:           2 * time.Minute,
		StickyHold:     30 * time.Minute,
		Sticky:         map[string]bool{},
	}
}

type rawSettings struct {
	Turnout struct {
		Hedge struct {
			Mode              string   `yaml:"mode"`
			Scope             []string `yaml:"scope"`
			DelayMinMs        *int     `yaml:"delay-min-ms"`
			DelayMaxMs        *int     `yaml:"delay-max-ms"`
			StickyDelayMinMs  *int     `yaml:"sticky-delay-min-ms"`
			HoldSeconds       *int     `yaml:"hold-seconds"`
			StickyHoldSeconds *int     `yaml:"sticky-hold-seconds"`
			StickyGroups      []string `yaml:"sticky-groups"`
			StallAfterMs      *int     `yaml:"stall-after-ms"`
		} `yaml:"hedge"`
	} `yaml:"turnout"`
}

// Parse reads the `turnout:` section from an engine configuration.
// A file without the section yields ModeOff.
func Parse(buf []byte) (*Settings, error) {
	var raw rawSettings
	if err := yaml.Unmarshal(buf, &raw); err != nil {
		return nil, fmt.Errorf("turnout: %w", err)
	}
	h := raw.Turnout.Hedge
	s := Default()
	switch Mode(h.Mode) {
	case "", ModeOff:
	case ModeObserve, ModeHedge:
		s.Mode = Mode(h.Mode)
	default:
		return nil, fmt.Errorf("turnout.hedge.mode: unknown mode %q", h.Mode)
	}
	for _, c := range h.Scope {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("turnout.hedge.scope: %w", err)
		}
		s.Scope = append(s.Scope, p.Masked())
	}
	set := func(dst *time.Duration, v *int, unit time.Duration, name string, lo, hi time.Duration) error {
		if v == nil {
			return nil
		}
		d := time.Duration(*v) * unit
		if d < lo || d > hi {
			return fmt.Errorf("turnout.hedge.%s: %v is outside %v..%v", name, d, lo, hi)
		}
		*dst = d
		return nil
	}
	for _, err := range []error{
		set(&s.DelayMin, h.DelayMinMs, time.Millisecond, "delay-min-ms", 10*time.Millisecond, 10*time.Second),
		set(&s.DelayMax, h.DelayMaxMs, time.Millisecond, "delay-max-ms", 10*time.Millisecond, 10*time.Second),
		set(&s.StickyDelayMin, h.StickyDelayMinMs, time.Millisecond, "sticky-delay-min-ms", 10*time.Millisecond, 10*time.Second),
		set(&s.Hold, h.HoldSeconds, time.Second, "hold-seconds", time.Second, 24*time.Hour),
		set(&s.StickyHold, h.StickyHoldSeconds, time.Second, "sticky-hold-seconds", time.Second, 24*time.Hour),
		set(&s.StallAfter, h.StallAfterMs, time.Millisecond, "stall-after-ms", 0, time.Minute),
	} {
		if err != nil {
			return nil, err
		}
	}
	if s.StallAfter != 0 && s.StallAfter < time.Second {
		return nil, fmt.Errorf("turnout.hedge.stall-after-ms: %v is below one second", s.StallAfter)
	}
	if s.DelayMin > s.DelayMax {
		return nil, fmt.Errorf("turnout.hedge: delay-min-ms exceeds delay-max-ms")
	}
	s.StickyDelayMin = min(max(s.StickyDelayMin, s.DelayMin), s.DelayMax)
	for _, g := range h.StickyGroups {
		s.Sticky[g] = true
	}
	return s, nil
}

// InScope reports whether a client source is covered. A connection without
// a source never is.
func (s *Settings) InScope(src netip.Addr) bool {
	if !src.IsValid() {
		return false
	}
	if len(s.Scope) == 0 {
		return true
	}
	src = src.Unmap()
	for _, p := range s.Scope {
		if p.Contains(src) {
			return true
		}
	}
	return false
}
