package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/configstore"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

// poolFakeRenderer is a fully in-memory Renderer: no blocking Write, no
// network. It answers the three reads the pool handlers use and records what
// PUT re-seated on it.
type poolFakeRenderer struct {
	members    map[string][]string // class -> rendered members
	candidates map[string][]string // class -> pin candidates
	present    []string            // tags "loaded"
	seatedPins []config.TerminalPin
	writes     int
}

func (f *poolFakeRenderer) Path() string { return "/tmp/pool-test.yaml" }
func (f *poolFakeRenderer) Write(_ []subscribe.Outbound) ([]byte, error) {
	f.writes++
	return []byte("rendered"), nil
}
func (f *poolFakeRenderer) RenderOnly(_ []subscribe.Outbound) ([]byte, error) {
	return []byte("rendered"), nil
}
func (f *poolFakeRenderer) SetSubscriptions(_ []config.SubscriptionEntry)   {}
func (f *poolFakeRenderer) SetWhitelist(_ string, _ config.WhitelistConfig) {}
func (f *poolFakeRenderer) SetFakeIPSkip(_ []string)                        {}
func (f *poolFakeRenderer) SetAdBlock(_ bool)                               {}
func (f *poolFakeRenderer) SetAdultBlock(_ bool, _ []string)                {}
func (f *poolFakeRenderer) SetNode(_ config.NodeConfig)                     {}

func (f *poolFakeRenderer) AssignmentForIP(ip string, _ []subscribe.Outbound) ([]string, bool) {
	return []string{"asia1", "asia2"}, true
}
func (f *poolFakeRenderer) PoolAssignmentForIP(_ string, pool string, _ []subscribe.Outbound) ([]string, bool) {
	return f.members[pool], len(f.members[pool]) > 0
}
func (f *poolFakeRenderer) ClassMembers(class string, _ []subscribe.Outbound) []string {
	return f.members[class]
}
func (f *poolFakeRenderer) ClassCandidates(class string, _ []subscribe.Outbound) []string {
	return f.candidates[class]
}
func (f *poolFakeRenderer) AssignmentForKey(class, key, ip string, _ []subscribe.Outbound) []string {
	return []string{f.members[class][0], f.members[class][1]}
}
func (f *poolFakeRenderer) SetTerminalPins(pins []config.TerminalPin) {
	f.seatedPins = append([]config.TerminalPin(nil), pins...)
}
func (f *poolFakeRenderer) HasTag(tag string, _ []subscribe.Outbound) bool {
	for _, t := range f.present {
		if t == tag {
			return true
		}
	}
	return false
}

func TestInSubnet(t *testing.T) {
	cases := []struct {
		ip, cidr string
		want     bool
	}{
		{"10.1.2.42", "10.1.2.0/24", true},
		{"10.1.2.0", "10.1.2.0/24", true},
		{"10.1.2.255", "10.1.2.0/24", true},
		{"10.1.3.1", "10.1.2.0/24", false},
		{"192.168.1.1", "10.1.2.0/24", false},
		{"10.1.2.42", "", false}, // unconfigured node intercepts nothing
		{"10.1.2.42", "not-a-cidr", false},
		{"", "10.1.2.0/24", false},
		{"garbage", "10.1.2.0/24", false},
	}
	for _, c := range cases {
		if got := inSubnet(c.ip, c.cidr); got != c.want {
			t.Errorf("inSubnet(%q, %q) = %v, want %v", c.ip, c.cidr, got, c.want)
		}
	}
}

func TestMergeTerminalPins(t *testing.T) {
	str := func(s string) *string { return &s }
	current := []config.TerminalPin{
		{IP: "10.1.2.42", Class: "", Node: "test/asia1"},
		{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
		{IP: "10.1.2.43", Class: "", Node: "asia2"},
	}

	t.Run("set default only keeps class pin", func(t *testing.T) {
		got := mergeTerminalPins(current, "10.1.2.42", terminalPutDTO{Default: str("asia9")})
		want := []config.TerminalPin{
			{IP: "10.1.2.42", Class: "", Node: "asia9"},
			{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
			{IP: "10.1.2.43", Class: "", Node: "asia2"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("empty string clears", func(t *testing.T) {
		got := mergeTerminalPins(current, "10.1.2.42", terminalPutDTO{Default: str("")})
		want := []config.TerminalPin{
			{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
			{IP: "10.1.2.43", Class: "", Node: "asia2"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("pools map merges per class", func(t *testing.T) {
		got := mergeTerminalPins(current, "10.1.2.42", terminalPutDTO{Pools: map[string]string{"ai-pool": "us9"}})
		want := []config.TerminalPin{
			{IP: "10.1.2.42", Class: "", Node: "test/asia1"},
			{IP: "10.1.2.42", Class: "ai-pool", Node: "us9"},
			{IP: "10.1.2.43", Class: "", Node: "asia2"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("other ips untouched and sorted", func(t *testing.T) {
		got := mergeTerminalPins(current, "10.1.2.10", terminalPutDTO{Default: str("asia0")})
		want := []config.TerminalPin{
			{IP: "10.1.2.10", Class: "", Node: "asia0"},
			{IP: "10.1.2.42", Class: "", Node: "test/asia1"},
			{IP: "10.1.2.42", Class: "ai-pool", Node: "us1"},
			{IP: "10.1.2.43", Class: "", Node: "asia2"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("nil body is a no-op", func(t *testing.T) {
		got := mergeTerminalPins(current, "10.1.2.42", terminalPutDTO{})
		if !reflect.DeepEqual(got, current) {
			t.Errorf("got %+v, want the list unchanged", got)
		}
	})
}

// seededSubscriptions serves a Clash subscription with the given node names
// and returns a manager whose AllOutbounds() lists them (tags are prefixed
// "<name>/" by the parser, matching production).
func seededSubscriptions(t *testing.T, names ...string) *subscribe.Manager {
	t.Helper()
	var b strings.Builder
	b.WriteString("proxies:\n")
	for _, n := range names {
		b.WriteString("  - {name: " + n + ", type: trojan, server: 127.0.0.1, port: 443, password: x, skip-cert-verify: true}\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(srv.Close)

	m := subscribe.NewManagerWithFetch([]config.SubscriptionEntry{{
		Name: "test", URL: srv.URL, Format: "clash", Enabled: true,
	}}, 2*time.Second, "test-ua")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	if got := len(m.AllOutbounds()); got != len(names) {
		t.Fatalf("seeded %d outbounds, want %d", got, len(names))
	}
	return m
}

func poolTestServer(t *testing.T) (*Server, *poolFakeRenderer, *dataplane.Controller) {
	t.Helper()
	var reloads int
	clash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/configs" {
			reloads++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(clash.Close)

	const (
		asia1 = "test/asia1"
		asia2 = "test/asia2"
		asia3 = "test/asia3"
		us1   = "test/us1"
		us2   = "test/us2"
		us3   = "test/us3"
	)
	rend := &poolFakeRenderer{
		members: map[string][]string{
			"":        {asia1, asia2},
			"ai-pool": {us1, us2},
		},
		candidates: map[string][]string{
			"":        {asia1, asia2, asia3},
			"ai-pool": {us1, us2, us3},
		},
		present: []string{asia1, asia2, asia3, us1, us2, us3},
	}
	cfg := &config.Config{
		Node:  config.NodeConfig{ClientSubnet: "10.1.2.0/24"},
		Pools: []config.PoolConfig{{Name: "ai-pool", PerTerminal: poolBoolAPI(true)}},
	}
	s := &Server{deps: Deps{
		Cfg:        cfg,
		Subscribe:  seededSubscriptions(t, "asia1", "asia2", "asia3", "us1", "us2", "us3"),
		Renderer:   rend,
		Controller: dataplane.NewController(config.ClashAPIConfig{ExternalController: clash.Listener.Addr().String()}),
		Store:      configstore.New(filepath.Join(t.TempDir(), "gateway.yaml")),
	}}
	// NewServer always seeds this; a directly constructed test server must too,
	// or the "recently seen" path silently no-ops.
	s.seenTerminals = newTerminalSeen(terminalSeenWindow)
	return s, rend, s.deps.Controller
}

func TestHandlePoolTerminals(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.TerminalPins = []config.TerminalPin{{IP: "10.1.2.42", Class: "", Node: "test/asia1"}}

	rec := httptest.NewRecorder()
	s.handlePoolTerminals(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got terminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Subnet != "10.1.2.0/24" || got.BucketMode {
		t.Errorf("subnet/bucket_mode = %q/%v", got.Subnet, got.BucketMode)
	}
	if got.Total != 254 || len(got.Terminals) != 254 {
		t.Errorf("total/rows = %d/%d, want 254 — a /24 has 254 usable hosts", got.Total, len(got.Terminals))
	}
	if !reflect.DeepEqual(got.Pools, []string{"ai-pool"}) {
		t.Errorf("pools = %v, want [ai-pool] (the per_terminal class)", got.Pools)
	}
	if len(got.Pins) != 1 || got.Pins[0].Node != "test/asia1" || !got.Pins[0].Applied {
		t.Errorf("pins = %+v", got.Pins)
	}
	row := got.Terminals[0]
	if row.Default.Primary != "test/asia1" || row.Default.Secondary != "test/asia2" {
		t.Errorf("default exit = %+v", row.Default)
	}
	if len(row.Pools) != 1 || row.Pools[0].Pool != "ai-pool" || row.Pools[0].Primary != "test/us1" {
		t.Errorf("pool exit = %+v", row.Pools)
	}
	if !strings.HasPrefix(row.Default.GroupName, "fb-p-") {
		t.Errorf("group_name = %q, want fb-p-<pair>", row.Default.GroupName)
	}
}

// A subnet too large for per-host rules renders suffix buckets. The list must
// say so — a bucket "ip" is a suffix, not an address, and pinning it must not
// be offered.
func TestHandlePoolTerminals_BucketMode(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.Node.ClientSubnet = "192.168.0.0/16"

	rec := httptest.NewRecorder()
	s.handlePoolTerminals(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got terminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.BucketMode {
		t.Fatal("bucket_mode = false, want true for a /16")
	}
	if got.Total != 1024 || len(got.Terminals) != 1024 {
		t.Errorf("total/rows = %d/%d, want 1024 buckets", got.Total, len(got.Terminals))
	}
	row := got.Terminals[0]
	if !row.Bucket || row.Match != "0.0.0.0/10" || row.IP != "0.0.0.0" {
		t.Errorf("first row = %+v, want a suffix bucket 0.0.0.0/10", row)
	}
	if row.Default.Primary == "" {
		t.Error("bucket row has no default egress")
	}
}

// A pin whose node is no longer loaded stays in the pins list, marked
// unapplied — the operator needs to see it to fix it, and the renderer will
// not emit it.
func TestHandlePoolTerminals_StalePinMarkedUnapplied(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.TerminalPins = []config.TerminalPin{{IP: "10.1.2.42", Class: "", Node: "gone"}}

	rec := httptest.NewRecorder()
	s.handlePoolTerminals(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals", nil))
	var got terminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Pins) != 1 || got.Pins[0].Applied {
		t.Errorf("pins = %+v, want one unapplied pin", got.Pins)
	}
}

func TestHandlePoolTerminalPut_Rejects(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		body   string
		status int
		want   string
	}{
		{"missing ip", "", `{}`, http.StatusBadRequest, "missing"},
		{"bad ip", "?ip=10.1.2", `{}`, http.StatusBadRequest, "not an IPv4"},
		{"ipv6", "?ip=2001:db8::1", `{}`, http.StatusBadRequest, "not an IPv4"},
		{"outside subnet", "?ip=10.9.9.9", `{}`, http.StatusBadRequest, "outside client_subnet"},
		{"bad json", "?ip=10.1.2.42", `{`, http.StatusBadRequest, "invalid json"},
		{"empty body", "?ip=10.1.2.42", `{}`, http.StatusBadRequest, "at least one"},
		{"unknown node", "?ip=10.1.2.42", `{"default":"nope"}`, http.StatusBadRequest, "not currently loaded"},
		{"not a candidate", "?ip=10.1.2.42", `{"pools":{"ai-pool":"test/asia1"}}`, http.StatusBadRequest, "not a candidate"},
		{"unknown class", "?ip=10.1.2.42", `{"pools":{"nope":"test/us1"}}`, http.StatusBadRequest, "not a configured pool"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, rend, _ := poolTestServer(t)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/api/pool/terminal"+c.query, strings.NewReader(c.body))
			s.handlePoolTerminalPut(rec, req)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, c.status, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.want) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), c.want)
			}
			if rend.writes != 0 {
				t.Errorf("a rejected PUT re-rendered %d times", rend.writes)
			}
			if len(s.deps.Cfg.TerminalPins) != 0 {
				t.Errorf("a rejected PUT changed the pins: %+v", s.deps.Cfg.TerminalPins)
			}
		})
	}
}

// TestHandlePoolTerminalPut_SetsAndPersists covers the happy path end to end:
// both classes in one body, the pins merge into cfg, are re-seated on the
// renderer, and the response describes the resulting state.
func TestHandlePoolTerminalPut_SetsAndPersists(t *testing.T) {
	s, rend, _ := poolTestServer(t)

	body := `{"default":"test/asia3","pools":{"ai-pool":"test/us3"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/pool/terminal?ip=10.1.2.42", strings.NewReader(body))
	s.handlePoolTerminalPut(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	want := []config.TerminalPin{
		{IP: "10.1.2.42", Class: "", Node: "test/asia3"},
		{IP: "10.1.2.42", Class: "ai-pool", Node: "test/us3"},
	}
	if !reflect.DeepEqual(s.deps.Cfg.TerminalPins, want) {
		t.Errorf("pins = %+v\nwant %+v", s.deps.Cfg.TerminalPins, want)
	}
	if !reflect.DeepEqual(rend.seatedPins, want) {
		t.Errorf("renderer was re-seated with %+v, want %+v", rend.seatedPins, want)
	}
	if rend.writes != 1 {
		t.Errorf("renderer.Write calls = %d, want 1", rend.writes)
	}

	var got TerminalAssignment
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.IP != "10.1.2.42" || !got.InSubnet {
		t.Errorf("response = %+v", got)
	}

	// Clear both again: the pins list must come back empty.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/pool/terminal?ip=10.1.2.42",
		strings.NewReader(`{"default":"","pools":{"ai-pool":""}}`))
	s.handlePoolTerminalPut(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(s.deps.Cfg.TerminalPins) != 0 {
		t.Errorf("pins after clear = %+v, want none", s.deps.Cfg.TerminalPins)
	}
}
