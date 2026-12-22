package config

import (
	"strconv"
	"testing"
)

func TestTakeoverValidation(t *testing.T) {
	c := Config{}
	c.applyDefaults()
	if err := c.validateTakeover(); err != nil {
		t.Fatal(err)
	}
	c.DataPlane.TProxyPort = 7893
	c.LoadBalance.PerTerminal = true
	c.Node.ClientSubnet = "192.0.2.0/24"
	c.Node.IngressIP = "198.51.100.2"
	c.Takeover.Enabled = true
	c.Takeover.Targets = []string{"https://one.example/object", "https://two.example/fixture"}
	if err := c.validateTakeover(); err != nil {
		t.Fatal(err)
	}
	if c.Takeover.DailyMiB != 512 {
		t.Fatal(c.Takeover)
	}
	for _, s := range []string{"https://ONE.example/b", "https://user:pass@example.org/a", "https://localhost/a", "https://[::1]", "https://192.0.2.1/x", "http://foo.example/file", "https://foo.example/file?credentials=bad"} {
		c.Takeover.Targets[1] = s
		if c.validateTakeover() == nil {
			t.Errorf("accepted %s", s)
		}
	}
	c.Takeover.Targets[1] = "https://other.example/test"
	for _, port := range []int{TakeoverQualityPort, TakeoverLivePort, TakeoverDNSPort - 1, TakeoverDNSPort, TakeoverDNSPort + 1, TakeoverLastPort} {
		bad := c
		bad.DataPlane.TProxyPort = port
		if bad.validateTakeover() == nil {
			t.Fatalf("reserved port accepted: %d", port)
		}
	}
	bad := c
	for _, port := range []int{11087, TakeoverLastPort} {
		addr := "127.0.0.1:" + strconv.Itoa(port)
		for _, set := range []func(*Config){func(c *Config) { c.API.Listen = addr }, func(c *Config) { c.DataPlane.DNS.Listen = addr }, func(c *Config) { c.DataPlane.ClashAPI.ExternalController = addr }} {
			bad = c
			set(&bad)
			if bad.validateTakeover() == nil {
				t.Fatalf("shared listener accepted: %s", addr)
			}
		}
	}
	bad = c
	bad.API.Listen = "127.0.0.1:" + strconv.Itoa(TakeoverLastPort+1)
	if err := bad.validateTakeover(); err != nil {
		t.Fatal(err)
	}
	for _, doh := range []string{"https://example.org/dns-query", "http://example.org/dns-query#dns-out", "https://user@example.org/#dns-out"} {
		bad = c
		bad.DataPlane.DNS.ProxyDoH = []string{doh}
		if bad.validateTakeover() == nil {
			t.Fatalf("bad DNS upstream accepted: %s", doh)
		}
	}
	for _, cidr := range []string{"192.0.2.1/32", "192.0.2.1/24", "0.0.0.0/0", "::ffff:192.0.2.0/120", "2001:db8::/64"} {
		bad := c
		bad.Node.ClientSubnet = cidr
		if bad.validateTakeover() == nil {
			t.Errorf("unsupported client segment accepted: %s", cidr)
		}
	}
	if err := ValidateClientSubnet("192.0.2.0/31", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	c.NodeQualify.PoolMode = "manual"
	if c.validateTakeover() == nil {
		t.Fatal("manual conflict accepted")
	}
}
