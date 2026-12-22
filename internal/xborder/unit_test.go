package xborder

import (
	"testing"
	"time"
)

func TestUnitAuditAttribution(t *testing.T) {
	unit := "ta-u-1234567890abcdef"
	c := NewCollector(Options{Pools: []string{"work"}, UnitPool: func(u string) string {
		if u == unit {
			return "work"
		}
		return ""
	}})
	now := time.Now()
	ac := &apiConn{Chains: []string{"relay/edge", "fb-work-p-abcdefgh", unit}}
	if got := c.newTracked(ac, now).rec.Route.Pool; got != "work" {
		t.Fatal(got)
	}
	for _, line := range []string{"[TCP] 192.0.2.5:3333 --> example.org:443 match Match using " + unit + "[relay/edge]", "[TCP] dial " + unit + " 192.0.2.5:3333 --> example.org:443 error: timeout"} {
		l, ok := parseLogLine(line)
		if !ok {
			t.Fatal(line)
		}
		r := c.logOnlyRecord(l, now)
		if l.dialErr {
			r = c.dialErrorRecord(l, now)
		}
		if r.Route.Pool != "work" || r.Route.Group != unit {
			t.Fatal(r.Route)
		}
	}
	ac.Chains[1] = "fb-p-abcdefgh"
	if got := c.newTracked(ac, now).rec.Route.Pool; got != "" {
		t.Fatal("contradictory chain", got)
	}
	if got := c.routePool("ta-u-unknown", nil); got != "" {
		t.Fatal("invented default", got)
	}
}
