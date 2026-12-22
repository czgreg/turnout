package takeover

import (
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"os"
	"path/filepath"
	"testing"
)

func TestAdoptPreservesEligiblePrimariesWithoutAdoptingPins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	err := os.WriteFile(path, []byte(`proxy-groups:
  - {name: fb-p-first, type: fallback, proxies: [a, b]}
  - {name: fb-work-p-other, type: fallback, proxies: [b, a]}
  - {name: fb-pin-3, type: fallback, proxies: [c, b]}
sub-rules:
  perterm:
    - SRC-IP-CIDR,192.0.2.3/32,fb-pin-3
    - SRC-IP-SUFFIX,0.0.2.3/10,fb-p-first
  perterm-work:
    - SRC-IP-SUFFIX,0.0.2.3/10,fb-work-p-other
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	prefs := priorPrimaries(path, nil)
	if len(prefs) != 2 || prefs[mihomo.UnitName("", "s0.0.2.3")].Primary != "a" || prefs[mihomo.UnitName("work", "s0.0.2.3")].Primary != "b" {
		t.Fatal(prefs)
	}
}
