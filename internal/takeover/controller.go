package takeover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
	"github.com/turnout-gateway/turnout-gateway/internal/nodescorer"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
)

type view struct {
	plan         *mihomo.Topology
	choices      map[string]string
	sourcePolicy string
}

type Status struct {
	Enabled            bool        `json:"enabled"`
	RecoveringTopology bool        `json:"recovering_topology,omitempty"`
	Generation         string      `json:"generation"`
	Units              int         `json:"units"`
	Active             int         `json:"active_units"`
	LastCheck          time.Time   `json:"last_check"`
	LastEvent          string      `json:"last_event"`
	LastError          string      `json:"last_error,omitempty"`
	PublishError       string      `json:"publish_error,omitempty"`
	Trial              string      `json:"trial_unit,omitempty"`
	Recovering         int         `json:"recovering_units"`
	ReservedBytes      int64       `json:"reserved_bytes"`
	DNSNode            string      `json:"dns_node,omitempty"`
	Lines              LinesStatus `json:"lines"`
}

type trial struct {
	Unit, Before, After, Reason string
	Started, Applied            time.Time
	StableSince, FailedAt       time.Time
	StableLeaf, FailedLeaf      string
	Task                        string
	Verification                comparison
	Credits                     int
	BudgetDay                   string
	Recover                     bool
}
type state struct {
	Install    *installation     `json:",omitempty"`
	Owners     map[string]string `json:",omitempty"`
	Unverified bool              `json:",omitempty"`
	Leaving    bool              `json:",omitempty"`
	Retired    bool              `json:",omitempty"`
	Generation string
	Source     string
	Plan       *mihomo.Topology `json:",omitempty"`
	Choices    map[string]string
	Pending    *trial
	Repairs    map[string]*trial
	Cooldown   map[string]time.Time
	Isolated   map[string]time.Time
	Date       string
	Reserved   int64
}

type Controller struct {
	*mihomo.Renderer
	cfg      config.TakeoverConfig
	engine   engine
	source   *subscribe.Manager
	apply    func(context.Context, string) error
	observer *nodescorer.Scorer
	notify   func(notify.Event)
	now      func() time.Time
	// Only one writer may change the topology or selectors. Status and
	// watchdog readers must not wait for object transfers.
	mu                   sync.Mutex
	publishing           atomic.Bool
	rescueOnly           bool
	view                 atomic.Pointer[view]
	liveMu               sync.Mutex
	sweep                liveSweep
	lastLive, lastTarget string
	positive             atomic.Pointer[proof]
	lastSweep            time.Time
	statusMu             sync.Mutex
	status               Status
	state                state
	statePath            string
	work                 workset
	retry                bool
	retryAt              time.Time
	backoff              time.Duration
	admissionCursor      map[string]int
	dnsMu                sync.Mutex
	dns                  dnsHealth
	// The forwarder's line report as read in the current pass; nil with the
	// stock engine. report_ is the copy the API serves.
	lines     *linestat.Snapshot
	report_   *linestat.Snapshot
	urgent    bool
	linesSeen bool
	avoidSeen map[string]time.Time
	// The watcher's side of distress handling; see watchLines.
	forwarder  atomic.Bool
	relieving  atomic.Bool
	cancelPass atomic.Pointer[context.CancelFunc]
	dueMu      sync.Mutex
	due        map[string]time.Time
}

func New(r *mihomo.Renderer, cfg config.TakeoverConfig, api config.ClashAPIConfig, source *subscribe.Manager, apply func(context.Context, string) error, observer *nodescorer.Scorer, emit func(notify.Event)) (*Controller, error) {
	c := &Controller{Renderer: r, cfg: cfg, engine: newClash(api), source: source, apply: apply, observer: observer, notify: emit, now: time.Now, statePath: filepath.Join(filepath.Dir(r.Path()), "takeover-state.json"), admissionCursor: map[string]int{}}
	c.status.Enabled = true
	c.loadState()
	return c, nil
}

func (c *Controller) TakeoverStatus() Status {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	return c.status
}
func (c *Controller) event(kind, key, msg string, urgent bool) {
	c.statusMu.Lock()
	c.status.LastEvent = msg
	c.statusMu.Unlock()
	slog.Info("takeover", "action", kind, "scope", key, "event", msg)
	if c.notify == nil {
		return
	}
	severity := notify.SeverityInfo
	if urgent {
		severity = notify.SeverityUrgent
	}
	scope := key
	if v := c.view.Load(); v != nil {
		if class, ok := v.plan.Units[key]; ok {
			if class == "" {
				class = "default-pool"
			}
			scope = class + "/" + key
		}
	}
	c.notify(notify.Event{Time: c.now(), Type: "takeover_" + kind, Node: scope, Severity: severity, Subject: "Gateway takeover: " + kind, Body: msg})
}
func (c *Controller) report(err error) {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	c.status.LastError = ""
	if err != nil {
		c.status.LastError = err.Error()
	}
	c.status.LastCheck = c.now()
	c.status.RecoveringTopology = c.state.Install != nil || c.state.Unverified
	c.status.ReservedBytes = 0
	if c.state.Date == c.now().UTC().Format(time.DateOnly) {
		c.status.ReservedBytes = c.state.Reserved
	}
	c.status.Trial = ""
	if p := c.state.Pending; p != nil {
		c.status.Trial = p.Unit
	}
	c.status.Recovering = len(c.state.Repairs)
	if v := c.view.Load(); v != nil {
		c.status.Generation = v.plan.Generation
		c.status.Units = len(v.plan.Units)
	}
}

func (c *Controller) updateView(t *mihomo.Topology) {
	c.view.Store(&view{plan: t, choices: maps.Clone(c.state.Choices), sourcePolicy: c.state.Source})
}

func (c *Controller) Run(ctx context.Context) {
	c.mu.Lock()
	if c.view.Load() == nil {
		c.resume(ctx)
	}
	c.mu.Unlock()
	go c.runDNS(ctx)
	wake := make(chan struct{}, 1)
	go c.watchLines(ctx, wake)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		c.cycle(ctx)
		timer.Reset(c.nextWake())
	}
}
func (c *Controller) nextWake() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	wait := 10 * time.Second
	if c.urgent {
		// Users are failing on both lines of a pair. Come back at once.
		wait = time.Second
	}
	if p := c.state.Pending; p != nil {
		now := c.now()
		if !p.Verification.Next.IsZero() && !now.Before(p.Verification.Next) {
			wait = time.Second
		}
		for _, at := range []time.Time{p.Verification.Next, p.Started.Add(lease)} {
			if at.After(now) {
				wait = min(wait, at.Sub(now))
			}
		}
	}
	return wait
}
func (c *Controller) cycle(ctx context.Context) {
	c.mu.Lock()
	if v := c.view.Load(); v != nil && c.state.Install == nil && c.authorized(v.plan) {
		before := c.state.Pending
		check, cancel := context.WithTimeout(ctx, 42*time.Second)
		c.cancelPass.Store(&cancel)
		err := c.step(check, v.plan)
		c.cancelPass.Store(nil)
		cancel()
		if p := c.state.Pending; before == nil && p != nil && !p.Applied.IsZero() && err == nil {
			// Never make admission wait for a scheduler tick after a confirmed PUT.
			verify, stop := context.WithTimeout(ctx, 42*time.Second)
			ps, cs, e := c.engine.inspect(verify)
			if _, ok := ps[v.plan.Generation]; ok {
				err = c.verify(verify, v.plan, ps, cs, p, c.now(), e == nil)
			} else {
				err = errors.Join(e, c.drift(p.Unit))
			}
			stop()
		}
		c.report(err)
		if err != nil {
			slog.Warn("takeover: observation incomplete", "err", err)
		}
	}
	retry := !c.rescueOnly && c.retry && !c.now().Before(c.retryAt)
	c.mu.Unlock()
	if retry && ctx.Err() == nil && c.source != nil {
		if err := c.Publish(ctx, nil); err != nil {
			slog.Warn("takeover: publish retry", "err", err)
		}
	}
}
func (c *Controller) authorized(t *mihomo.Topology) bool {
	return c.policyMatches(t, c.state.Source)
}
func (c *Controller) policyMatches(t *mihomo.Topology, source string) bool {
	return c.source == nil || (source == c.source.PolicyID() && t.Policy == c.Renderer.PolicyID())
}

func (c *Controller) observe(t *mihomo.Topology, ps map[string]proxy) {
	if c.observer == nil {
		return
	}
	data := map[string]map[string]any{}
	for _, tags := range t.Members {
		for _, tag := range tags {
			v := ps[tag]
			data[tag] = map[string]any{"alive": v.Alive, "extra": v.Extra}
		}
	}
	assigned := map[string]bool{}
	for u, class := range t.Units {
		if class == "" {
			if pair := t.Pairs[ps[u].Now]; len(pair) > 0 {
				assigned[pair[0]] = true
			}
		}
	}
	for ip, node := range t.Pins[""] {
		if len(t.Pairs[mihomo.PinGroupName("", ip, node)]) > 0 {
			assigned[node] = true
		}
	}
	members := make([]string, 0, len(assigned))
	for n := range assigned {
		members = append(members, n)
	}
	sort.Strings(members)
	c.observer.Observe(data, t.Members[""], members)
}
func (c *Controller) ClassMembers(class string, _ []subscribe.Outbound) []string {
	v := c.view.Load()
	if v == nil {
		return nil
	}
	used := map[string]bool{}
	for unit, name := range v.plan.Units {
		if class == name {
			if p := v.plan.Pairs[v.choices[unit]]; len(p) > 0 {
				used[p[0]] = true
			}
		}
	}
	for ip, node := range v.plan.Pins[class] {
		if len(v.plan.Pairs[mihomo.PinGroupName(class, ip, node)]) > 0 {
			used[node] = true
		}
	}
	var result []string
	for _, n := range v.plan.Members[class] {
		if used[n] {
			result = append(result, n)
		}
	}
	return result
}
func (c *Controller) ClassCandidates(class string, _ []subscribe.Outbound) []string {
	v := c.view.Load()
	if v == nil {
		return nil
	}
	return slices.Clone(v.plan.Members[class])
}
func (v *view) assignment(class, key, ip string) []string {
	if pin := v.plan.Pins[class][ip]; pin != "" {
		return slices.Clone(v.plan.Pairs[mihomo.PinGroupName(class, ip, pin)])
	}
	return slices.Clone(v.plan.Pairs[v.choices[mihomo.UnitName(class, key)]])
}
func (c *Controller) AssignmentForKey(class, key, ip string, _ []subscribe.Outbound) []string {
	v := c.view.Load()
	if v == nil {
		return nil
	}
	return v.assignment(class, key, ip)
}
func (c *Controller) AssignmentForIP(ip string, out []subscribe.Outbound) ([]string, bool) {
	return c.PoolAssignmentForIP(ip, "", out)
}
func inSubnet(ip, cidr string) bool {
	_, network, err := net.ParseCIDR(cidr)
	return err == nil && network.Contains(net.ParseIP(ip))
}
func (c *Controller) PoolAssignmentForIP(ip, class string, _ []subscribe.Outbound) ([]string, bool) {
	v := c.view.Load()
	if v == nil || !inSubnet(ip, v.plan.Subnet) {
		return nil, false
	}
	return v.assignment(class, mihomo.PerTerminalKey(ip, v.plan.Subnet), ip), true
}

var errDrift = errors.New("selector drift")

func (c *Controller) drift(unit string) error {
	c.retry = true
	c.retryAt = time.Time{}
	return fmt.Errorf("%w: %s", errDrift, unit)
}

func (c *Controller) UnitPool(unit string) string {
	if v := c.view.Load(); v != nil {
		if class, ok := v.plan.Units[unit]; ok {
			if class == "" {
				return "default-pool"
			}
			return class
		}
	}
	return ""
}
