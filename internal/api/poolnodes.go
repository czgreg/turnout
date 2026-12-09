package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

// Node/terminal inventory for the console's pool pages.
//
// Three surfaces, in the order an operator uses them:
//
//	GET /api/pools/nodes      which nodes exist, which class pool each belongs
//	                          to, and which of those are VIP
//	GET /api/pool/terminals   every routing unit in client_subnet → its AI and
//	                          non-AI egress (routing view; integration contract)
//	GET /api/pool/terminals/active
//	                          the same data keyed by REAL terminals for the
//	                          console — see terminals_active.go
//	PUT /api/pool/terminal    pin one address's egress per class, persisted
//
// Everything here reads the renderer's published state rather than
// recomputing HRW: the console must show the config mihomo is actually
// running, and a second implementation would eventually disagree with it.

type poolNodeView struct {
	Name         string `json:"name"`
	Subscription string `json:"subscription"`
	Type         string `json:"type,omitempty"`
	Server       string `json:"server,omitempty"`
	VIP          bool   `json:"vip"`
	// Member is true when this node is in the class's rendered member list —
	// i.e. it is currently carrying that class's traffic. Candidates that are
	// not members are still listed so the operator can pin a terminal onto
	// them.
	Member bool `json:"member"`
	// Candidate is true when the class may draw from this node at all (the
	// set PUT /api/pool/terminal validates against). For a class pool every
	// listed node is a candidate; the "other" class lists unclaimed tags that
	// fall outside the default pool's node_pattern too, and those must not be
	// offered for pinning.
	Candidate bool                   `json:"candidate"`
	Health    *nodescorer.NodeHealth `json:"health,omitempty"`
}

// poolClassView is one traffic class: a configured pools[] entry (name set) or
// the "other" pseudo-class (name empty) holding every node no class pool
// claims.
type poolClassView struct {
	Name        string `json:"name"`
	NodePattern string `json:"node_pattern,omitempty"`
	Size        int    `json:"size,omitempty"`
	PerTerminal bool   `json:"per_terminal"`
	// MembershipPublished is false for a class pool before the scorer's first
	// round publishes its members. Every node then reports member=false; the
	// console must say "not scored yet" rather than "nothing is in the pool".
	MembershipPublished bool           `json:"membership_published"`
	MemberCount         int            `json:"member_count"`
	VIPCount            int            `json:"vip_count"`
	NormalCount         int            `json:"normal_count"`
	Nodes               []poolNodeView `json:"nodes"`
}

type vipView struct {
	NodePattern string   `json:"node_pattern,omitempty"`
	Nodes       []string `json:"nodes"`
	Count       int      `json:"count"` // resolved VIP nodes among the current candidates
}

type poolsNodesView struct {
	GeneratedAt time.Time       `json:"generated_at"`
	Subnet      string          `json:"subnet"`
	NodeCount   int             `json:"node_count"`
	VIP         vipView         `json:"vip"`
	Pools       []poolClassView `json:"pools"`
	Other       poolClassView   `json:"other"`
}

// handlePoolNodes answers GET /api/pools/nodes: the node inventory split by
// class, with VIP classification and per-node health.
func (s *Server) handlePoolNodes(w http.ResponseWriter, r *http.Request) {
	outbounds := s.deps.Subscribe.AllOutbounds()

	byName := map[string]*nodescorer.NodeHealth{}
	if s.deps.NodeScorer != nil {
		snap := s.deps.NodeScorer.GetSnapshot()
		for i := range snap.Nodes {
			byName[snap.Nodes[i].Name] = &snap.Nodes[i]
		}
	}

	type nodeMeta struct {
		typ, server string
	}
	meta := make(map[string]nodeMeta, len(outbounds))
	tags := make([]string, 0, len(outbounds))
	for _, o := range outbounds {
		tag := o.Tag()
		if tag == "" {
			continue
		}
		srv, _ := o["server"].(string)
		meta[tag] = nodeMeta{typ: o.Type(), server: srv}
		tags = append(tags, tag)
	}
	sort.Strings(tags)

	vipCfg := s.deps.Cfg.VIP
	claimed := make(map[string]bool, len(tags))
	vip := vipView{NodePattern: vipCfg.NodePattern, Nodes: append([]string{}, vipCfg.Nodes...)}

	makeView := func(tag string, member, candidate bool) poolNodeView {
		v := poolNodeView{
			Name:         tag,
			Subscription: mihomo.SubscriptionOf(tag),
			VIP:          vipCfg.IsVIP(tag),
			Member:       member,
			Candidate:    candidate,
			Health:       byName[tag],
		}
		if m := meta[tag]; m.typ != "" || m.server != "" {
			v.Type, v.Server = m.typ, m.server
		}
		if v.VIP {
			vip.Count++
		}
		return v
	}

	pools := make([]poolClassView, 0, len(s.deps.Cfg.Pools))
	for i := range s.deps.Cfg.Pools {
		p := &s.deps.Cfg.Pools[i]
		cand := s.deps.Renderer.ClassCandidates(p.Name, outbounds)
		members := s.deps.Renderer.ClassMembers(p.Name, outbounds)
		inMember := make(map[string]bool, len(members))
		for _, m := range members {
			inMember[m] = true
		}
		view := poolClassView{
			Name:                p.Name,
			NodePattern:         p.NodePattern,
			Size:                p.Size,
			PerTerminal:         p.PerTerminalEnabled(),
			MembershipPublished: len(members) > 0,
			MemberCount:         len(members),
			Nodes:               make([]poolNodeView, 0, len(cand)),
		}
		for _, tag := range cand {
			claimed[tag] = true
			nv := makeView(tag, inMember[tag], true)
			if nv.VIP {
				view.VIPCount++
			} else {
				view.NormalCount++
			}
			// VIP declaration counts once per node, not once per class:
			// a US node that is both an AI candidate and a default-pool
			// member must not be counted twice in the summary.
			view.Nodes = append(view.Nodes, nv)
		}
		pools = append(pools, view)
	}

	// The "other" class: everything no class pool claims. Membership means
	// "in the default (non-AI) routing set", which is what actually carries
	// the other traffic class.
	otherMembers := make(map[string]bool)
	for _, m := range s.deps.Renderer.ClassMembers(mihomo.BackupClassDefault, outbounds) {
		otherMembers[m] = true
	}
	// Candidates are what PUT /api/pool/terminal validates against. The other
	// list is deliberately wider (every unclaimed tag) so the inventory is
	// complete, but only default-pool candidates may be pinned.
	otherCandidates := make(map[string]bool)
	for _, c := range s.deps.Renderer.ClassCandidates(mihomo.BackupClassDefault, outbounds) {
		otherCandidates[c] = true
	}
	other := poolClassView{
		Name:                "",
		PerTerminal:         s.deps.Cfg.LoadBalance.PerTerminal,
		MembershipPublished: len(otherMembers) > 0,
		MemberCount:         len(otherMembers),
		Nodes:               []poolNodeView{},
	}
	// Reset the VIP tally: makeView counted per candidate across pools, and
	// the summary must be a set count over every rendered node.
	vip.Count = 0
	seenVIP := map[string]bool{}
	for _, pv := range pools {
		for _, n := range pv.Nodes {
			if n.VIP && !seenVIP[n.Name] {
				seenVIP[n.Name] = true
				vip.Count++
			}
		}
	}
	for _, tag := range tags {
		if claimed[tag] {
			continue
		}
		nv := makeView(tag, otherMembers[tag], otherCandidates[tag])
		if nv.VIP && !seenVIP[tag] {
			seenVIP[tag] = true
			vip.Count++
		}
		if nv.VIP {
			other.VIPCount++
		} else {
			other.NormalCount++
		}
		other.Nodes = append(other.Nodes, nv)
	}

	resp := poolsNodesView{
		GeneratedAt: time.Now(),
		Subnet:      s.deps.Cfg.Node.ClientSubnet,
		NodeCount:   len(tags),
		VIP:         vip,
		Pools:       pools,
		Other:       other,
	}
	if resp.VIP.Nodes == nil {
		resp.VIP.Nodes = []string{}
	}
	writeJSON(w, http.StatusOK, resp)
}

// terminalExitView is one class's egress for one routing unit.
type terminalExitView struct {
	Primary   string `json:"primary,omitempty"`
	Secondary string `json:"secondary,omitempty"`
	GroupName string `json:"group_name,omitempty"`
	// Pinned is the operator-pinned node when the pin is currently rendered.
	// It always equals Primary when set — surfaced separately so the console
	// can mark the row without comparing against a list of pins.
	Pinned string `json:"pinned,omitempty"`
}

type terminalRow struct {
	IP      string           `json:"ip"`
	Match   string           `json:"match"`
	Bucket  bool             `json:"bucket"`
	Default terminalExitView `json:"default"`
	Pools   []poolExitView   `json:"pools,omitempty"`
}

type poolExitView struct {
	Pool string `json:"pool"`
	terminalExitView
}

type terminalPinView struct {
	IP    string `json:"ip"`
	Class string `json:"class"`
	Node  string `json:"node"`
	// Applied is false when the pinned node is not in the current node set
	// (subscription removed/renamed). The pin stays in gateway.yaml — the
	// console shows it as inactive rather than silently dropping it.
	Applied bool `json:"applied"`
}

type terminalsView struct {
	Subnet     string            `json:"subnet"`
	BucketMode bool              `json:"bucket_mode"`
	Total      int               `json:"total"`
	Pools      []string          `json:"pools"`
	Pins       []terminalPinView `json:"pins"`
	Terminals  []terminalRow     `json:"terminals"`
}

// handlePoolTerminals answers GET /api/pool/terminals: every routing unit in
// client_subnet with its default-class and per-class egresses.
//
// Enumeration rather than query: "which node is this employee on" is one
// question, but "who is on the node that just died" needs the inverse, and
// that is what an incident actually asks. A /24 returns 254 rows; a subnet
// large enough to switch to suffix mode returns 1024 bucket rows, each
// labelled as a bucket so nobody mistakes 0.0.1.126 for a real address.
func (s *Server) handlePoolTerminals(w http.ResponseWriter, r *http.Request) {
	outbounds := s.deps.Subscribe.AllOutbounds()
	subnet := s.deps.Cfg.Node.ClientSubnet
	units := mihomo.TerminalUnits(subnet)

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

	resp := terminalsView{
		Subnet:     subnet,
		BucketMode: len(units) > 0 && units[0].Bucket,
		Total:      len(units),
		Pools:      make([]string, 0, len(classPools)),
		Pins:       s.pinViews(present),
		Terminals:  make([]terminalRow, 0, len(units)),
	}
	for _, p := range classPools {
		resp.Pools = append(resp.Pools, p.Name)
	}

	for _, u := range units {
		// A pin is per address; a bucket unit spans 1024 addresses and has no
		// single owner, so bucket rows never carry a pin. The pinned IP still
		// gets its own /32 rule ahead of the bucket rule in the rendered
		// config, which is why the pins list is returned separately.
		pinIP := ""
		if !u.Bucket {
			pinIP = u.IP
		}
		row := terminalRow{IP: u.IP, Match: u.Match, Bucket: u.Bucket}

		def := s.deps.Renderer.AssignmentForKey(mihomo.BackupClassDefault, u.Key, pinIP, outbounds)
		row.Default = s.exitView(mihomo.BackupClassDefault, mihomo.DefaultGroupPrefix(), u.IP, pinIP, def)

		for _, p := range classPools {
			assigned := s.deps.Renderer.AssignmentForKey(p.Name, u.Key, pinIP, outbounds)
			row.Pools = append(row.Pools, poolExitView{
				Pool:             p.Name,
				terminalExitView: s.exitView(p.Name, mihomo.PoolGroupPrefix(p.Name), u.IP, pinIP, assigned),
			})
		}
		resp.Terminals = append(resp.Terminals, row)
	}
	writeJSON(w, http.StatusOK, resp)
}

// exitView builds one class's egress view for a routing unit. class "" is the
// default class. pinIP is "" for bucket units.
func (s *Server) exitView(class, groupPrefix, unitIP, pinIP string, assigned []string) terminalExitView {
	v := terminalExitView{}
	if len(assigned) > 0 {
		v.Primary = assigned[0]
	}
	if len(assigned) > 1 {
		v.Secondary = assigned[1]
	}
	if pinIP != "" {
		if pin := s.pinFor(class, pinIP); pin != "" {
			// AssignmentForKey only applies a pin whose node is present, so
			// reaching here with assigned[0]==pin means it is rendering.
			if v.Primary == pin {
				v.Pinned = pin
			}
		}
	}
	switch {
	case v.Pinned != "":
		v.GroupName = mihomo.PinGroupName(class, pinIP, v.Pinned)
	default:
		v.GroupName = mihomo.PairGroupName(groupPrefix, assigned)
	}
	return v
}

// pinViews lists every configured pin with whether the renderer currently
// applies it.
func (s *Server) pinViews(present map[string]bool) []terminalPinView {
	out := make([]terminalPinView, 0, len(s.deps.Cfg.TerminalPins))
	for _, p := range s.deps.Cfg.TerminalPins {
		out = append(out, terminalPinView{IP: p.IP, Class: p.Class, Node: p.Node, Applied: present[p.Node]})
	}
	return out
}

// pinFor returns the configured pin node for (class, ip), or "".
func (s *Server) pinFor(class, ip string) string {
	for _, p := range s.deps.Cfg.TerminalPins {
		if p.Class == class && p.IP == ip {
			return p.Node
		}
	}
	return ""
}

// terminalPutDTO is the PUT /api/pool/terminal body. Both fields are
// optional and independently merged:
//
//	{"default": "hutao/香港_BGP_A"}          set the non-AI exit
//	{"default": ""}                          clear the non-AI pin (back to HRW)
//	{"pools": {"ai-pool": "hutao/美国_BGP_E"}} set the AI exit
//
// A class absent from the body keeps its current pin. That asymmetry with
// PUT /api/whitelist (full replace) is deliberate: a full replace here would
// let one console form silently drop the other class's pin, and the operator
// who just moved a VIP user off a bad US node would watch it revert.
type terminalPutDTO struct {
	Default *string           `json:"default"`
	Pools   map[string]string `json:"pools"`
}

// handlePoolTerminalPut answers PUT /api/pool/terminal?ip=X: pin or unpin one
// terminal's egress per class, persist it, and hot-reload mihomo.
func (s *Server) handlePoolTerminalPut(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("ip"))
	if raw == "" {
		http.Error(w, "missing ?ip= query parameter", http.StatusBadRequest)
		return
	}
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil {
		http.Error(w, fmt.Sprintf("ip %q is not an IPv4 address", raw), http.StatusBadRequest)
		return
	}
	if !inSubnet(raw, s.deps.Cfg.Node.ClientSubnet) {
		http.Error(w, fmt.Sprintf("ip %s is outside client_subnet %s — this node does not intercept traffic from it, so a pin would have no effect",
			raw, s.deps.Cfg.Node.ClientSubnet), http.StatusBadRequest)
		return
	}

	var dto terminalPutDTO
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if dto.Default == nil && len(dto.Pools) == 0 {
		http.Error(w, "body must set at least one of default / pools", http.StatusBadRequest)
		return
	}

	outbounds := s.deps.Subscribe.AllOutbounds()
	if len(outbounds) == 0 {
		http.Error(w, "no nodes are loaded yet — refresh subscriptions before pinning an egress", http.StatusConflict)
		return
	}

	// Validate against the class's candidate set, not the whole node list:
	// pinning an AI terminal onto a node that is not an AI candidate is
	// almost always a UI bug, and it silently defeats the class split the
	// pools exist for.
	if dto.Default != nil {
		if err := s.validatePinNode(*dto.Default, mihomo.BackupClassDefault, outbounds); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	poolNames := make(map[string]bool, len(s.deps.Cfg.Pools))
	for _, p := range s.deps.Cfg.Pools {
		poolNames[p.Name] = true
	}
	for class, node := range dto.Pools {
		if !poolNames[class] {
			http.Error(w, fmt.Sprintf("class %q is not a configured pool", class), http.StatusBadRequest)
			return
		}
		if err := s.validatePinNode(node, class, outbounds); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// Build the new pin list before Mutate so a validation error above never
	// leaves cfg half-edited.
	next := mergeTerminalPins(s.deps.Cfg.TerminalPins, raw, dto)

	if err := s.deps.Store.Mutate(s.deps.Cfg, func(c *config.Config) error {
		c.TerminalPins = next
		return nil
	}); err != nil {
		http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Re-seat the renderer before rendering: it holds its own copy, so
	// without this the reload would publish the previous pin set and the API
	// would report a pin the data plane is not using.
	s.deps.Renderer.SetTerminalPins(next)
	if err := s.rerenderAndReload(withoutCancel(r)); err != nil {
		http.Error(w, "reload: "+err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, s.terminalAssignment(raw))
}

// mergeTerminalPins applies one PUT body to the pin list: every class the
// body names for this IP is replaced (an empty node clears it), classes it
// does not name keep their pin, and other IPs are untouched. Sorted by
// (ip, class) so the persisted yaml diffs cleanly.
func mergeTerminalPins(current []config.TerminalPin, ip string, dto terminalPutDTO) []config.TerminalPin {
	drop := make(map[string]bool, len(dto.Pools)+1)
	if dto.Default != nil {
		drop[mihomo.BackupClassDefault] = true
	}
	for class := range dto.Pools {
		drop[class] = true
	}
	next := make([]config.TerminalPin, 0, len(current)+len(dto.Pools)+1)
	for _, p := range current {
		if p.IP == ip && drop[p.Class] {
			continue
		}
		next = append(next, p)
	}
	if dto.Default != nil && *dto.Default != "" {
		next = append(next, config.TerminalPin{IP: ip, Class: mihomo.BackupClassDefault, Node: *dto.Default})
	}
	for class, node := range dto.Pools {
		if node != "" {
			next = append(next, config.TerminalPin{IP: ip, Class: class, Node: node})
		}
	}
	sort.Slice(next, func(i, j int) bool {
		if next[i].IP != next[j].IP {
			return next[i].IP < next[j].IP
		}
		return next[i].Class < next[j].Class
	})
	return next
}

// validatePinNode rejects a node that does not exist or is not a candidate of
// the class. An empty node means "clear the pin" and is always allowed.
func (s *Server) validatePinNode(node, class string, outbounds []subscribe.Outbound) error {
	if node == "" {
		return nil
	}
	if !s.deps.Renderer.HasTag(node, outbounds) {
		return fmt.Errorf("node %q is not currently loaded (check the tag against GET /api/pools/nodes)", node)
	}
	for _, cand := range s.deps.Renderer.ClassCandidates(class, outbounds) {
		if cand == node {
			return nil
		}
	}
	label := class
	if label == "" {
		label = "the default (non-AI) class"
	} else {
		label = "class " + class
	}
	return fmt.Errorf("node %q is not a candidate of %s — pick one from GET /api/pools/nodes", node, label)
}

// inSubnet reports whether ip falls inside cidr. A malformed or empty cidr
// answers false: an unconfigured node intercepts nothing, so no pin applies.
func inSubnet(ip, cidr string) bool {
	if cidr == "" {
		return false
	}
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	parsed := net.ParseIP(ip)
	return parsed != nil && ipnet.Contains(parsed)
}

// withoutCancel detaches the reload from the request context: the pin is
// already persisted, so a client disconnect must not leave mihomo routing by
// the previous assignment. Same reasoning as PUT /api/ad-block.
func withoutCancel(r *http.Request) context.Context {
	return context.WithoutCancel(r.Context())
}
