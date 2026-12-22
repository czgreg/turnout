package takeover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

func stage(path string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".takeover-*.yaml")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
func replace(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func writeAtomic(path string, data []byte) error {
	tmp, err := stage(path, data)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	return replace(tmp, path)
}
func (c *Controller) persist() error {
	data, err := json.Marshal(c.state)
	if err != nil {
		return err
	}
	return writeAtomic(c.statePath, data)
}
func (c *Controller) RenderOnly(out []subscribe.Outbound) ([]byte, error) {
	data, _, err := c.Compile(out, nil)
	return data, err
}
func (c *Controller) Write(out []subscribe.Outbound) ([]byte, error) {
	data, err := c.RenderOnly(out)
	if err != nil {
		return nil, err
	}
	return data, writeAtomic(c.Path(), data)
}

func (s *state) valid() bool {
	if s.Reserved < 0 || s.Choices == nil {
		return false
	}
	if i := s.Install; i != nil {
		if i.Plan == nil || !(&state{Plan: i.Plan, Generation: i.Plan.Generation, Choices: i.Choices}).valid() {
			return false
		}
	}
	if s.Plan == nil && (len(s.Choices) > 0 || s.Pending != nil || len(s.Repairs) > 0 || s.Unverified) {
		return false
	}
	if t := s.Plan; t != nil {
		if t.Generation == "" || t.Generation != s.Generation || len(t.Units) != len(s.Choices) || t.LiveLanes < 1 || t.LiveLanes > config.MaxLiveLanes {
			return false
		}
		for unit, class := range t.Units {
			if !slices.Contains(t.Choices[class], s.Choices[unit]) {
				return false
			}
		}
		for _, pairs := range t.Choices {
			for _, pair := range pairs {
				if len(t.Pairs[pair]) == 0 {
					return false
				}
			}
		}
	}
	validTrial := func(p *trial) bool {
		if p == nil || p.Unit == "" || (p.Before == "" && !(p.Recover && p.Reason == "recheck")) || p.After == "" || p.Before == p.After || p.Started.IsZero() || p.Credits < 0 || p.Credits > 3 {
			return false
		}
		if t := s.Plan; t != nil {
			class, ok := t.Units[p.Unit]
			if !ok || (p.Before != "" && !slices.Contains(t.Choices[class], p.Before)) || !slices.Contains(t.Choices[class], p.After) {
				return false
			}
		}
		if p.Reason != "quality" {
			return p.Reason == "recheck" && p.Recover || p.Reason == "standby" || p.Reason == "hold" || p.Reason == "rescue"
		}
		x := p.Verification
		return x.Unit == p.Unit && x.Before == p.Before && x.After == p.After && x.Rounds >= 0 && x.Rounds <= 3 && x.Rounds+p.Credits <= 3 && x.Wins[0] >= 0 && x.Wins[0] <= x.Rounds && x.Wins[1] >= 0 && x.Wins[1] <= x.Rounds
	}
	if s.Pending != nil && (!validTrial(s.Pending) || s.Pending.Reason != "quality" || s.Repairs[s.Pending.Unit] != nil) {
		return false
	}
	for u, p := range s.Repairs {
		if !validTrial(p) || u != p.Unit {
			return false
		}
	}
	return true
}

func (c *Controller) loadState() {
	data, err := os.ReadFile(c.statePath)
	quarantined := false
	if err == nil {
		if json.Unmarshal(data, &c.state) != nil || !c.state.valid() {
			err = errors.New("invalid takeover journal")
			if moveErr := os.Rename(c.statePath, fmt.Sprintf("%s.invalid-%d", c.statePath, c.now().UnixNano())); moveErr != nil {
				err = errors.Join(err, moveErr)
			} else {
				quarantined = true
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Do not assume unused transfer credit when the ledger is unreadable.
		c.state = state{Date: c.now().UTC().Format(time.DateOnly), Reserved: int64(c.cfg.DailyMiB) << 20, Choices: map[string]string{}}
		if quarantined {
			err = errors.Join(err, c.persist())
		}
		c.event("state_lost", "controller", "invalid state; quality writes suspended for this UTC day: "+err.Error(), true)
	}
	if c.state.Leaving {
		// Rename of the restart image is the handoff commit point, including
		// the crash window before the final journal write.
		if disk, e := os.ReadFile(c.Path()); e == nil && bytes.Contains(disk, []byte("proxy-groups:")) && !bytes.Contains(disk, []byte("ta-gen-")) {
			c.retire()
		}
	}
	if c.state.Choices == nil {
		c.state.Choices = map[string]string{}
	}
	if c.state.Cooldown == nil {
		c.state.Cooldown = map[string]time.Time{}
	}
	if c.state.Isolated == nil {
		c.state.Isolated = map[string]time.Time{}
	}
	if c.state.Repairs == nil {
		c.state.Repairs = map[string]*trial{}
	}
}

// The journal contains only routing metadata and endpoint digests, not proxy
// credentials. Never adopt it across an operator policy or inventory change.
func (c *Controller) resume(ctx context.Context) {
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if c.state.Install != nil {
		c.publishing.Store(true)
		c.dnsMu.Lock()
		err := c.settle(check)
		c.dnsMu.Unlock()
		c.publishing.Store(false)
		if err != nil {
			c.retry = true
			c.report(err)
			return
		}
	}
	t := c.state.Plan
	if t == nil || !c.authorized(t) || c.state.Retired {
		return
	}
	if _, err := c.engine.read(check, t.Generation); err != nil {
		return
	}
	plan := *t
	plan.DoH = c.Renderer.TakeoverDoH()
	ps, _, err := c.engine.inspect(check)
	choices := c.state.Choices
	if _, ok := ps[plan.Generation]; ok && c.authorized(&plan) {
		observed, e := c.reconcile(check, &plan, ps)
		if e == nil {
			choices = observed
			c.rebase(&plan, choices)
		} else {
			err = errors.Join(err, e)
		}
	}
	c.state.Plan, c.state.Choices = &plan, choices
	if c.state.Unverified || err != nil {
		c.retry = true
	}
	c.updateView(&plan)
	c.report(errors.Join(err, c.persist()))
}
