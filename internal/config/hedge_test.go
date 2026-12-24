package config

import (
	"strings"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
	"gopkg.in/yaml.v3"
)

func TestHedgeSection(t *testing.T) {
	for _, h := range []HedgeConfig{{}, {Mode: "off", Scope: []string{"10.0.0.0/24"}, StallAfterMS: 3000}} {
		if h.Active() || h.Section([]string{"g"}) != nil {
			t.Fatalf("%+v renders a section", h)
		}
	}
	h := HedgeConfig{Mode: "hedge", Scope: []string{"10.0.5.0/24"}, StickyPools: []string{"ai"}, DelayMaxMS: 900, StallAfterMS: 3000}
	text, err := yaml.Marshal(map[string]any{"turnout": h.Section([]string{"fb-ai-1", "fb-ai-2"})})
	if err != nil {
		t.Fatal(err)
	}
	s, err := lineconf.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != lineconf.ModeHedge || len(s.Scope) != 1 || !s.Sticky["fb-ai-2"] || s.DelayMax.Milliseconds() != 900 || s.StallAfter.Seconds() != 3 || s.DelayMin != lineconf.Default().DelayMin {
		t.Fatalf("%+v", s)
	}
}

func TestHedgeValidation(t *testing.T) {
	pools := []PoolConfig{{Name: "ai"}}
	for _, ok := range []HedgeConfig{{}, {Mode: "off"}, {Mode: "observe"}, {Mode: "hedge", StickyPools: []string{"ai"}, Scope: []string{"10.0.0.0/8"}}} {
		if err := ok.validate(pools); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for part, bad := range map[string]HedgeConfig{
		"unknown mode":     {Mode: "on"},
		"scope":            {Mode: "hedge", Scope: []string{"10.0.0.0"}},
		"unknown pool":     {Mode: "hedge", StickyPools: []string{"work"}},
		"below one second": {StallAfterMS: 500},
		"negative":         {Mode: "observe", HoldSeconds: -1},
		"delay-max-ms":     {Mode: "off", DelayMaxMS: 60000},
	} {
		if err := bad.validate(pools); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}
