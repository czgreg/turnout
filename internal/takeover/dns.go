package takeover

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

// RFC 8484, ID zero, A example.com. Never replay a client's query.
var dnsQuestion = []byte("\x00\x00\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01")

func validAnswer(b []byte) bool {
	if len(b) < len(dnsQuestion)+16 || b[0] != 0 || b[1] != 0 || b[2]&0x82 != 0x80 || b[3]&15 != 0 || binary.BigEndian.Uint16(b[4:]) != 1 || binary.BigEndian.Uint16(b[6:]) == 0 || !bytes.Equal(b[12:len(dnsQuestion)], dnsQuestion[12:]) {
		return false
	}
	answer := b[len(dnsQuestion):]
	// The owner must be the question name (literal or a pointer to offset 12).
	name := dnsQuestion[12 : len(dnsQuestion)-4]
	switch {
	case bytes.HasPrefix(answer, []byte{0xc0, 12}):
		b = answer[2:]
	case bytes.HasPrefix(answer, name):
		b = answer[len(name):]
	default:
		return false
	}
	return len(b) >= 14 && binary.BigEndian.Uint16(b) == 1 && binary.BigEndian.Uint16(b[2:]) == 1 && binary.BigEndian.Uint16(b[8:]) == 4
}
func (e *clash) doh(ctx context.Context, node, endpoint string) bool {
	if e.selectMember(ctx, mihomo.DNSProbe, node) != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(dnsQuestion))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	client := &http.Client{Transport: transport(mihomo.DNSPort), Timeout: 3 * time.Second, CheckRedirect: noRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || kind != "application/dns-message" {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if err != nil || !validAnswer(b) {
		return false
	}
	p, err := e.read(ctx, mihomo.DNSProbe)
	return err == nil && p.Now == node
}

type dnsHealth struct {
	generation, standby string
	cursor              int
	upstream            map[string]int
	checked             time.Time
}

func (c *Controller) checkDNS(ctx context.Context, t *mihomo.Topology) error {
	nodes := t.Members[""]
	if len(t.DoH) == 0 || len(nodes) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	d := &c.dns
	if d.generation != t.Generation {
		*d = dnsHealth{generation: t.Generation}
	}
	if d.upstream == nil {
		d.upstream = map[string]int{}
	}
	p, err := c.engine.read(ctx, mihomo.DNSSelector)
	if err != nil {
		return err
	}
	// Each (exit, upstream) has a cursor. A partial window resumes at the
	// untried upstream; it never restarts at the slowest resolver indefinitely.
	works := func(node string, window time.Duration) bool {
		if !slices.Contains(nodes, node) {
			return false
		}
		check, stop := context.WithTimeout(ctx, window)
		defer stop()
		for range t.DoH {
			deadline, _ := check.Deadline()
			if time.Until(deadline) < 3100*time.Millisecond {
				break
			}
			i := d.upstream[node] % len(t.DoH)
			d.upstream[node] = (i + 1) % len(t.DoH)
			if c.engine.doh(check, node, t.DoH[i]) && check.Err() == nil {
				d.upstream[node] = i
				c.recordProof(t.Generation)
				return true
			}
		}
		return false
	}
	const window = 6500 * time.Millisecond
	current := p.Now
	if !works(current, window) {
		old := d.standby
		d.standby = ""
		next := ""
		if old != current && works(old, 3300*time.Millisecond) {
			next = old
		}
		for i := 0; next == "" && i < len(nodes); i++ {
			deadline, _ := ctx.Deadline()
			if time.Until(deadline) < 3200*time.Millisecond {
				break
			}
			n := nodes[d.cursor%len(nodes)]
			d.cursor++
			if n != current && n != old && works(n, 3300*time.Millisecond) {
				next = n
			}
		}
		if next == "" {
			return errors.Join(errors.New("no verified DoH path"), ctx.Err())
		}
		if _, err = c.engine.read(ctx, t.Generation); err != nil {
			return err
		}
		if err = c.engine.selectMember(ctx, mihomo.DNSSelector, next); err != nil {
			return err
		}
		current = next
		c.event("dns_switch", "dns-out", "verified DoH exit: "+current, false)
	}
	c.statusMu.Lock()
	c.status.DNSNode = current
	c.statusMu.Unlock()
	if !c.publishing.Load() && len(nodes) > 1 && (d.standby == "" || c.now().Sub(d.checked) > time.Minute) {
		for range nodes {
			n := nodes[d.cursor%len(nodes)]
			d.cursor++
			if n == current {
				continue
			}
			if works(n, window) {
				d.standby = n
				d.checked = c.now()
			} else if d.standby == n {
				d.standby = ""
			}
			break
		}
	}
	return nil
}
func (c *Controller) runDNS(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		c.dnsMu.Lock()
		if v := c.view.Load(); v != nil && !c.publishing.Load() && c.policyMatches(v.plan, v.sourcePolicy) {
			if _, err := c.engine.read(ctx, v.plan.Generation); err == nil {
				if err = c.checkDNS(ctx, v.plan); err != nil && ctx.Err() == nil {
					c.event("dns_unavailable", "dns-out", err.Error(), false)
				}
			}
		}
		c.dnsMu.Unlock()
	}
}
