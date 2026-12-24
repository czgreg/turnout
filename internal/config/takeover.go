package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	TakeoverQualityPort  = 11083
	TakeoverLivePort     = 11084
	TakeoverDNSPort      = 11116
	MaxLiveLanes         = 64
	TakeoverLastPort     = TakeoverLivePort + MaxLiveLanes
	TakeoverTargetCount  = 2
	TakeoverSweepBatches = 8
	MaxTakeoverNodes     = MaxLiveLanes * TakeoverSweepBatches / TakeoverTargetCount
)

// Existing liveness lanes and the independent DNS listener retain their ports.
func TakeoverLivePortFor(lane int) int {
	port := TakeoverLivePort + lane
	if port >= TakeoverDNSPort {
		port++
	}
	return port
}

func TakeoverLiveLanes(nodes int) int {
	jobs := nodes * TakeoverTargetCount
	return min(max(1, jobs), max(8, (jobs+TakeoverSweepBatches-1)/TakeoverSweepBatches))
}

// Targets are operator-approved static HTTPS objects, never URLs observed on clients.
type TakeoverConfig struct {
	Enabled  bool        `yaml:"enabled"`
	Targets  []string    `yaml:"targets"`
	DailyMiB int         `yaml:"daily_mib"`
	Hedge    HedgeConfig `yaml:"hedge"`
}

func (c *Config) validateTakeover() error {
	t := &c.Takeover
	if err := t.Hedge.validate(c.Pools); err != nil {
		return err
	}
	if !t.Enabled {
		if t.Hedge.Active() {
			return fmt.Errorf("takeover.hedge requires takeover.enabled")
		}
		return nil
	}
	if !c.LoadBalance.PerTerminal || c.NodeQualify.PoolMode != "auto" || !c.NodeQualify.Enabled || len(c.NodeQualify.PoolMembers) > 0 || len(c.NodeQualify.EmergencyPromoteChain) > 0 {
		return fmt.Errorf("takeover requires per_terminal and automatic node qualification without manual pool overrides")
	}
	if c.Node.ClientSubnet == "" || c.DataPlane.TProxyPort == 0 {
		return fmt.Errorf("takeover requires TPROXY and client_subnet")
	}
	if _, err := parseClientSubnet(c.Node.ClientSubnet); err != nil {
		return fmt.Errorf("takeover: %w", err)
	}
	if host, _, err := net.SplitHostPort(c.DataPlane.ClashAPI.ExternalController); err != nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("takeover requires a loopback clash_api controller")
	}
	reserved := func(port int) bool { return port >= TakeoverQualityPort && port <= TakeoverLastPort }
	if reserved(c.DataPlane.TProxyPort) {
		return fmt.Errorf("takeover: tproxy_port conflicts with a probe listener")
	}
	for _, addr := range []string{c.API.Listen, c.DataPlane.ClashAPI.ExternalController, c.DataPlane.DNS.Listen} {
		host, p, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(p)
		if reserved(port) && (host == "" || host == "localhost" || net.ParseIP(host).IsUnspecified() || net.ParseIP(host).IsLoopback()) {
			return fmt.Errorf("takeover: %s conflicts with a probe listener", addr)
		}
	}
	if c.Watchdog.Checks.EgressProbe || c.Watchdog.Checks.EffectivePoolHealthyMin() > 1 {
		return fmt.Errorf("takeover requires egress_probe off and pool_healthy_min <= 1; a single route must not veto global health")
	}
	if _, err := regexp.Compile(c.DataPlane.URLTest.NodePattern); err != nil {
		return fmt.Errorf("takeover: invalid default node_pattern: %w", err)
	}
	for _, p := range c.Pools {
		if !p.PerTerminalEnabled() || len(p.RequiresPassing) > 0 || !ruleListTagPattern.MatchString(p.Name) || strings.HasPrefix(p.Name, "ta-") {
			return fmt.Errorf("takeover: pool %q requires per_terminal, a safe name and no legacy requires_passing gate", p.Name)
		}
	}
	for _, s := range c.DataPlane.DNS.ProxyDoH {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "dns-out" || !strings.HasSuffix(s, "#dns-out") {
			return fmt.Errorf("takeover: proxy_doh must use HTTPS via #dns-out")
		}
	}
	if err := t.ValidateTargets(); err != nil {
		return err
	}
	if t.DailyMiB == 0 {
		t.DailyMiB = 512
	}
	if t.DailyMiB < 8 || t.DailyMiB > 65536 {
		return fmt.Errorf("takeover.daily_mib must be between 8 and 65536")
	}
	return nil
}

func (t TakeoverConfig) ValidateTargets() error {
	if len(t.Targets) != TakeoverTargetCount {
		return fmt.Errorf("takeover requires two independent HTTPS targets")
	}
	hosts := map[string]bool{}
	for i, s := range t.Targets {
		u, err := url.Parse(s)
		if err != nil {
			return fmt.Errorf("takeover: invalid target %d", i)
		}
		h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if u.Scheme != "https" || !strings.Contains(h, ".") || net.ParseIP(h) != nil || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".localhost") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" && u.Port() != "443" || hosts[h] {
			return fmt.Errorf("takeover: target %d must be a distinct public HTTPS host without credentials, query or fragment", i)
		}
		hosts[h] = true
	}
	return nil
}

// ValidateClientSubnet keeps the ingress-membership guard for live network API edits.
func ValidateClientSubnet(s, ingressIP string) error {
	ipnet, err := parseClientSubnet(s)
	if err != nil {
		return err
	}
	if tip := net.ParseIP(ingressIP); tip != nil && !ipnet.Contains(tip) {
		return fmt.Errorf("client_subnet %q does not contain ingress_ip %s — diverted traffic would never arrive", s, ingressIP)
	}
	return nil
}

// TPROXY matches the original client source; the firewall's next hop can be on a separate link.
func parseClientSubnet(s string) (*net.IPNet, error) {
	if s == "" {
		return nil, fmt.Errorf("client_subnet must not be empty")
	}
	if strings.ContainsAny(s, " \t\n\r") {
		return nil, fmt.Errorf("client_subnet must not contain whitespace")
	}
	ip, ipnet, err := net.ParseCIDR(s)
	if err != nil {
		return nil, fmt.Errorf("client_subnet %q is not a CIDR: %w", s, err)
	}
	if ip.To4() == nil || len(ipnet.Mask) != net.IPv4len {
		return nil, fmt.Errorf("client_subnet %q must be IPv4 (TPROXY rules are IPv4-only)", s)
	}
	ones, bits := ipnet.Mask.Size()
	if ones > bits-1 {
		return nil, fmt.Errorf("client_subnet %q is a single host — the diverted segment must cover more than one address", s)
	}
	if ones < 8 {
		return nil, fmt.Errorf("client_subnet %q is wider than /8 — that would divert effectively the whole internet", s)
	}
	if !ip.Equal(ipnet.IP) {
		return nil, fmt.Errorf("client_subnet %q has host bits set; use the network address %s", s, ipnet.IP)
	}
	return ipnet, nil
}
