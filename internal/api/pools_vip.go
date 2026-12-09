package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

// VIP classification for the node inventory pages.
//
// VIP is operator-owned metadata: it says "these airport nodes are the ones we
// pay extra for / promise to VIP users", and nothing in the data path reads
// it. That is why a write here persists to gateway.yaml but triggers no
// re-render — unlike terminal pins, there is no mihomo config to reload.
//
//	GET /api/pools/vip   current rule + which loaded nodes it matches
//	PUT /api/pools/vip   replace it; dry_run=true previews without saving
//
// Both selectors are OR-ed (see config.VIPConfig): a tag is VIP if it is in
// `nodes` or matches `node_pattern`. The pattern is recompiled per call, so an
// invalid one is rejected here rather than being saved and breaking the next
// process start — config.Load treats it as a load error.

// vipDTO is the GET response and the PUT body. The response-only fields are
// ignored on PUT.
type vipDTO struct {
	NodePattern string   `json:"node_pattern"`
	Nodes       []string `json:"nodes"`

	// DryRun previews the body against the live node tags and saves nothing.
	// Preview is server-side on purpose: Go RE2 and JavaScript's RegExp
	// disagree on real patterns (lookaround, `\d` in character classes), so a
	// browser-side preview would confidently show the wrong set.
	DryRun bool `json:"dry_run,omitempty"`

	// Matched lists the loaded node tags that are VIP under this rule.
	Matched []string `json:"matched"`
	// Unmatched lists entries of Nodes that no loaded node currently carries.
	// A typo here is invisible otherwise — the rule would just silently apply
	// to fewer nodes.
	Unmatched []string `json:"unmatched"`
}

func (s *Server) handlePoolsVIPGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.vipView(config.VIPConfig{
		NodePattern: s.deps.Cfg.VIP.NodePattern,
		Nodes:       append([]string{}, s.deps.Cfg.VIP.Nodes...),
	}))
}

// handlePoolsVIPPut replaces the VIP rule. Unlike PUT /api/whitelist this is a
// full replace by design: the body is small, the console always sends what it
// displays, and a merge would make "remove a tag from the list" impossible.
func (s *Server) handlePoolsVIPPut(w http.ResponseWriter, r *http.Request) {
	var dto vipDTO
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&dto); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}

	v := normalizeVIP(dto.NodePattern, dto.Nodes)
	if err := config.ValidateVIPConfig(v); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	view := s.vipView(v)
	if dto.DryRun {
		writeJSON(w, http.StatusOK, view)
		return
	}

	if err := s.deps.Store.Mutate(s.deps.Cfg, func(c *config.Config) error {
		c.VIP = v
		return nil
	}); err != nil {
		http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// normalizeVIP trims both selectors and drops empty list entries. Trimming is
// not cosmetic: a pattern with a trailing newline (a paste from a spreadsheet)
// still compiles but matches nothing, which is the silent failure this rule
// exists to avoid.
func normalizeVIP(pattern string, nodes []string) config.VIPConfig {
	v := config.VIPConfig{NodePattern: strings.TrimSpace(pattern)}
	seen := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		v.Nodes = append(v.Nodes, n)
	}
	return v
}

// vipView resolves a rule against the loaded node tags.
func (s *Server) vipView(v config.VIPConfig) vipDTO {
	out := vipDTO{
		NodePattern: v.NodePattern,
		Nodes:       append([]string{}, v.Nodes...),
		Matched:     []string{},
		Unmatched:   []string{},
	}
	if out.Nodes == nil {
		out.Nodes = []string{}
	}

	loaded := make(map[string]bool)
	for _, o := range s.deps.Subscribe.AllOutbounds() {
		tag := o.Tag()
		if tag == "" {
			continue
		}
		loaded[tag] = true
		if v.IsVIP(tag) {
			out.Matched = append(out.Matched, tag)
		}
	}
	for _, n := range v.Nodes {
		if !loaded[n] {
			out.Unmatched = append(out.Unmatched, n)
		}
	}
	return out
}
