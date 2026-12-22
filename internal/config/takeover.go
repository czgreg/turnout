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
	TakeoverQualityPort = 11083
	TakeoverLivePort    = 11084
	MaxLiveLanes        = 32
	TakeoverDNSPort     = TakeoverLivePort + MaxLiveLanes
)

// Targets are operator-approved static HTTPS objects, never URLs observed on clients.
type TakeoverConfig struct {
	Enabled  bool     `yaml:"enabled"`
	Targets  []string `yaml:"targets"`
	DailyMiB int      `yaml:"daily_mib"`
}

func (c *Config) validateTakeover() error {
	t := &c.Takeover
	if !t.Enabled {
		return nil
	}
	if !c.LoadBalance.PerTerminal || c.NodeQualify.PoolMode != "auto" || !c.NodeQualify.Enabled || len(c.NodeQualify.PoolMembers) > 0 || len(c.NodeQualify.EmergencyPromoteChain) > 0 {
		return fmt.Errorf("takeover requires per_terminal and automatic node qualification without manual pool overrides")
	}
	if c.Node.ClientSubnet == "" || c.DataPlane.TProxyPort == 0 {
		return fmt.Errorf("takeover requires TPROXY and client_subnet")
	}
	if err := ValidateClientSubnet(c.Node.ClientSubnet, c.Node.IngressIP); err != nil {
		return fmt.Errorf("takeover: %w", err)
	}
	if host, _, err := net.SplitHostPort(c.DataPlane.ClashAPI.ExternalController); err != nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("takeover requires a loopback clash_api controller")
	}
	reserved := func(port int) bool { return port >= TakeoverQualityPort && port <= TakeoverDNSPort }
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
	if len(t.Targets) != 2 {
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

// ValidateClientSubnet mirrors what iproute.sh and the renderer can actually
// consume: a CIDR, IPv4, normalised (host bits clear).
//
// ingressIP is node.ingress_ip — the address diverted traffic lands on. If the
// segment cannot contain it the operator has almost certainly swapped the two
// fields; catching it here beats debugging an empty data path.
func ValidateClientSubnet(s, ingressIP string) error {
	if s == "" {
		return fmt.Errorf("client_subnet must not be empty")
	}
	if strings.ContainsAny(s, " \t\n\r") {
		return fmt.Errorf("client_subnet must not contain whitespace")
	}
	ip, ipnet, err := net.ParseCIDR(s)
	if err != nil {
		return fmt.Errorf("client_subnet %q is not a CIDR: %w", s, err)
	}
	if ip.To4() == nil || len(ipnet.Mask) != net.IPv4len {
		return fmt.Errorf("client_subnet %q must be IPv4 (TPROXY rules are IPv4-only)", s)
	}
	ones, bits := ipnet.Mask.Size()
	if ones > bits-1 {
		return fmt.Errorf("client_subnet %q is a single host — the diverted segment must cover more than one address", s)
	}
	if ones < 8 {
		return fmt.Errorf("client_subnet %q is wider than /8 — that would divert effectively the whole internet", s)
	}
	// Host bits set (e.g. 192.168.0.5/16) would make iptables match the
	// network anyway, but the API would report a subnet that is not what
	// the rules use. Reject rather than silently normalise.
	if !ip.Equal(ipnet.IP) {
		return fmt.Errorf("client_subnet %q has host bits set; use the network address %s", s, ipnet.IP)
	}
	if tip := net.ParseIP(ingressIP); tip != nil && !ipnet.Contains(tip) {
		return fmt.Errorf("client_subnet %q does not contain ingress_ip %s — diverted traffic would never arrive", s, ingressIP)
	}
	return nil
}
