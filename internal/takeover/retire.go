package takeover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/dataplane"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"github.com/turnout-gateway/turnout-gateway/internal/watchdog"
)

// The outgoing writer retains the selector lease until the legacy image is
// live and durable. Ready transfers ownership to the scorer exactly once.
type Retirement struct {
	*mihomo.Renderer
	dp    *dataplane.Controller
	guard *Controller
	Ready chan struct{}
}

func RetireIfNeeded(r *mihomo.Renderer, source *subscribe.Manager, dp *dataplane.Controller, api config.ClashAPIConfig, cfg config.TakeoverConfig) *Retirement {
	data, _ := os.ReadFile(r.Path())
	e := newClash(api)
	if !bytes.Contains(data, []byte("ta-gen-")) {
		if _, err := e.read(context.Background(), mihomo.QualityProbe); err != nil {
			return nil
		}
	}
	if cfg.ValidateTargets() != nil {
		cfg.Targets = nil
	}
	if cfg.DailyMiB <= 0 {
		cfg.DailyMiB = 512
	}
	guard, _ := New(r, cfg, api, source, dp.Apply, nil, nil)
	guard.rescueOnly = true
	return &Retirement{Renderer: r, dp: dp, guard: guard, Ready: make(chan struct{})}
}
func (r *Retirement) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go r.guard.Run(ctx)
	select {
	case <-r.Ready:
	case <-ctx.Done():
	}
}
func (r *Retirement) UnitPool(unit string) string { return r.guard.UnitPool(unit) }
func (r *Retirement) TakeoverStatus() Status {
	select {
	case <-r.Ready:
		return Status{}
	default:
	}
	s := r.guard.TakeoverStatus()
	if s.LastError == "" {
		s.LastError = "waiting for verified transition to legacy routing"
	}
	return s
}

type handoffCheck struct {
	watchdog.Checker
	retiring *Retirement
}

func (h handoffCheck) Check(ctx context.Context) watchdog.CheckResult {
	select {
	case <-h.retiring.Ready:
		return h.Checker.Check(ctx)
	default:
		return h.retiring.guard.Check(ctx)
	}
}
func (r *Retirement) PoolCheck(legacy watchdog.Checker) watchdog.Checker {
	return handoffCheck{legacy, r}
}

func (r *Retirement) Publish(ctx context.Context, _ []subscribe.Outbound) (err error) {
	c := r.guard
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if err != nil {
			c.source.RequestRetry()
			c.report(err)
		}
	}()
	return c.source.WithInventory(func(inv subscribe.Inventory) error {
		if inv.Editing {
			return subscribe.ErrUnavailable
		}
		select {
		case <-r.Ready:
			if inv.Unavailable {
				return subscribe.ErrUnavailable
			}
			if _, e := r.Write(inv.Out); e != nil {
				return e
			}
			return r.dp.Reload(ctx, r.Path())
		default:
		}
		if c.view.Load() == nil || c.state.Install != nil {
			c.resume(ctx)
		}
		if c.state.Install != nil {
			return errors.New("unresolved topology change")
		}
		if inv.Incomplete {
			c.source.RequestRetry()
		}
		if inv.Missing && c.state.Plan != nil {
			if e := mihomo.RestoreMissing(c.Path(), &inv, c.state.Owners, c.state.Plan.Identity); e != nil && len(inv.Out) == 0 {
				return errors.Join(subscribe.ErrUnavailable, e)
			}
		}
		if inv.Unavailable && len(inv.Out) == 0 {
			return subscribe.ErrUnavailable
		}
		var pools map[string][]string
		if len(inv.Out) > 0 || inv.Incomplete || len(c.state.Choices) > 0 {
			var e error
			pools, e = r.HandoffPools(inv.Out)
			if e != nil {
				// A missing class must not delay an authoritative removal from another.
				if c.state.Plan != nil && len(c.cfg.Targets) == 2 {
					return errors.Join(e, c.publish(ctx, inv))
				}
				return e
			}
		}
		policy := r.PolicyID()
		data, e := r.RenderOnly(inv.Out)
		if e != nil {
			return e
		}
		tmp, e := stage(r.Path(), data)
		if e != nil {
			return e
		}
		defer os.Remove(tmp)
		c.publishing.Store(true)
		defer c.publishing.Store(false)
		c.dnsMu.Lock()
		defer c.dnsMu.Unlock()
		if policy != r.PolicyID() {
			return errors.New("policy changed during handoff")
		}
		c.state.Leaving = true
		if e = c.persist(); e != nil {
			return e
		}
		applyErr := r.dp.Apply(ctx, tmp)
		if _, e = c.engine.read(ctx, mihomo.QualityProbe); !errors.Is(e, errAbsent) {
			return errors.Join(errors.New("takeover still installed"), e, applyErr)
		}
		if _, e = c.engine.read(ctx, "out"); e != nil || applyErr != nil {
			return fmt.Errorf("legacy activation: %w", errors.Join(e, applyErr))
		}
		for name, members := range pools {
			group, e := c.engine.read(ctx, name)
			if e != nil || len(group.All) == 0 || slices.ContainsFunc(group.All, func(n string) bool { return !slices.Contains(members, n) }) {
				return errors.Join(fmt.Errorf("unexpected legacy membership for %s", name), e)
			}
		}
		if e = replace(tmp, r.Path()); e != nil {
			return e
		}
		c.retire()
		if e = c.persist(); e != nil {
			return e
		}
		close(r.Ready)
		return nil
	})
}
func (c *Controller) retire() {
	c.state = state{Retired: true, Date: c.state.Date, Reserved: c.state.Reserved, Choices: map[string]string{}, Repairs: map[string]*trial{}, Cooldown: map[string]time.Time{}, Isolated: map[string]time.Time{}}
	c.work = workset{}
	c.view.Store(nil)
}
