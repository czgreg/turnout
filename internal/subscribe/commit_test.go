package subscribe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

func TestFailedRefreshUsesLastCommitNotDownloadSnapshot(t *testing.T) {
	for _, tombstone := range []bool{false, true} {
		t.Run(map[bool]string{false: "replacement", true: "withdrawal"}[tombstone], func(t *testing.T) {
			var calls atomic.Int32
			first, second := make(chan struct{}), make(chan struct{})
			releaseGood, releaseBad := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.UserAgent() != "explicit" {
					w.WriteHeader(403)
					return
				}
				switch calls.Add(1) {
				case 1:
					io.WriteString(w, minimalClash)
				case 2:
					close(first)
					<-releaseGood
					if tombstone {
						io.WriteString(w, emptyClash)
					} else {
						io.WriteString(w, strings.ReplaceAll(minimalClash, "probe-trojan", "new"))
					}
				case 3:
					close(second)
					<-releaseBad
					w.WriteHeader(403)
				default:
					io.WriteString(w, "proxies: [invalid")
				}
			}))
			defer server.Close()
			entry := config.SubscriptionEntry{Name: "one", URL: server.URL, Enabled: true, Format: "clash", UserAgent: "explicit"}
			m := NewManagerWithFetch([]config.SubscriptionEntry{entry}, 5*time.Second, "fixture")
			ctx := context.Background()
			if _, e := m.Refresh(ctx); e != nil || len(m.AllOutbounds()) != 1 {
				t.Fatal(e)
			}
			good, bad := make(chan error, 1), make(chan error, 1)
			go func() { _, e := m.Refresh(ctx); good <- e }()
			<-first
			go func() { _, e := m.Refresh(ctx); bad <- e }()
			<-second
			close(releaseGood)
			a := <-good
			close(releaseBad)
			b := <-bad
			if a != nil || b == nil || errors.Is(b, ErrSuperseded) {
				t.Fatal(a, b)
			}
			for i := 0; i < 2; i++ {
				if i == 1 {
					if _, e := m.Refresh(ctx); e == nil {
						t.Fatal("invalid format accepted")
					}
				}
				_ = m.WithInventory(func(inv Inventory) error {
					if inv.Missing || !inv.Incomplete || (tombstone && len(inv.Out) != 0) || (!tombstone && (len(inv.Out) != 1 || inv.Out[0].Tag() != "one/new")) {
						t.Fatalf("stale fallback: %+v", inv)
					}
					return nil
				})
			}
		})
	}
}

func TestEnabledSourceIdentityIsOrderIndependent(t *testing.T) {
	a := config.SubscriptionEntry{Name: "a", URL: "https://example.org/a", Enabled: true}
	b := config.SubscriptionEntry{Name: "b", URL: "https://example.org/b", Enabled: true}
	disabled := config.SubscriptionEntry{Name: "unused"}
	want := policyID([]config.SubscriptionEntry{a, b})
	a.UserAgent = "different"
	if policyID([]config.SubscriptionEntry{b, disabled, a}) != want {
		t.Fatal("non-authorization change invalidated policy")
	}
	a.URL = "https://example.org/replaced"
	if policyID([]config.SubscriptionEntry{b, disabled, a}) == want {
		t.Fatal("replaced source retained authority")
	}
}
