package takeover

import (
	"os"
	"strings"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"gopkg.in/yaml.v3"
)

// Use the last published primary as a preference, never as eligibility.
// Pair names can change when just their secondary disappears.
func priorPrimaries(path string, choices map[string]string) map[string]mihomo.Preference {
	prefs := map[string]mihomo.Preference{}
	for unit, pair := range choices {
		prefs[unit] = mihomo.Preference{Pair: pair}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return prefs
	}
	var old struct {
		Groups []struct {
			Name    string   `yaml:"name"`
			Type    string   `yaml:"type"`
			Members []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
		Rules map[string][]string `yaml:"sub-rules"`
	}
	if yaml.Unmarshal(b, &old) != nil {
		return prefs
	}
	primary := map[string]string{}
	for _, g := range old.Groups {
		if g.Type == "fallback" && len(g.Members) > 0 {
			primary[g.Name] = g.Members[0]
		}
	}
	for u, pair := range choices {
		if tag := primary[pair]; tag != "" {
			prefs[u] = mihomo.Preference{Pair: pair, Primary: tag}
		}
	}
	for sub, rules := range old.Rules {
		class := ""
		if sub != "perterm" {
			var found bool
			class, found = strings.CutPrefix(sub, "perterm-")
			if !found {
				continue
			}
		}
		for _, line := range rules {
			parts := strings.Split(line, ",")
			prefix := mihomo.DefaultGroupPrefix()
			if class != "" {
				prefix = mihomo.PoolGroupPrefix(class)
			}
			if len(parts) != 3 || !strings.HasPrefix(parts[2], prefix+"p-") {
				continue
			}
			key, _, ok := strings.Cut(parts[1], "/")
			if !ok {
				continue
			}
			switch parts[0] {
			case "SRC-IP-SUFFIX":
				key = "s" + key
			case "SRC-IP-CIDR":
			default:
				continue
			}
			if n := primary[parts[2]]; n != "" {
				prefs[mihomo.UnitName(class, key)] = mihomo.Preference{Pair: parts[2], Primary: n}
			}
		}
	}
	return prefs
}
