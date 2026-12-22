package subscribe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

func TestRefreshCannotCommitAnOlderResult(t *testing.T) {
	for _, remove := range []bool{true, false} {
		t.Run(map[bool]string{true: "revocation", false: "newer refresh"}[remove], func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var count atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if count.Add(1) == 1 {
					close(started)
					<-release
					io.WriteString(w, minimalClash)
					return
				}
				io.WriteString(w, emptyClash)
			}))
			defer s.Close()
			m := NewManagerWithFetch([]config.SubscriptionEntry{{Name: "old", Enabled: true, URL: s.URL, Format: "auto", UserAgent: "clash/1"}}, 5*time.Second, "clash/1")
			ctx := context.Background()
			done := make(chan error, 1)
			go func() { _, err := m.Refresh(ctx); done <- err }()
			<-started
			if remove {
				m.SetEntries(nil)
			}
			_, err := m.Refresh(ctx)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			if err = <-done; !errors.Is(err, ErrSuperseded) {
				t.Fatalf("late result: %v", err)
			}
			if err = m.WithInventory(func(inv Inventory) error {
				if inv.Missing || inv.Incomplete || len(inv.Out) != 0 {
					t.Fatal(inv)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestRetryWithoutScheduler(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()
	m := NewManagerWithFetch(nil, time.Second, "")
	m.RequestRetry()
	m.RequestRetry()
	var hit bool
	m.RunRetries(ctx, func(context.Context) error { hit = true; cancel(); return nil })
	if !hit {
		t.Fatal("no independent retry")
	}
}
