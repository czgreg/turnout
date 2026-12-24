package mihomo

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

const (
	QualityPort  = config.TakeoverQualityPort
	DNSPort      = config.TakeoverDNSPort
	QualityProbe = "ta-quality"
	LiveProbe    = "ta-live"
	DNSProbe     = "ta-dns"
	DNSSelector  = dnsOutSelector
	// Leave headroom for engine metadata, history and non-unit selectors.
	maxSelectorBytes = 16 << 20
)

// Topology is produced in the same pass as the rules. Only choices, never
// the shared pair definitions, may change between topology publications.
type Topology struct {
	Generation string
	Subnet     string
	Units      map[string]string // selector -> class
	Initial    map[string]string `json:"-"`
	Policy     string
	LiveLanes  int
	DoH        []string            `json:"-"`
	Choices    map[string][]string // class -> ordered pairs
	Pairs      map[string][]string
	Members    map[string][]string
	Pins       map[string]map[string]string
	Identity   map[string]string
	rules      map[string][]string
}

func UnitName(class, key string) string {
	return fmt.Sprintf("ta-u-%x", sha256.Sum256([]byte(class+"\x00"+key)))[:21]
}

type Preference struct{ Pair, Primary string }

func (r *Renderer) Compile(out []subscribe.Outbound, previous map[string]Preference) ([]byte, *Topology, error) {
	snapshot := r.snapshot()
	t := &Topology{Subnet: snapshot.node.ClientSubnet, Units: map[string]string{}, Initial: map[string]string{}, Choices: map[string][]string{}, Pairs: map[string][]string{}, Members: map[string][]string{}, Pins: snapshot.terminalPins, Identity: map[string]string{}, rules: map[string][]string{}}
	snapshot.topology = t
	t.Policy = snapshot.PolicyID()
	t.DoH = snapshot.TakeoverDoH()
	proxies := snapshot.buildProxies(out)
	for _, p := range proxies {
		tag := p["name"].(string)
		if _, ok := t.Identity[tag]; ok {
			return nil, nil, fmt.Errorf("duplicate proxy: %q", tag)
		}
		digest, err := proxyIdentity(p)
		if err != nil {
			return nil, nil, err
		}
		t.Identity[tag] = digest
	}
	if err := snapshot.checkCapacity(out); err != nil {
		return nil, nil, err
	}
	sort.Slice(proxies, func(i, j int) bool { return proxies[i]["name"].(string) < proxies[j]["name"].(string) })
	doc := snapshot.build(out)
	doc["proxies"] = proxies
	groups := doc["proxy-groups"].([]map[string]any)
	// A generation marker distinguishes a lost HTTP response from an unapplied config.
	doc["profile"] = map[string]any{"store-selected": true}
	list := doc["listeners"].([]map[string]any)
	listen := func(name string, port int) {
		list = append(list, map[string]any{"name": name + "-in", "type": "http", "listen": "127.0.0.1", "port": port, "proxy": name})
	}
	listen(QualityProbe, QualityPort)
	listen(DNSProbe, DNSPort)
	for i := 0; i < t.LiveLanes; i++ {
		listen(LiveSelector(i), config.TakeoverLivePortFor(i))
	}
	doc["listeners"] = list
	// The stock engine ignores this key. Leaving it out while the line group
	// is off keeps the generation, and therefore the running engine, as is.
	if section := snapshot.hedge.Section(t.stickyGroups(snapshot.hedge.StickyPools)); section != nil {
		doc["turnout"] = section
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	t.Generation = fmt.Sprintf("ta-gen-%x", sha256.Sum256(raw))[:31]
	doc["proxy-groups"] = append(groups, map[string]any{"type": "select", "name": t.Generation, "proxies": []string{"REJECT"}})
	// Choices are a runtime overlay: changing one must not make the next
	// subscription refresh reload an otherwise identical topology.
	for _, g := range groups {
		name := g["name"].(string)
		if want, ok := previous[name]; ok && t.Initial[name] != "" {
			options := g["proxies"].([]string)
			i := slices.Index(options, want.Pair)
			if i < 0 && want.Primary != "" {
				i = slices.IndexFunc(options, func(pair string) bool { return t.Pairs[pair][0] == want.Primary })
			}
			if i > 0 {
				options[0], options[i] = options[i], options[0]
				t.Initial[name] = options[0]
			}
		}
	}
	data, err := yaml.Marshal(doc)
	return data, t, err
}

// stickyGroups lists the fallback groups that serve the given pools.
func (t *Topology) stickyGroups(pools []string) []string {
	var groups []string
	for _, class := range pools {
		groups = append(groups, t.Choices[class]...)
		for ip, node := range t.Pins[class] {
			if name := PinGroupName(class, ip, node); len(t.Pairs[name]) > 0 {
				groups = append(groups, name)
			}
		}
	}
	sort.Strings(groups)
	return slices.Compact(groups)
}

func (r *Renderer) takeoverGroups(out []subscribe.Outbound, url string, interval int) []map[string]any {
	t := r.topology
	tags := nodeTags(out)
	sort.Strings(tags)
	var groups []map[string]any
	group := func(name, kind string, members []string) {
		if len(members) == 0 {
			kind = "select"
			members = []string{"REJECT"}
		}
		g := map[string]any{"name": name, "type": kind, "proxies": members}
		if kind != "select" {
			g["url"] = url
			g["interval"] = interval
			g["lazy"] = kind == "fallback"
		}
		if kind == "load-balance" {
			g["strategy"] = "consistent-hashing"
		}
		groups = append(groups, g)
	}
	def := filterByPattern(tags, r.cfg.URLTest.NodePattern)
	group(outSelector, "select", []string{defaultPool, pinSelector, "DIRECT"})
	group(pinSelector, "select", def)
	group(dnsOutSelector, "select", append([]string{"REJECT"}, def...))
	group(DNSProbe, "select", def)
	units := perTerminalUnits(r.node.ClientSubnet)
	var liveNodes, probes []string
	addClass := func(class, pool, prefix string, members []string) {
		t.Members[class] = members
		liveNodes = append(liveNodes, members...)
		group(pool, "load-balance", members)
		var rules []string
		for _, ip := range pinnedIPs(t.Pins[class]) {
			node := t.Pins[class][ip]
			dest := "REJECT"
			if slices.Contains(members, node) {
				dest = PinGroupName(class, ip, node)
				pair := backupPair(node, members)
				group(dest, "fallback", pair)
				t.Pairs[dest] = pair
			}
			rules = append(rules, "SRC-IP-CIDR,"+ip+"/32,"+dest)
		}
		// Bound checks independently of subnet size, but leave a second
		// combination so a dead standby can be replaced without changing IP.
		primary := map[string]string{}
		for _, node := range members {
			pair := backupPair(node, members)
			variants := [][]string{pair}
			if len(members) > 2 && len(pair) > 1 {
				variants = append(variants, backupPair(node, withoutTag(members, pair[1])))
			}
			for _, pair := range variants {
				name := PairGroupName(prefix, pair)
				if name == "" {
					name = prefix + "only"
				}
				t.Pairs[name] = pair
				if primary[node] == "" {
					primary[node] = name
				}
				t.Choices[class] = append(t.Choices[class], name)
				group(name, "fallback", pair)
				probes = append(probes, name)
			}
		}
		for _, u := range units {
			if len(members) == 0 {
				break
			}
			name := UnitName(class, u.key)
			first := primary[hrwTopN(u.key, members, 1)[0]]
			options := slices.Clone(t.Choices[class])
			i := slices.Index(options, first)
			options[0], options[i] = options[i], options[0]
			group(name, "select", options)
			t.Units[name] = class
			t.Initial[name] = first
			rules = append(rules, u.ruleType+","+u.match+","+name)
		}
		t.rules[pool] = append(rules, "MATCH,"+pool)
	}
	addClass("", defaultPool, perTerminalGroupPrefix, def)
	for _, p := range r.pools {
		m := def
		if p.NodePattern != "" {
			m = filterByPattern(tags, p.NodePattern)
		}
		addClass(p.Name, p.Name, poolGroupPrefix(p.Name), m)
	}
	sort.Strings(liveNodes)
	liveNodes = slices.Compact(liveNodes)
	for i := 0; i < t.LiveLanes; i++ {
		group(LiveSelector(i), "select", liveNodes)
	}
	probes = append(probes, liveNodes...)
	for unit := range t.Units {
		probes = append(probes, unit)
	}
	sort.Strings(probes)
	group(QualityProbe, "select", probes)
	return groups
}

func backupPair(primary string, members []string) []string {
	var cross []string
	for _, n := range members {
		if SubscriptionOf(n) != SubscriptionOf(primary) {
			cross = append(cross, n)
		}
	}
	if len(cross) == 0 {
		cross = withoutTag(members, primary)
	}
	return append([]string{primary}, hrwTopN(primary, cross, 1)...)
}
