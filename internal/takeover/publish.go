package takeover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

// Install is the write-ahead record. The private restart image is separate:
// neither endpoint credentials nor a filesystem path belong in the journal.
type installation struct {
	Plan            *mihomo.Topology
	Source          string
	Owners, Choices map[string]string
	Digest          [32]byte
}

func (c *Controller) Publish(ctx context.Context, out []subscribe.Outbound) (err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		c.retry = c.state.Install != nil || c.state.Unverified || err != nil && !errors.Is(err, subscribe.ErrUnavailable)
		if c.retry {
			c.backoff = min(time.Minute, max(10*time.Second, c.backoff*2))
			c.retryAt = c.now().Add(c.backoff)
		} else {
			c.backoff = 0
			c.retryAt = time.Time{}
		}
		c.statusMu.Lock()
		c.status.PublishError = ""
		if err != nil {
			c.status.PublishError = err.Error()
		}
		c.statusMu.Unlock()
		c.report(err)
	}()
	if c.source == nil {
		return c.publish(ctx, subscribe.Inventory{Out: out})
	}
	return c.source.WithInventory(func(inv subscribe.Inventory) error {
		if inv.Incomplete {
			c.source.RequestRetry()
		}
		if inv.Editing {
			return subscribe.ErrUnavailable
		}
		if c.view.Load() == nil || c.state.Install != nil {
			c.resume(ctx)
		}
		if c.state.Install != nil {
			return errors.New("unresolved topology change")
		}
		if inv.Missing {
			// Only explicit removal or exclusion of an old owner authorizes
			// cutting it off. The policy hash is not permission to go empty.
			withdrawn := false
			for tag, owner := range c.state.Owners {
				if !inv.Unresolved[owner] || !inv.Allowed(tag) {
					withdrawn = true
					break
				}
			}
			if c.state.Plan != nil {
				if e := mihomo.RestoreMissing(c.Path(), &inv, c.state.Owners, c.state.Plan.Identity); e != nil {
					if inv.Unavailable && !withdrawn {
						return errors.Join(subscribe.ErrUnavailable, e)
					}
					c.event("inventory_incomplete", "controller", e.Error(), false)
				}
			}
			if inv.Unavailable && len(inv.Out) == 0 && !withdrawn {
				return subscribe.ErrUnavailable
			}
		}
		return c.publish(ctx, inv)
	})
}

func (c *Controller) publish(parent context.Context, inv subscribe.Inventory) (err error) {
	data, t, err := c.Compile(inv.Out, priorPrimaries(c.Path(), c.state.Choices))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	old := c.view.Load()
	_, readErr := c.engine.read(ctx, t.Generation)
	if readErr != nil && !errors.Is(readErr, errAbsent) {
		return fmt.Errorf("cannot determine current generation: %w", readErr)
	}
	changed := readErr != nil || old == nil || old.plan.Generation != t.Generation || c.state.Unverified
	next := &installation{Plan: t, Source: inv.Policy, Owners: inv.Owners, Choices: maps.Clone(t.Initial), Digest: sha256.Sum256(data)}
	if changed {
		c.publishing.Store(true)
		defer c.publishing.Store(false)
		c.dnsMu.Lock()
		defer c.dnsMu.Unlock()
		if err = writeAtomic(c.imagePath(), data); err != nil {
			return err
		}
		c.state.Install = next
		if err = c.persist(); err != nil {
			c.state.Install = nil
			os.Remove(c.imagePath())
			return err
		}
		defer func() {
			if err == nil || c.state.Install == nil {
				return
			}
			check, stop := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
			defer stop()
			err = errors.Join(err, c.settle(check))
		}()
		if readErr != nil {
			// An engine may continue reading its input past the HTTP deadline.
			tmp, e := stage(c.Path(), data)
			if e != nil {
				return e
			}
			defer os.Remove(tmp)
			applyErr := c.apply(ctx, tmp)
			if _, e = c.engine.read(ctx, t.Generation); e != nil {
				return errors.Join(fmt.Errorf("cannot confirm new topology: %w", e), applyErr)
			}
		}
	}
	ps, _, inspectErr := c.engine.inspect(ctx)
	if _, ok := ps[t.Generation]; !ok {
		return errors.Join(errors.New("no matching proxy graph"), inspectErr)
	}
	choices, err := c.reconcile(ctx, t, ps)
	if err != nil {
		return err
	}
	next.Choices = choices
	if changed {
		if err = c.checkDNS(ctx, t); err != nil {
			return err
		}
		if err = c.admit(ctx, t, choices); err != nil {
			return err
		}
		if _, err = c.engine.read(ctx, t.Generation); err != nil {
			return err
		}
	}
	if c.Renderer.PolicyID() != t.Policy {
		return errors.New("policy changed during publication")
	}
	if oldData, e := os.ReadFile(c.Path()); e != nil || !bytes.Equal(oldData, data) {
		if err = writeAtomic(c.Path(), data); err != nil {
			return err
		}
	}
	return c.activate(next, false)
}

func (c *Controller) imagePath() string { return c.statePath + ".next" }

func (c *Controller) finishInstall() error {
	intent := c.state.Install
	c.state.Install = nil
	if err := c.persist(); err != nil {
		c.state.Install = intent
		return err
	}
	if intent != nil {
		os.Remove(c.imagePath())
	}
	return nil
}

func (c *Controller) activate(next *installation, rescueOnly bool) error {
	t := next.Plan
	c.rebase(t, next.Choices)
	c.state.Plan, c.state.Generation, c.state.Choices = t, t.Generation, next.Choices
	c.state.Source, c.state.Owners = next.Source, next.Owners
	c.state.Unverified, c.state.Retired, c.state.Leaving = rescueOnly, false, false
	c.updateView(t)
	return c.finishInstall()
}

// settle is also the crash-recovery path. A generation not yet admitted may
// run rescue, DNS and liveness, but may not start speculative migrations.
func (c *Controller) settle(ctx context.Context) error {
	i := c.state.Install
	if i == nil {
		return nil
	}
	t := i.Plan
	if !c.policyMatches(t, i.Source) {
		return c.finishInstall()
	}
	_, err := c.engine.read(ctx, t.Generation)
	if errors.Is(err, errAbsent) {
		return c.finishInstall()
	}
	if err != nil {
		return err
	}
	old := c.state.Plan
	disk, _ := os.ReadFile(c.Path())
	data, stageErr := os.ReadFile(c.imagePath())
	if sha256.Sum256(disk) == i.Digest {
		data, stageErr = disk, nil
	}
	validImage := stageErr == nil && sha256.Sum256(data) == i.Digest
	if old != nil && old.Generation != t.Generation && !c.state.Unverified && c.state.Source == i.Source && old.Policy == t.Policy && retainsEndpoints(t, old) && bytes.Contains(disk, []byte(old.Generation)) {
		applyErr := c.apply(ctx, c.Path())
		if _, e := c.engine.read(ctx, old.Generation); e == nil {
			c.dns = dnsHealth{}
			return c.finishInstall()
		}
		if _, e := c.engine.read(ctx, t.Generation); e != nil {
			return errors.Join(applyErr, e)
		}
	}
	t.DoH = c.Renderer.TakeoverDoH()
	ps, _, inspectErr := c.engine.inspect(ctx)
	if _, ok := ps[t.Generation]; !ok {
		return errors.Join(errors.New("recovery waiting for actual selector state"), inspectErr)
	}
	for u, class := range t.Units {
		actual := ps[u].Now
		if !slices.Contains(t.Choices[class], actual) {
			return c.drift(u)
		}
		i.Choices[u] = actual
	}
	c.retry = true
	if !validImage {
		// The verified live graph is still usable for rescue. Never install
		// unverified bytes; the next inventory publication rebuilds the image.
		return errors.Join(errors.New("cannot verify staged topology"), stageErr, c.activate(i, true))
	}
	if !bytes.Equal(disk, data) {
		if err = writeAtomic(c.Path(), data); err != nil {
			return err
		}
	}
	return c.activate(i, true)
}

func retainsEndpoints(t, prev *mihomo.Topology) bool {
	for tag, identity := range prev.Identity {
		if t.Identity[tag] != identity {
			return false
		}
	}
	return true
}

func (c *Controller) reconcile(ctx context.Context, t *mihomo.Topology, ps map[string]proxy) (map[string]string, error) {
	choices := make(map[string]string, len(t.Units))
	verified := map[string]bool{}
	for unit, class := range t.Units {
		actual := ps[unit].Now
		if !slices.Contains(t.Choices[class], actual) || !slices.Equal(ps[actual].All, t.Pairs[actual]) {
			return nil, fmt.Errorf("unexpected route for %s", unit)
		}
		want := c.state.Choices[unit]
		if !slices.Contains(t.Choices[class], want) {
			want = t.Initial[unit]
		}
		if want != "" && want != actual && c.pending(unit) == nil {
			if _, seen := verified[want]; !seen {
				verified[want] = slices.Equal(ps[want].All, t.Pairs[want]) && c.reachable(ctx, want)
			}
			if verified[want] {
				if err := c.engine.selectMember(ctx, unit, want); err != nil {
					return nil, err
				}
				actual = want
			}
		}
		choices[unit] = actual
	}
	return choices, ctx.Err()
}

func (c *Controller) admit(ctx context.Context, t *mihomo.Topology, choices map[string]string) error {
	groups := map[string]map[string]string{}
	for u, pair := range choices {
		class := t.Units[u]
		if groups[class] == nil {
			groups[class] = map[string]string{}
		}
		if prev := groups[class][pair]; prev == "" || u < prev {
			groups[class][pair] = u
		}
	}
	for class, nodes := range t.Members {
		if len(nodes) == 0 {
			continue
		}
		var units []string
		for _, u := range groups[class] {
			units = append(units, u)
		}
		sort.Strings(units)
		ok := false
		for range units {
			if ctx.Err() != nil {
				break
			}
			u := units[c.admissionCursor[class]%len(units)]
			c.admissionCursor[class]++
			if c.reachable(ctx, u) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("no verified forwarding through class %q", class)
		}
	}
	return nil
}
