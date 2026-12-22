package subscribe

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

var ErrSuperseded = errors.New("subscription refresh superseded")
var ErrUnavailable = errors.New("no reliable subscription inventory yet")

// Owners and Unresolved carry only source fingerprints, never URLs. An
// authoritative empty result is absent from both maps, unlike a failed fetch.
type Inventory struct {
	Out                                       []Outbound
	Policy                                    string
	Owners                                    map[string]string
	Unresolved                                map[string]bool
	Incomplete, Missing, Unavailable, Editing bool
	exclude                                   *regexp.Regexp
}

func (i Inventory) Allowed(tag string) bool { return i.exclude == nil || !i.exclude.MatchString(tag) }

func sourceID(e config.SubscriptionEntry) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(lastGoodKey(e))))
}
func policyID(entries []config.SubscriptionEntry) string {
	var ids []string
	for _, e := range entries {
		if e.Enabled {
			ids = append(ids, sourceID(e))
		}
	}
	sort.Strings(ids)
	data, _ := json.Marshal(ids)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func (m *Manager) PolicyID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return policyID(m.entries)
}

// Publication and the commit of a fetch share a lock. A fetch never holds
// either lock while waiting on an upstream.
func (m *Manager) WithInventory(fn func(Inventory) error) error {
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	m.mu.RLock()
	inv := Inventory{Policy: policyID(m.entries), Editing: m.editing, Owners: map[string]string{}, Unresolved: map[string]bool{}, exclude: m.exclude}
	known := 0
	for _, e := range m.entries {
		if !e.Enabled {
			continue
		}
		id := sourceID(e)
		r, ok := m.lastGood[lastGoodKey(e)]
		if !ok {
			inv.Unresolved[id] = true
			continue
		}
		known++
		for _, o := range r.Outbounds {
			if inv.Allowed(o.Tag()) {
				inv.Out = append(inv.Out, o)
				inv.Owners[o.Tag()] = id
			}
		}
	}
	inv.Missing = len(inv.Unresolved) > 0
	inv.Unavailable = inv.Missing && known == 0
	inv.Incomplete = inv.Missing || inv.Editing
	for _, h := range m.lastHealth {
		if h.Outcome == "fetch_error" || h.Outcome == "parse_error" {
			inv.Incomplete = true
		}
	}
	m.mu.RUnlock()
	return fn(inv)
}

func (m *Manager) RequestRetry() {
	select {
	case m.retry <- struct{}{}:
	default:
	}
}
func (m *Manager) RunRetries(ctx context.Context, refresh func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.retry:
		}
		delay := 10 * time.Second
	retryLoop:
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			select {
			case <-m.retry:
			default:
			}
			if refresh(ctx) == nil {
				select {
				case <-m.retry:
				default:
					break retryLoop
				}
			}
			delay = min(delay*2, 5*time.Minute)
		}
	}
}
