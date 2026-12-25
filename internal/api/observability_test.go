package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
	"github.com/turnout-gateway/turnout-gateway/internal/observability"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

func observabilityServer(t *testing.T, dir string) *Server {
	t.Helper()
	rend := &terminalFakeRenderer{}
	scorer := nodescorer.New(
		config.NodeQualifyConfig{}, nil, "127.0.0.1:0", "", "http://test", "",
		rend, func() []subscribe.Outbound { return nil },
	)
	cfg := &config.Config{
		Node:        config.NodeConfig{ClientSubnet: "10.1.2.0/24"},
		LoadBalance: config.LoadBalanceConfig{PerTerminal: true},
		DataPlane:   config.DataPlaneConfig{ClashAPI: config.ClashAPIConfig{ExternalController: "127.0.0.1:9090"}},
	}
	return &Server{deps: Deps{
		Cfg:        cfg,
		Subscribe:  subscribe.NewManagerWithFetch(nil, time.Second, "test-ua"),
		Renderer:   rend,
		NodeScorer: scorer,
		XBorderDir: dir,
		Store:      nil,
	}}
}

func TestObservabilityUserEndpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	store, err := xborder.NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	group := mihomo.PerTerminalGroupName("10.1.2.42", "10.1.2.0/24", []string{"asia1", "asia2"})
	failAt := now.Add(-10 * time.Minute)
	recs := []xborder.Record{
		{
			Schema: xborder.Schema, Event: xborder.EventClose, TS: xborder.FormatTS(failAt.Add(-5 * time.Minute)),
			Src: xborder.SrcFields{IP: "10.1.2.42", Port: 50001}, Dst: xborder.DstFields{Host: "claude.ai"},
			Route:   xborder.RouteFields{Pool: "default-pool", Group: "default-pool"},
			Egress:  xborder.EgressFields{Node: "asia1"},
			Traffic: &xborder.TrafficFields{UpBytes: 100, DownBytes: 900}, Collect: xborder.CollectFields{Tracked: true},
		},
		{
			Schema: xborder.Schema, Event: xborder.EventDialError, TS: xborder.FormatTS(failAt),
			Src: xborder.SrcFields{IP: "10.1.2.42", Port: 50002}, Dst: xborder.DstFields{Host: "chatgpt.com"},
			Route:   xborder.RouteFields{Group: group, Pool: "default-pool"},
			Result:  xborder.ResultFields{Status: "dial_error", Error: "dial tcp: i/o timeout"},
			Collect: xborder.CollectFields{Logged: true},
		},
		{
			Schema: xborder.Schema, Event: xborder.EventClose, TS: xborder.FormatTS(failAt.Add(time.Minute)),
			Src: xborder.SrcFields{IP: "10.1.2.42", Port: 50003}, Dst: xborder.DstFields{Host: "chatgpt.com"},
			Route:   xborder.RouteFields{Pool: "default-pool", Group: "default-pool"},
			Egress:  xborder.EgressFields{Node: "asia2"},
			Traffic: &xborder.TrafficFields{UpBytes: 100, DownBytes: 900}, Collect: xborder.CollectFields{Tracked: true},
		},
		// Another user's traffic must not leak into 10.1.2.42's view.
		{
			Schema: xborder.Schema, Event: xborder.EventDialError, TS: xborder.FormatTS(failAt),
			Src: xborder.SrcFields{IP: "10.1.2.99", Port: 50004}, Dst: xborder.DstFields{Host: "chatgpt.com"},
			Route:  xborder.RouteFields{Group: group, Pool: "default-pool"},
			Result: xborder.ResultFields{Status: "dial_error", Error: "timeout"},
		},
	}
	for _, r := range recs {
		if err := store.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	s := observabilityServer(t, dir)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/observability/user?ip=10.1.2.42&window=1h", nil)
	s.handleObservabilityUser(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var got observability.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.IP != "10.1.2.42" || got.Window != "1h" {
		t.Errorf("ip/window = %q/%q", got.IP, got.Window)
	}
	if got.Verdict != observability.VerdictLine {
		t.Errorf("verdict = %q, want line (%s)", got.Verdict, got.Summary)
	}
	if len(got.Lines) != 2 {
		t.Fatalf("lines = %+v, want asia1 and asia2", got.Lines)
	}
	byNode := map[string]observability.Line{}
	for _, l := range got.Lines {
		byNode[l.Node] = l
	}
	if byNode["asia1"].Status != observability.StatusAbnormal || byNode["asia1"].Failures != 1 {
		t.Errorf("asia1 = %+v", byNode["asia1"])
	}
	if byNode["asia2"].Status != observability.StatusOK {
		t.Errorf("asia2 = %+v", byNode["asia2"])
	}
	if len(got.FailureList) != 1 || got.FailureList[0].Reason != observability.ReasonDialError {
		t.Errorf("failure_list = %+v", got.FailureList)
	}
	if got.FailureList[0].Node != "asia1" {
		t.Errorf("failure node = %q, want asia1 via per-terminal group", got.FailureList[0].Node)
	}
	if got.Summary == "" {
		t.Error("summary is empty")
	}
}

func TestObservabilityUserRejectsBadInput(t *testing.T) {
	s := observabilityServer(t, t.TempDir())
	cases := []string{
		"/api/observability/user",
		"/api/observability/user?ip=not-an-ip",
		"/api/observability/user?ip=10.1.2.42&window=7d",
	}
	for _, u := range cases {
		rec := httptest.NewRecorder()
		s.handleObservabilityUser(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%s)", u, rec.Code, rec.Body.String())
		}
	}
}

func TestObservabilityUserDefaultsToOneHour(t *testing.T) {
	s := observabilityServer(t, t.TempDir())
	rec := httptest.NewRecorder()
	s.handleObservabilityUser(rec, httptest.NewRequest(http.MethodGet, "/api/observability/user?ip=10.1.2.42", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var got observability.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Window != "1h" || got.Verdict != observability.VerdictNoData {
		t.Errorf("window/verdict = %q/%q", got.Window, got.Verdict)
	}
}
