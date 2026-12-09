package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

func vipPut(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/pools/vip", strings.NewReader(body))
	s.handlePoolsVIPPut(rec, req)
	return rec
}

func decodeVIP(t *testing.T, rec *httptest.ResponseRecorder) vipDTO {
	t.Helper()
	var got vipDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return got
}

// GET reports the stored rule plus what it currently resolves to. The
// unresolved half matters most: a tag in `nodes` that no loaded node carries
// is a typo that would otherwise silently classify nothing.
func TestHandlePoolsVIPGet(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.VIP = config.VIPConfig{
		NodePattern: `^test/(asia|us)[12]$`,
		Nodes:       []string{"test/us3", "test/not-loaded"},
	}

	rec := httptest.NewRecorder()
	s.handlePoolsVIPGet(rec, httptest.NewRequest(http.MethodGet, "/api/pools/vip", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := decodeVIP(t, rec)

	if want := []string{"test/asia1", "test/asia2", "test/us1", "test/us2", "test/us3"}; !reflect.DeepEqual(got.Matched, want) {
		t.Errorf("matched = %v, want %v (pattern OR list)", got.Matched, want)
	}
	if want := []string{"test/not-loaded"}; !reflect.DeepEqual(got.Unmatched, want) {
		t.Errorf("unmatched = %v, want %v", got.Unmatched, want)
	}
}

// dry_run previews without touching the config or the file. This is what the
// console's 预览 button calls, so it must never write.
func TestHandlePoolsVIPPut_DryRunDoesNotWrite(t *testing.T) {
	s, _, _ := poolTestServer(t)
	before := s.deps.Cfg.VIP

	rec := vipPut(t, s, `{"node_pattern":"^test/us","dry_run":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := decodeVIP(t, rec)
	if want := []string{"test/us1", "test/us2", "test/us3"}; !reflect.DeepEqual(got.Matched, want) {
		t.Errorf("matched = %v, want %v", got.Matched, want)
	}
	if !reflect.DeepEqual(s.deps.Cfg.VIP, before) {
		t.Errorf("dry_run mutated the config: %+v → %+v", before, s.deps.Cfg.VIP)
	}
	if _, err := os.Stat(s.deps.Store.Path()); !os.IsNotExist(err) {
		t.Errorf("dry_run wrote %s", s.deps.Store.Path())
	}
}

// A real save persists to gateway.yaml and replaces the rule wholesale — a tag
// removed from the list must actually disappear.
func TestHandlePoolsVIPPut_Persists(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.VIP = config.VIPConfig{Nodes: []string{"test/asia1"}}

	rec := vipPut(t, s, `{"nodes":["test/us1"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	want := config.VIPConfig{Nodes: []string{"test/us1"}}
	if !reflect.DeepEqual(s.deps.Cfg.VIP, want) {
		t.Errorf("cfg.VIP = %+v, want %+v", s.deps.Cfg.VIP, want)
	}

	raw, err := os.ReadFile(s.deps.Store.Path())
	if err != nil {
		t.Fatalf("read persisted yaml: %v", err)
	}
	if !strings.Contains(string(raw), "test/us1") || strings.Contains(string(raw), "test/asia1") {
		t.Errorf("persisted yaml does not hold the new rule:\n%s", raw)
	}
}

// Whitespace and duplicate entries are normalized rather than rejected: the
// console's tag input can produce both, and an untrimmed pattern compiles but
// matches nothing.
func TestHandlePoolsVIPPut_Normalizes(t *testing.T) {
	s, _, _ := poolTestServer(t)

	rec := vipPut(t, s, `{"node_pattern":"  ^test/us$ \n","nodes":[" test/us1 ","test/us1","","  "]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	want := config.VIPConfig{NodePattern: "^test/us$", Nodes: []string{"test/us1"}}
	if !reflect.DeepEqual(s.deps.Cfg.VIP, want) {
		t.Errorf("cfg.VIP = %+v, want %+v", s.deps.Cfg.VIP, want)
	}
}

// A bad pattern must be rejected BEFORE it lands in gateway.yaml, where
// config.Load (KnownFields + validateVIP) would refuse to start the process.
func TestHandlePoolsVIPPut_Rejects(t *testing.T) {
	cases := []struct{ name, body string }{
		{"invalid json", `{`},
		{"uncompilable regexp", `{"node_pattern":"(?=lookahead)"}`},
		{"nodes is not an array", `{"nodes":"test/us1"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := poolTestServer(t)
			rec := vipPut(t, s, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if len(s.deps.Cfg.VIP.Nodes) != 0 || s.deps.Cfg.VIP.NodePattern != "" {
				t.Errorf("rejected body still changed the config: %+v", s.deps.Cfg.VIP)
			}
			if _, err := os.Stat(s.deps.Store.Path()); !os.IsNotExist(err) {
				t.Errorf("rejected body wrote %s", s.deps.Store.Path())
			}
		})
	}
}

// Clearing is legal and must be expressible: it is how an operator turns VIP
// marking off without hand-editing yaml.
func TestHandlePoolsVIPPut_Clear(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.VIP = config.VIPConfig{NodePattern: "^test/us", Nodes: []string{"test/asia1"}}

	rec := vipPut(t, s, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := decodeVIP(t, rec)
	if len(got.Matched) != 0 {
		t.Errorf("cleared rule still matches %v", got.Matched)
	}
	if s.deps.Cfg.VIP.NodePattern != "" || len(s.deps.Cfg.VIP.Nodes) != 0 {
		t.Errorf("cfg.VIP not cleared: %+v", s.deps.Cfg.VIP)
	}
}
