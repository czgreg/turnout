package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

func TestLegacyPublishCannotRenderAnEditGap(t *testing.T) {
	s, r, reloads := refreshFixture(t)
	s.deps.Cfg = &config.Config{}
	close(r.release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "proxies:\n- {name: edge, type: trojan, server: example.org, port: 443, password: test}\n")
	}))
	defer server.Close()
	entries := []config.SubscriptionEntry{{Name: "a", URL: server.URL, Enabled: true}}
	mgr := s.deps.Subscribe
	mgr.SetEntries(entries)
	if _, err := mgr.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	mgr.SetEntries(append(entries, config.SubscriptionEntry{Name: "b", URL: server.URL, Enabled: true}))
	if len(mgr.AllOutbounds()) != 1 {
		t.Fatal("lost unchanged source during edit")
	}
	if e := s.rerenderAndReload(context.Background()); !errors.Is(e, subscribe.ErrUnavailable) || r.writes.Load() != 0 || reloads.Load() != 0 {
		t.Fatal("premature publish", e)
	}
	if _, e := mgr.Refresh(context.Background()); e != nil {
		t.Fatal(e)
	}
	if e := s.rerenderAndReload(context.Background()); e != nil || reloads.Load() != 1 || len(mgr.AllOutbounds()) != 2 {
		t.Fatal(e)
	}
}
