package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

// fakeClashConnections serves mihomo's /connections with the given source IPs.
func fakeClashConnections(t *testing.T, srcs []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connections" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		conns := make([]map[string]any, 0, len(srcs))
		for _, s := range srcs {
			conns = append(conns, map[string]any{"metadata": map[string]any{"sourceIP": s}})
		}
		json.NewEncoder(w).Encode(map[string]any{"connections": conns})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeARP writes a /proc/net/arp-shaped fixture.
func writeARP(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "arp")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadNeighbourIPs(t *testing.T) {
	p := writeARP(t, `IP address       HW type     Flags       HW address            Mask     Device
10.1.2.42        0x1         0x2         aa:bb:cc:dd:ee:01     *        eth0
10.1.2.43        0x1         0x2         aa:bb:cc:dd:ee:02     *        eth0
10.1.2.44        0x1         0x0         00:00:00:00:00:00     *        eth0
10.1.2.45        0x1         0x2         00:00:00:00:00:00     *        eth0
10.9.9.9         0x1         0x2         aa:bb:cc:dd:ee:03     *        eth0
garbage
`)
	got, err := readNeighbourIPs(p, "10.1.2.0/24")
	if err != nil {
		t.Fatalf("readNeighbourIPs: %v", err)
	}
	if want := []string{"10.1.2.42", "10.1.2.43"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v (incomplete + zero-MAC + outside-subnet entries must be dropped)", got, want)
	}

	if _, err := readNeighbourIPs(filepath.Join(t.TempDir(), "absent"), "10.1.2.0/24"); err == nil {
		t.Error("a missing table must report an error so the handler can stay quiet about it")
	}
}

func TestHandlePoolTerminalsActive(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.TerminalPins = []config.TerminalPin{{IP: "10.1.2.42", Class: "", Node: "test/asia1"}}
	clash := fakeClashConnections(t, []string{"10.1.2.42", "10.1.2.42", "10.1.2.43", "10.9.9.9", ""})
	s.deps.Cfg.DataPlane.ClashAPI = config.ClashAPIConfig{ExternalController: clash.Listener.Addr().String()}

	old := neighbourTablePath
	neighbourTablePath = writeARP(t, `IP address       HW type     Flags       HW address            Mask     Device
10.1.2.42        0x1         0x2         aa:bb:cc:dd:ee:01     *        eth0
10.1.2.50        0x1         0x2         aa:bb:cc:dd:ee:05     *        eth0
10.9.9.9         0x1         0x2         aa:bb:cc:dd:ee:03     *        eth0
`)
	defer func() { neighbourTablePath = old }()

	rec := httptest.NewRecorder()
	s.handlePoolTerminalsActive(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals/active", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got activeTerminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if !got.LiveRead || !got.NeighbourRead || got.Note != "" {
		t.Errorf("live_read=%v neighbour_read=%v note=%q", got.LiveRead, got.NeighbourRead, got.Note)
	}
	if got.Total != 3 || len(got.Terminals) != 3 {
		t.Fatalf("total %d, terminals %d: %+v", got.Total, len(got.Terminals), got.Terminals)
	}
	// Numeric order, outside-subnet address excluded, duplicates merged.
	wantIPs := []string{"10.1.2.42", "10.1.2.43", "10.1.2.50"}
	var ips []string
	for _, r := range got.Terminals {
		ips = append(ips, r.IP)
	}
	if !reflect.DeepEqual(ips, wantIPs) {
		t.Fatalf("ips = %v, want %v", ips, wantIPs)
	}

	byIP := map[string]activeTerminalRow{}
	for _, r := range got.Terminals {
		byIP[r.IP] = r
	}
	if r := byIP["10.1.2.42"]; r.Connections != 2 || !r.Neighbour {
		t.Errorf("10.1.2.42 connections=%d neighbour=%v, want 2/true", r.Connections, r.Neighbour)
	}
	if r := byIP["10.1.2.43"]; r.Connections != 1 || r.Neighbour {
		t.Errorf("10.1.2.43 connections=%d neighbour=%v, want 1/false", r.Connections, r.Neighbour)
	}
	if r := byIP["10.1.2.50"]; r.Connections != 0 || !r.Neighbour {
		t.Errorf("10.1.2.50 connections=%d neighbour=%v, want 0/true (ARP-only terminal)", r.Connections, r.Neighbour)
	}

	// The pinned terminal reports the renderer's pinned assignment and the
	// pin is surfaced as a field, not something the console has to infer.
	if r := byIP["10.1.2.42"]; r.Default.Pinned != "test/asia1" || r.Default.Primary != "test/asia1" {
		t.Errorf("10.1.2.42 default = %+v, want pinned primary test/asia1", r.Default)
	}
	// Every row carries each per-terminal class's egress.
	if r := byIP["10.1.2.50"]; len(r.Pools) != 1 || r.Pools[0].Pool != "ai-pool" || r.Pools[0].Primary != "test/us1" {
		t.Errorf("10.1.2.50 pools = %+v, want one ai-pool row headed by test/us1", r.Pools)
	}
	if len(got.Pins) != 1 || got.Pins[0].IP != "10.1.2.42" {
		t.Errorf("pins = %+v", got.Pins)
	}
}

func TestHandlePoolTerminalsActive_ConnectionsUnreachable(t *testing.T) {
	s, _, _ := poolTestServer(t)
	s.deps.Cfg.TerminalPins = []config.TerminalPin{{IP: "10.1.2.42", Class: "", Node: "test/asia1"}}
	// Port 1 refuses quickly; the page must still answer.
	s.deps.Cfg.DataPlane.ClashAPI = config.ClashAPIConfig{ExternalController: "127.0.0.1:1"}

	old := neighbourTablePath
	neighbourTablePath = filepath.Join(t.TempDir(), "absent")
	defer func() { neighbourTablePath = old }()

	rec := httptest.NewRecorder()
	s.handlePoolTerminalsActive(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals/active", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got activeTerminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.LiveRead || got.NeighbourRead {
		t.Errorf("live_read=%v neighbour_read=%v, want both false", got.LiveRead, got.NeighbourRead)
	}
	if got.Note == "" {
		t.Error("note must explain why the live list is missing")
	}
	// The pinned terminal still answers, which is the point of not failing.
	if got.Total != 1 || got.Terminals[0].IP != "10.1.2.42" {
		t.Errorf("terminals = %+v, want the pinned 10.1.2.42", got.Terminals)
	}
}

func TestTerminalSeen_RecordAndExpire(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	now := base
	s := newTerminalSeen(10 * time.Minute)
	s.now = func() time.Time { return now }

	s.record([]string{"10.1.2.42", "10.1.2.43"}, base)
	if got := s.snapshot(); len(got) != 2 {
		t.Fatalf("after record: %v, want 2 entries", got)
	}

	// A later record of another terminal prunes the expired ones.
	now = base.Add(11 * time.Minute)
	s.record([]string{"10.1.2.44"}, now)
	got := s.snapshot()
	if len(got) != 1 || !got["10.1.2.44"].Equal(now) {
		t.Fatalf("after expiry: %v, want only 10.1.2.44", got)
	}

	// snapshot must not resurrect expired entries on its own.
	now = now.Add(11 * time.Minute)
	if got := s.snapshot(); len(got) != 0 {
		t.Fatalf("snapshot after window: %v, want empty", got)
	}
}

func TestTerminalSeen_RecordKeepsLatest(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	s := newTerminalSeen(time.Hour)
	s.now = func() time.Time { return base.Add(5 * time.Minute) }
	s.record([]string{"10.1.2.42"}, base.Add(9*time.Minute)) // future-ish record is still kept
	s.record([]string{"10.1.2.42"}, base)                    // older record must not move it back
	if got := s.snapshot()["10.1.2.42"]; !got.Equal(base.Add(9 * time.Minute)) {
		t.Errorf("last seen = %v, want the newer timestamp", got)
	}
}

func TestHandlePoolTerminalsActive_RecentlySeen(t *testing.T) {
	s, _, _ := poolTestServer(t)
	clash := fakeClashConnections(t, []string{})
	s.deps.Cfg.DataPlane.ClashAPI = config.ClashAPIConfig{ExternalController: clash.Listener.Addr().String()}

	oldPath := neighbourTablePath
	neighbourTablePath = filepath.Join(t.TempDir(), "absent")
	defer func() { neighbourTablePath = oldPath }()

	// Seen 10 minutes ago, not connected now: this is the terminal the page
	// used to lose the moment its last tab closed.
	seenAt := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	s.seenTerminals.record([]string{"10.1.2.77"}, seenAt)

	rec := httptest.NewRecorder()
	s.handlePoolTerminalsActive(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals/active", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got activeTerminalsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.SeenWindowSeconds != int(terminalSeenWindow/time.Second) {
		t.Errorf("seen_window_seconds = %d", got.SeenWindowSeconds)
	}
	if len(got.Terminals) != 1 {
		t.Fatalf("terminals = %+v, want the recently seen 10.1.2.77", got.Terminals)
	}
	r := got.Terminals[0]
	if r.IP != "10.1.2.77" || r.Connections != 0 || r.Neighbour {
		t.Errorf("row = %+v, want an idle recently-seen terminal", r)
	}
	if r.LastSeen != seenAt.UTC().Format(time.RFC3339) {
		t.Errorf("last_seen = %q, want %q", r.LastSeen, seenAt.UTC().Format(time.RFC3339))
	}
	if r.Default.Primary == "" {
		t.Error("a recently seen terminal must still report its egress")
	}

	// The window is enforced: an entry older than it is not listed.
	s.seenTerminals.record([]string{"10.1.2.78"}, time.Now().Add(-terminalSeenWindow-time.Minute))
	rec = httptest.NewRecorder()
	s.handlePoolTerminalsActive(rec, httptest.NewRequest(http.MethodGet, "/api/pool/terminals/active", nil))
	got = activeTerminalsView{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, r := range got.Terminals {
		if r.IP == "10.1.2.78" {
			t.Errorf("expired terminal %s is still listed", r.IP)
		}
	}
}
