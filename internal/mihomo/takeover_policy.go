package mihomo

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

func (r *Renderer) PolicyID() string {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	b, _ := json.Marshal([]any{r.cfg, r.node, r.pools, r.terminalPins, r.perTerminal})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (r *Renderer) TakeoverDoH() []string {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	var urls []string
	for _, u := range r.cfg.DNS.ProxyDoH {
		if strings.HasSuffix(u, "#dns-out") {
			urls = append(urls, strings.TrimSuffix(u, "#dns-out"))
		}
	}
	return urls
}

func LiveSelector(i int) string {
	if i == 0 {
		return LiveProbe
	}
	return fmt.Sprintf("%s-%d", LiveProbe, i)
}

// Cap both the number of fresh probes needed per sweep and the quadratic
// selector membership before allocating the expanded YAML graph.
func (r *Renderer) checkCapacity(out []subscribe.Outbound) error {
	tags := nodeTags(out)
	def := filterByPattern(tags, r.cfg.URLTest.NodePattern)
	units := len(perTerminalUnits(r.node.ClientSubnet))
	unique := map[string]bool{}
	total := 0
	add := func(prefix string, nodes []string) {
		for _, n := range nodes {
			unique[n] = true
		}
		if len(nodes) > 0 {
			total += units * (256 + 2*len(nodes)*(len(prefix)+18))
		}
	}
	add(perTerminalGroupPrefix, def)
	for _, p := range r.pools {
		members := def
		if p.NodePattern != "" {
			members = filterByPattern(tags, p.NodePattern)
		}
		add(poolGroupPrefix(p.Name), members)
	}
	if total > maxSelectorBytes || len(unique) > 4*config.MaxLiveLanes {
		return fmt.Errorf("takeover: topology exceeds verification capacity (%d eligible nodes, %d estimated selector bytes)", len(unique), total)
	}
	r.topology.LiveLanes = min(max(1, 2*len(unique)), max(8, (len(unique)+3)/4))
	return nil
}

// A handoff must not silently select the legacy DIRECT stub or the legacy
// all-regions fallback because one provider is unavailable.
func (r *Renderer) HandoffPools(out []subscribe.Outbound) (map[string][]string, error) {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	tags := nodeTags(out)
	def := filterByPattern(tags, r.cfg.URLTest.NodePattern)
	pools := map[string][]string{defaultPool: def}
	for _, p := range r.pools {
		members := def
		if p.NodePattern != "" {
			members = filterByPattern(tags, p.NodePattern)
		}
		pools[p.Name] = members
	}
	for name, members := range pools {
		if len(members) == 0 {
			return nil, fmt.Errorf("no eligible legacy exit for %s", name)
		}
		class := name
		if class == defaultPool {
			class = ""
		}
		for _, pin := range r.terminalPins[class] {
			if !slices.Contains(members, pin) {
				return nil, fmt.Errorf("unavailable pinned exit for %s", name)
			}
		}
	}
	return pools, nil
}
