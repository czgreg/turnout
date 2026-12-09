package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

// GET /api/pool/terminals/active — the console's terminal view.
//
// /api/pool/terminals answers a routing question and therefore enumerates
// ROUTING UNITS: one row per host in a small subnet, one row per suffix bucket
// above 1024 hosts. That is the right shape for "which rule matches address
// X", and the integration contract documents it.
//
// Operators do not think in units. They think in terminals: "which node is
// this laptop on", "this node died, who was on it". So this endpoint answers
// with TERMINALS — real addresses the node has evidence about — and each one's
// egress, with no bucket in sight:
//
//	pins        terminals the operator declared (always listed, even idle;
//	            they are the ones whose egress someone deliberately set)
//	neighbours  hosts in client_subnet with a resolved ARP entry (/proc/net/arp,
//	            Linux). They have talked to this node recently, whether or not
//	            that traffic was proxied.
//	connections source IPs of mihomo's live connections — terminals the gateway
//	            is proxying right now, with their active flow count.
//	recent      terminals seen proxying within terminalSeenWindow, kept by a
//	            control-plane sampler. This is what keeps an idle laptop in the
//	            list instead of vanishing the moment it closes its last tab.
//	            Point-in-time /connections alone answers "who is online", not
//	            "which terminals does this node serve" — see terminal_seen.go.
//
// Buckets still exist underneath (above 1024 hosts a terminal's key is its
// suffix), and a real address still gets the bucket's assignment. That is an
// implementation detail: perTerminalKey derives it here so the response never
// mentions it. A pinned address is unaffected — pins render as /32 rules ahead
// of the bucket rule.
type activeTerminalRow struct {
	IP      string           `json:"ip"`
	Default terminalExitView `json:"default"`
	Pools   []poolExitView   `json:"pools,omitempty"`
	// Connections is the terminal's live flow count at request time. 0 for a
	// pinned or ARP-only terminal — it exists, it just has nothing open now.
	Connections int `json:"connections"`
	// Neighbour is true when the host has a resolved ARP entry: it is on the
	// segment and spoke to this node recently.
	Neighbour bool `json:"neighbour"`
	// LastSeen is when the gateway last observed traffic from this terminal
	// (RFC3339, UTC). Set for live rows too, so "idle" is a comparison against
	// Connections rather than a missing field.
	LastSeen string `json:"last_seen,omitempty"`
}

type activeTerminalsView struct {
	Subnet string            `json:"subnet"`
	Total  int               `json:"total"`
	Pools  []string          `json:"pools"`
	Pins   []terminalPinView `json:"pins"`
	// LiveRead is false when mihomo /connections could not be read; Note then
	// says why. The list still answers — from pins and neighbours — rather
	// than failing the page.
	LiveRead bool `json:"live_read"`
	// NeighbourRead is false when the ARP table is unavailable (non-Linux, or
	// /proc not mounted in a container). Not an error by itself.
	NeighbourRead bool `json:"neighbour_read"`
	// SeenWindowSeconds is how long a terminal stays listed after its last
	// observed traffic. 0 would mean the recently-seen source is off.
	SeenWindowSeconds int                 `json:"seen_window_seconds"`
	Note              string              `json:"note,omitempty"`
	Terminals         []activeTerminalRow `json:"terminals"`
}

func (s *Server) handlePoolTerminalsActive(w http.ResponseWriter, r *http.Request) {
	subnet := s.deps.Cfg.Node.ClientSubnet
	outbounds := s.deps.Subscribe.AllOutbounds()

	classPools := make([]config.PoolConfig, 0, len(s.deps.Cfg.Pools))
	for i := range s.deps.Cfg.Pools {
		if s.deps.Cfg.Pools[i].PerTerminalEnabled() {
			classPools = append(classPools, s.deps.Cfg.Pools[i])
		}
	}

	present := make(map[string]bool, len(outbounds))
	for _, o := range outbounds {
		if t := o.Tag(); t != "" {
			present[t] = true
		}
	}

	type evidence struct {
		connections int
		neighbour   bool
		seen        time.Time
	}
	seen := make(map[string]*evidence)
	// add returns the evidence for ip, creating the row's slot on first sight.
	add := func(ip string) *evidence {
		e := seen[ip]
		if e == nil {
			e = &evidence{}
			seen[ip] = e
		}
		return e
	}

	resp := activeTerminalsView{
		Subnet:            subnet,
		Pools:             make([]string, 0, len(classPools)),
		Pins:              s.pinViews(present),
		SeenWindowSeconds: int(terminalSeenWindow / time.Second),
		Terminals:         []activeTerminalRow{},
	}
	for _, p := range classPools {
		resp.Pools = append(resp.Pools, p.Name)
	}

	// Operator-declared terminals come first so a pinned address is listed
	// even when it has no traffic right now — that pin is exactly the thing
	// someone opened this page to verify.
	for _, p := range s.deps.Cfg.TerminalPins {
		if inSubnet(p.IP, subnet) {
			add(p.IP)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if ips, err := s.activeSourceIPs(ctx); err != nil {
		resp.Note = "读取 mihomo /connections 失败：" + err.Error() + "；下面只列出 ARP 邻居与已固定的终端。"
	} else {
		resp.LiveRead = true
		now := time.Now()
		in := ips[:0]
		for _, ip := range ips {
			if inSubnet(ip, subnet) {
				add(ip).connections++
				in = append(in, ip)
			}
		}
		// A page load is itself an observation: seed the window now rather
		// than waiting for the sampler's next tick.
		s.seenTerminals.record(in, now)
	}

	if ips, err := readNeighbourIPs(neighbourTablePath, subnet); err != nil {
		if !os.IsNotExist(err) {
			resp.Note = strings.TrimSpace(resp.Note + "；读取邻居表失败：" + err.Error())
		}
	} else {
		resp.NeighbourRead = true
		for _, ip := range ips {
			add(ip).neighbour = true
		}
	}

	for ip, at := range s.seenTerminals.snapshot() {
		if inSubnet(ip, subnet) {
			add(ip).seen = at
		}
	}

	ips := make([]string, 0, len(seen))
	for ip := range seen {
		ips = append(ips, ip)
	}
	sortByIPv4(ips)

	for _, ip := range ips {
		// The bucket/host distinction never reaches the console: the key is
		// derived here, and the pin (a /32 rule) applies by IP either way.
		key := mihomo.PerTerminalKey(ip, subnet)
		e := seen[ip]
		last := e.seen
		if e.connections > 0 {
			last = time.Now()
		}
		row := activeTerminalRow{IP: ip, Connections: e.connections, Neighbour: e.neighbour}
		if !last.IsZero() {
			row.LastSeen = last.UTC().Format(time.RFC3339)
		}

		def := s.deps.Renderer.AssignmentForKey(mihomo.BackupClassDefault, key, ip, outbounds)
		row.Default = s.exitView(mihomo.BackupClassDefault, mihomo.DefaultGroupPrefix(), ip, ip, def)
		for _, p := range classPools {
			assigned := s.deps.Renderer.AssignmentForKey(p.Name, key, ip, outbounds)
			row.Pools = append(row.Pools, poolExitView{
				Pool:             p.Name,
				terminalExitView: s.exitView(p.Name, mihomo.PoolGroupPrefix(p.Name), ip, ip, assigned),
			})
		}
		resp.Terminals = append(resp.Terminals, row)
	}
	resp.Total = len(resp.Terminals)
	writeJSON(w, http.StatusOK, resp)
}

// activeSourceIPs lists the source addresses of mihomo's current connections.
// Duplicates are kept: the caller counts flows per terminal.
func (s *Server) activeSourceIPs(ctx context.Context) ([]string, error) {
	api := s.deps.Cfg.DataPlane.ClashAPI
	if api.ExternalController == "" {
		return nil, fmt.Errorf("clash_api.external_controller 未配置")
	}
	client := &http.Client{Timeout: 2 * time.Second}
	var body struct {
		Connections []struct {
			Metadata struct {
				SourceIP string `json:"sourceIP"`
			} `json:"metadata"`
		} `json:"connections"`
	}
	if err := getJSON(ctx, client, api, "/connections", &body); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(body.Connections))
	for _, c := range body.Connections {
		if ip := strings.TrimSpace(c.Metadata.SourceIP); ip != "" {
			out = append(out, ip)
		}
	}
	return out, nil
}

// neighbourTablePath is a var so tests can point at a fixture; production
// reads the kernel's table.
var neighbourTablePath = "/proc/net/arp"

// readNeighbourIPs parses the kernel's ARP table (Linux /proc/net/arp) and
// returns the resolved entries inside subnet.
//
// ARP is the one source that lists terminals even when they are not proxying
// at this instant, which is what makes the page useful for "who is on this
// segment". Flag 0x2 (ATF_COM) means the entry is complete; incomplete and
// failed entries are skipped — a stale MAC for an address that answered
// nothing is not evidence of a terminal.
func readNeighbourIPs(path, subnet string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, line := range strings.Split(string(b), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue // header
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		ip, flags, hw := f[0], f[2], f[3]
		bits, perr := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(flags), "0x"), 16, 32)
		if perr != nil || bits&0x2 == 0 {
			continue
		}
		if hw == "00:00:00:00:00:00" || !inSubnet(ip, subnet) {
			continue
		}
		out = append(out, ip)
	}
	return out, nil
}

// sortByIPv4 orders addresses numerically so the table reads like an address
// plan rather than a string sort (10.1.2.10 before 10.1.2.9).
func sortByIPv4(ips []string) {
	val := func(ip string) uint32 {
		p := net.ParseIP(ip).To4()
		if p == nil {
			return 0
		}
		return uint32(p[0])<<24 | uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
	}
	sort.Slice(ips, func(i, j int) bool { return val(ips[i]) < val(ips[j]) })
}
