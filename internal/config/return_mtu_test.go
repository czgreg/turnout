package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReturnConfig_EffectiveMTU(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	if got := (ReturnConfig{}).EffectiveMTU(); got != DefaultReturnMTU {
		t.Fatalf("omitted mtu: EffectiveMTU() = %d, want %d", got, DefaultReturnMTU)
	}
	if got := (ReturnConfig{MTU: intPtr(0)}).EffectiveMTU(); got != 0 {
		t.Fatalf("disabled mtu=0: EffectiveMTU() = %d, want 0", got)
	}
	if got := (ReturnConfig{MTU: intPtr(1380)}).EffectiveMTU(); got != 1380 {
		t.Fatalf("explicit mtu=1380: EffectiveMTU() = %d, want 1380", got)
	}
}

func TestLoad_ReturnMTUValidation(t *testing.T) {
	writeCfg := func(t *testing.T, mtuLine string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "gateway.yaml")
		body := "node:\n  return:\n    gateway_ip: \"10.1.0.1\"\n" + mtuLine
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cases := []struct {
		name    string
		mtuLine string
		want    int
		wantErr bool
	}{
		{name: "omitted defaults to 1400", mtuLine: "", want: DefaultReturnMTU},
		{name: "zero disables capping", mtuLine: "    mtu: 0\n", want: 0},
		{name: "custom valid 1380", mtuLine: "    mtu: 1380\n", want: 1380},
		{name: "lower bound 576", mtuLine: "    mtu: 576\n", want: 576},
		{name: "upper bound 9000", mtuLine: "    mtu: 9000\n", want: 9000},
		{name: "negative rejected", mtuLine: "    mtu: -1\n", wantErr: true},
		{name: "below 576 rejected", mtuLine: "    mtu: 575\n", wantErr: true},
		{name: "above 9000 rejected", mtuLine: "    mtu: 9001\n", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeCfg(t, tc.mtuLine))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "node.return.mtu") {
					t.Fatalf("Load() err = %v, want node.return.mtu error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := cfg.Node.Return.EffectiveMTU(); got != tc.want {
				t.Errorf("EffectiveMTU() = %d, want %d", got, tc.want)
			}
		})
	}
}
