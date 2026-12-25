package api

import (
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/observability"
	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

// handleObservabilityUser answers GET /api/observability/user?ip=&window=1h|24h.
// It aggregates the always-on local cross-border records for one terminal
// (user = terminal IP) into the user → line → target path view. Node health
// for the all-exit overview comes from /api/pools/nodes, not here.
func (s *Server) handleObservabilityUser(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ip := strings.TrimSpace(q.Get("ip"))
	if ip == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing ?ip= query parameter"})
		return
	}
	if _, err := netip.ParseAddr(ip); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ip must be an IP address"})
		return
	}
	window := strings.TrimSpace(q.Get("window"))
	if window == "" {
		window = "1h"
	}
	dur, err := observability.ParseWindow(window)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	dir := s.deps.XBorderDir
	if dir == "" && s.deps.XBorder != nil {
		dir = s.deps.XBorder.LocalDir()
	}
	now := time.Now()
	from := now.Add(-dur)
	var recs []xborder.Record
	if _, err := xborder.ReadLocal(dir, from, now, func(rec xborder.Record) {
		recs = append(recs, rec)
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "read local records: " + err.Error()})
		return
	}

	res := observability.Aggregate(observability.Input{
		IP: ip, Window: window, From: from, To: now,
		Records:    recs,
		Assignment: s.observabilityAssignment(ip),
	})
	writeJSON(w, http.StatusOK, res)
}

// observabilityAssignment maps the terminal's current routing onto the line
// list and the proxy-group → line lookup dial-error records need.
func (s *Server) observabilityAssignment(ip string) observability.Assignment {
	a := observability.Assignment{Groups: map[string]observability.GroupTarget{}}
	if s.deps.Renderer == nil || s.deps.Cfg == nil {
		return a
	}
	ta := s.terminalAssignment(ip)
	seen := map[string]bool{}
	addLine := func(name, pool, role string) {
		if name == "" {
			return
		}
		k := pool + "\x00" + name
		if seen[k] {
			return
		}
		seen[k] = true
		a.Lines = append(a.Lines, observability.LineInfo{Node: name, Pool: pool, Role: role})
	}
	addGroup := func(group, pool, node string) {
		if group == "" || node == "" {
			return
		}
		a.Groups[group] = observability.GroupTarget{Pool: pool, Node: node}
	}

	if ta.Primary != nil {
		active := ta.Primary.Name
		if ta.ActiveNode == "secondary" && ta.Secondary != nil {
			active = ta.Secondary.Name
		}
		addLine(ta.Primary.Name, "default-pool", "primary")
		if ta.Secondary != nil {
			addLine(ta.Secondary.Name, "default-pool", "secondary")
		}
		addGroup(ta.GroupName, "default-pool", active)
		addGroup("default-pool", "default-pool", active)
	}
	for _, p := range ta.Pools {
		if p.Primary == nil {
			continue
		}
		active := p.Primary.Name
		if p.ActiveNode == "secondary" && p.Secondary != nil {
			active = p.Secondary.Name
		}
		addLine(p.Primary.Name, p.Pool, "primary")
		if p.Secondary != nil {
			addLine(p.Secondary.Name, p.Pool, "secondary")
		}
		addGroup(p.GroupName, p.Pool, active)
		addGroup(p.Pool, p.Pool, active)
	}
	return a
}
