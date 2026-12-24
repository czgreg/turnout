package lineconf

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	s, err := Parse([]byte("mode: rule\nproxies: []\n"))
	if err != nil || s.Mode != ModeOff {
		t.Fatalf("a configuration without the section: %+v %v", s, err)
	}
	s, err = Parse([]byte(`
turnout:
  hedge:
    mode: hedge
    scope: [10.0.5.0/24, "fd00::/8"]
    delay-min-ms: 200
    delay-max-ms: 900
    sticky-delay-min-ms: 5000
    hold-seconds: 90
    sticky-hold-seconds: 600
    sticky-groups: [fb-ai-1, fb-ai-2]
    stall-after-ms: 8000
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != ModeHedge || s.DelayMin != 200*time.Millisecond || s.DelayMax != 900*time.Millisecond ||
		s.StickyDelayMin != 900*time.Millisecond || s.Hold != 90*time.Second || s.StickyHold != 10*time.Minute ||
		!s.Sticky["fb-ai-2"] || s.Sticky["fb-1"] || s.StallAfter != 8*time.Second {
		t.Fatalf("%+v", s)
	}
	for addr, want := range map[string]bool{"10.0.5.9": true, "10.0.6.9": false, "::ffff:10.0.5.9": true, "fd00::1": true, "2001:db8::1": false} {
		if got := s.InScope(netip.MustParseAddr(addr)); got != want {
			t.Errorf("inScope(%s) = %v", addr, got)
		}
	}
	if s.InScope(netip.Addr{}) {
		t.Error("a connection without a source is in scope")
	}
	if all := Default(); !all.InScope(netip.MustParseAddr("192.0.2.1")) {
		t.Error("an empty scope should cover every client")
	}
	for text, part := range map[string]string{
		"turnout: {hedge: {mode: on}}":                                          "unknown mode",
		"turnout: {hedge: {mode: true}}":                                        "unknown mode",
		"turnout: {hedge: {mode: hedge, scope: [10.0.0.300/24]}}":               "scope",
		"turnout: {hedge: {mode: hedge, delay-min-ms: 2}}":                      "delay-min-ms",
		"turnout: {hedge: {mode: hedge, delay-min-ms: 900, delay-max-ms: 500}}": "exceeds",
		"turnout: {hedge: {mode: hedge, stall-after-ms: 200}}":                  "below one second",
		"turnout: {hedge: {mode: hedge, hold-seconds: 0}}":                      "hold-seconds",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("%s: %v", text, err)
		}
	}
}
