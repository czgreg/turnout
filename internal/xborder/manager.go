package xborder

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

// Manager owns the running collector, the always-on local record store and
// the optional syslog sender, and swaps them when the xborder_log config
// changes, without restarting turnout-gateway.
//
// Restarting the gateway to apply a log setting would be the simpler path
// (it is what PUT /api/node/signal does), but a restart withdraws the
// watchdog's liveness address until it re-qualifies; with auto_failover on,
// the firewall would drop the whole office back to direct routing for that
// window. A logging knob must not be able to do that.
type Manager struct {
	base Options // APIAddr, Secret, Hostname, Pools, LocalDir; Emit/PollInterval are set per run

	mu       sync.Mutex
	rootCtx  context.Context
	cfg      config.XBorderLogConfig // effective config (defaults applied)
	sender   *SyslogSender
	sendStop func() // cancels and waits for the sender
	coll     *Collector
	collStop func()
	poll     time.Duration // collector interval of the running collector
	since    time.Time

	seq atomic.Uint64
	// sendMu guards cur (the sender the collector currently emits into) and
	// local (the always-on record store). Separate from mu so Apply can wait
	// for goroutines that emit.
	sendMu sync.RWMutex
	cur    *SyslogSender
	local  *LocalStore
}

// NewManager builds a manager. base supplies the mihomo clash-api address
// and secret, the hostname, the configured pool names, and the directory
// for the local record copy.
func NewManager(base Options) *Manager {
	return &Manager{base: base}
}

// Start applies cfg under ctx; later Apply calls reuse ctx. Errors are
// only possible for configs that failed validation.
func (m *Manager) Start(ctx context.Context, cfg config.XBorderLogConfig) error {
	m.mu.Lock()
	m.rootCtx = ctx
	m.mu.Unlock()
	if err := m.Apply(cfg); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !cfg.Enabled && m.local != nil {
		slog.Info("xborder: local record store active (syslog disabled)",
			"dir", m.base.LocalDir, "retain_days", m.local.RetainDays())
	}
	return nil
}

// LocalDir is the directory the always-on local record copy is written to
// ("" when local recording is not configured).
func (m *Manager) LocalDir() string {
	if m.base.LocalDir == "" {
		return ""
	}
	return m.base.LocalDir
}

// Apply makes the running state match cfg. Records queued for the old
// server are handed to the new sender, so changing the address does not
// lose the backlog. The collector restarts only when its poll interval
// changes — a restart forgets which short connections were still waiting
// for a sample.
//
// The collector and local record store run regardless of cfg.Enabled: the
// local copy is the baseline, syslog is the optional remote sink.
func (m *Manager) Apply(cfg config.XBorderLogConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rootCtx == nil {
		m.cfg = cfg
		return nil
	}

	eff := cfg.WithDefaults()
	var next *SyslogSender
	if cfg.Enabled {
		s, err := NewSyslogSender(SyslogConfig{
			Address: eff.Address, Framing: eff.Framing, Facility: eff.Facility,
			AppName: eff.AppName, Hostname: m.base.Hostname, QueueSize: eff.QueueSize,
		})
		if err != nil {
			return err
		}
		next = s
	}

	// Always-on local copy: (re)open when retention changed, and never
	// depend on whether a syslog server is configured.
	if m.base.LocalDir != "" && (m.local == nil || m.local.RetainDays() != eff.RetainDays) {
		ls, err := NewLocalStore(m.base.LocalDir, eff.RetainDays, nil)
		if err != nil {
			slog.Error("xborder: local record store unavailable", "dir", m.base.LocalDir, "err", err)
		}
		m.sendMu.Lock()
		old := m.local
		m.local = ls
		m.sendMu.Unlock()
		if old != nil {
			old.Close()
		}
	}

	active := eff.Enabled || m.local != nil
	collectorChange := !active || m.coll == nil || eff.PollInterval != m.poll
	if collectorChange && m.collStop != nil {
		m.collStop()
		m.coll, m.collStop = nil, nil
	}

	// Point the collector at the new sender first. emit holds sendMu while
	// it writes, so once the swap returns nothing can still be writing into
	// the old queue. Then stop the old sender (it flushes for up to 2s to
	// its own server) and move what it still holds into the new one.
	m.sendMu.Lock()
	m.cur = next
	m.sendMu.Unlock()
	var backlog []Record
	if m.sendStop != nil {
		m.sendStop()
		backlog = m.sender.Drain()
		m.sender, m.sendStop = nil, nil
	}

	wasEnabled := m.cfg.Enabled
	m.cfg = eff
	if !eff.Enabled {
		if len(backlog) > 0 {
			slog.Warn("xborder: syslog disabled; discarding unsent records", "count", len(backlog))
		}
		if wasEnabled {
			slog.Info("xborder: syslog disabled; local recording continues")
		}
		m.since = time.Time{}
	} else {
		for _, r := range backlog {
			next.Enqueue(r)
		}
		m.sender = next
		m.sendStop = run(m.rootCtx, next.Run)
		if !wasEnabled || m.since.IsZero() {
			m.since = time.Now()
		}
		slog.Info("xborder: syslog shipping enabled", "addr", eff.Address, "framing", eff.Framing,
			"facility", eff.Facility, "poll_interval", eff.PollInterval, "carried_over", len(backlog))
	}

	if active && m.coll == nil {
		o := m.base
		o.PollInterval = eff.PollInterval
		o.Emit = m.emit
		o.Seq = &m.seq
		m.coll = NewCollector(o)
		m.poll = eff.PollInterval
		m.collStop = run(m.rootCtx, m.coll.Run)
	}
	return nil
}

func (m *Manager) emit(r Record) {
	m.sendMu.RLock()
	defer m.sendMu.RUnlock()
	if m.local != nil {
		_ = m.local.Append(r) // logs its own write errors, rate is low
	}
	if m.cur != nil {
		m.cur.Enqueue(r) // never blocks
	}
}

// run starts fn in a goroutine under a child of ctx and returns a func that
// cancels it and waits for it to return.
func run(ctx context.Context, fn func(context.Context)) func() {
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(cctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// LocalStatus describes the always-on local record store.
type LocalStatus struct {
	Dir        string `json:"dir,omitempty"`
	RetainDays int    `json:"retain_days,omitempty"`
	Written    uint64 `json:"written"`
	LastError  string `json:"last_error,omitempty"`
}

// Status is what GET /api/xborder-log reports about the running sink.
type Status struct {
	// Running reports the syslog sender; local recording is always on and
	// is described by Local.
	Running bool `json:"running"`
	// Since is when syslog shipping was last turned on in this process.
	Since *time.Time `json:"since,omitempty"`
	// Seq is the last record number handed out; a receiver comparing it to
	// the last seq it stored can see how far behind it is.
	Seq uint64 `json:"seq"`
	SenderStatus
	Local LocalStatus `json:"local"`
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{Seq: m.seq.Load()}
	if m.sender != nil {
		st.Running = true
		st.Since = timePtr(m.since)
		st.SenderStatus = m.sender.Status()
	}
	m.sendMu.RLock()
	l := m.local
	m.sendMu.RUnlock()
	if l != nil {
		st.Local = LocalStatus{
			Dir: l.Dir(), RetainDays: l.RetainDays(), Written: l.Written(), LastError: l.LastError(),
		}
	}
	return st
}
