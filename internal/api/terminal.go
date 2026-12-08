package api

import (
	"net/http"
	"strings"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
)

// TerminalAssignment is the response shape for GET /api/pool/terminal?ip=X.
// Surfaces which egress nodes a terminal IP currently routes through, with
// each node's probe / passive health so operators can diagnose user
// complaints without correlating multiple endpoints.
type TerminalAssignment struct {
	IP         string            `json:"ip"`
	Subnet     string            `json:"subnet"`                // configured client_subnet
	InSubnet   bool              `json:"in_subnet"`             // false → the node does not intercept this source at all (TPROXY jump is -s client_subnet)
	Primary    *terminalNodeView `json:"primary,omitempty"`     // current default egress for this terminal
	Secondary  *terminalNodeView `json:"secondary,omitempty"`   // mihomo fallback target when primary is alive=false
	ActiveNode string            `json:"active_node,omitempty"` // which one is actually carrying traffic right now ("primary" | "secondary" | "")
	GroupName  string            `json:"group_name,omitempty"`  // e.g. fb-p-1a2b3c4d5e6f — present when InSubnet
	PoolMode   string            `json:"pool_mode"`             // "manual" | "auto" | other
	// Pinned is the operator-pinned node for the default (non-AI) class, when
	// a pin is configured AND its node is present in the current render. Set
	// it back to "" (PUT /api/pool/terminal {"default": ""}) to return the
	// terminal to automatic HRW assignment.
	Pinned string `json:"pinned,omitempty"`
	Hint   string `json:"hint,omitempty"` // operator-facing diagnostic note
	// Pools lists per-class egresses for class pools configured with
	// per_terminal: true (e.g. ai-pool). The top-level Primary/Secondary
	// above describe the default "other" class.
	Pools []TerminalPoolAssignment `json:"pools,omitempty"`
}

// TerminalPoolAssignment is one class pool's egress assignment for a
// terminal. GroupName is the fb-<pool>-* fallback group.
type TerminalPoolAssignment struct {
	Pool       string            `json:"pool"`
	GroupName  string            `json:"group_name,omitempty"`
	Primary    *terminalNodeView `json:"primary,omitempty"`
	Secondary  *terminalNodeView `json:"secondary,omitempty"`
	ActiveNode string            `json:"active_node,omitempty"`
	// Pinned mirrors TerminalAssignment.Pinned for this class.
	Pinned string `json:"pinned,omitempty"`
	Hint   string `json:"hint,omitempty"`
}

// terminalNodeView is the per-node detail surfaced for primary / secondary
// of a terminal assignment. Embeds the full NodeHealth (RTT stats, probes,
// passive stats) so a single API call gives the operator everything needed
// to reason about a user's experience.
type terminalNodeView struct {
	Name   string                 `json:"name"`
	Alive  bool                   `json:"alive"`
	Health *nodescorer.NodeHealth `json:"health,omitempty"` // omitted when scorer hasn't seen this node yet
}

// handlePoolTerminal answers GET /api/pool/terminal?ip=10.1.2.42
//
// Resolves: terminal IP → pair fallback group → [primary, secondary] HRW
// assignment → each node's NodeHealth + alive bit. Decides "active_node"
// by inspecting primary's alive bit (mihomo's fallback semantics use the
// first alive member).
//
// Returns 400 when ip is missing/malformed, 503 when the scorer isn't
// running (engine != mihomo), 200 with InSubnet=false when the IP is
// outside client_subnet (still useful for the operator to see the
// client_subnet config + know that they're querying outside it).
func (s *Server) handlePoolTerminal(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))
	if ip == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "missing ?ip= query parameter",
		})
		return
	}
	if s.deps.NodeScorer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "scorer not active (requires engine=mihomo + node_qualify.enabled=true)",
		})
		return
	}
	writeJSON(w, http.StatusOK, s.terminalAssignment(ip))
}

// terminalAssignment builds the GET /api/pool/terminal body (also returned by
// PUT /api/pool/terminal, so an edit answers with the resulting state rather
// than a bare 200 the console would have to re-fetch).
func (s *Server) terminalAssignment(ip string) TerminalAssignment {
	outbounds := s.deps.Subscribe.AllOutbounds()
	assigned, inSubnet := s.deps.Renderer.AssignmentForIP(ip, outbounds)

	resp := TerminalAssignment{
		IP:       ip,
		Subnet:   s.deps.Cfg.Node.ClientSubnet,
		InSubnet: inSubnet,
		PoolMode: s.deps.Cfg.NodeQualify.PoolMode,
	}
	if !inSubnet {
		// In the bypass role the TPROXY jump is keyed on -s client_subnet, so a
		// source outside it never reaches mihomo: a diverted packet is simply
		// forwarded back out the default route. The old hint described the
		// mihomo rule fallback (MATCH,default-pool), which never gets a chance to
		// apply and sent operators looking at the wrong layer.
		resp.Hint = "ip is outside client_subnet — this node does not intercept traffic from it; packets the firewall diverts here are forwarded back out the default route untouched"
		return resp
	}
	if len(assigned) == 0 {
		resp.Hint = "routing pool is empty — no per-terminal fallback group rendered"
		return resp
	}
	// Large subnets pin per address block, not per host — the renderer
	// owns that mapping, so ask it rather than rebuilding the name. The
	// group is keyed by the (primary, secondary) pair assigned above.
	// Only report a name when per-terminal groups are actually rendered;
	// with per_terminal off, traffic goes through default-pool and the
	// name would refer to a group that does not exist.
	if s.deps.Cfg.LoadBalance.PerTerminal {
		// A pinned terminal is carried by its pin group, not by the pair group
		// its HRW assignment would have produced — report the group mihomo
		// actually matched, or the console names a group that does not exist.
		if pin := s.pinFor(mihomo.BackupClassDefault, ip); pin != "" && assigned[0] == pin {
			resp.Pinned = pin
			resp.GroupName = mihomo.PinGroupName(mihomo.BackupClassDefault, ip, pin)
		} else {
			resp.GroupName = mihomo.PerTerminalGroupName(ip, s.deps.Cfg.Node.ClientSubnet, assigned)
		}
	}

	byName := make(map[string]*nodescorer.NodeHealth)
	// The scorer runs only under mihomo + node_qualify.enabled. GET guards
	// this with a 503, but PUT /api/pool/terminal reuses this builder to
	// answer with the resulting state and must not panic on a node that has
	// no scorer.
	if s.deps.NodeScorer != nil {
		snap := s.deps.NodeScorer.GetSnapshot()
		byName = make(map[string]*nodescorer.NodeHealth, len(snap.Nodes))
		for i := range snap.Nodes {
			byName[snap.Nodes[i].Name] = &snap.Nodes[i]
		}
	}

	makeView := func(name string) *terminalNodeView {
		v := &terminalNodeView{Name: name}
		if h, ok := byName[name]; ok {
			v.Alive = h.Alive
			v.Health = h
		}
		return v
	}
	resp.Primary = makeView(assigned[0])
	if len(assigned) > 1 {
		resp.Secondary = makeView(assigned[1])
	}

	// active_node is what mihomo's fallback would currently pick: primary
	// if alive=true, else secondary. We surface this as a hint — for an
	// authoritative answer the operator can read mihomo's /connections
	// to see which proxy this terminal's live flows are actually using.
	switch {
	case resp.Primary != nil && resp.Primary.Alive:
		resp.ActiveNode = "primary"
	case resp.Secondary != nil && resp.Secondary.Alive:
		resp.ActiveNode = "secondary"
		resp.Hint = "primary is alive=false; mihomo fallback should be routing through secondary"
	default:
		resp.ActiveNode = ""
		resp.Hint = "neither primary nor secondary is alive — terminal traffic is currently failing; check emergency_promote_chain or pool_members"
	}

	// Per-class egresses: only pools that opted into per-terminal pinning.
	// An empty assignment means the scorer has not published this pool's
	// membership yet; still report the pool so the operator sees it is
	// configured.
	for i := range s.deps.Cfg.Pools {
		p := &s.deps.Cfg.Pools[i]
		if !p.PerTerminalEnabled() {
			continue
		}
		pa := TerminalPoolAssignment{Pool: p.Name}
		classAssigned, ok := s.deps.Renderer.PoolAssignmentForIP(ip, p.Name, outbounds)
		if !ok || len(classAssigned) == 0 {
			pa.Hint = "no members rendered for this class yet (scorer has not published pool membership)"
			resp.Pools = append(resp.Pools, pa)
			continue
		}
		pa.GroupName = mihomo.PoolPerTerminalGroupName(p.Name, ip, s.deps.Cfg.Node.ClientSubnet, classAssigned)
		pa.Primary = makeView(classAssigned[0])
		if len(classAssigned) > 1 {
			pa.Secondary = makeView(classAssigned[1])
		}
		if pin := s.pinFor(p.Name, ip); pin != "" && classAssigned[0] == pin {
			pa.Pinned = pin
			pa.GroupName = mihomo.PinGroupName(p.Name, ip, pin)
		}
		switch {
		case pa.Primary != nil && pa.Primary.Alive:
			pa.ActiveNode = "primary"
		case pa.Secondary != nil && pa.Secondary.Alive:
			pa.ActiveNode = "secondary"
			pa.Hint = "primary is alive=false; mihomo fallback should be routing through secondary"
		default:
			pa.Hint = "neither primary nor secondary is alive — check this pool's membership"
		}
		resp.Pools = append(resp.Pools, pa)
	}
	return resp
}
