// Package observability turns the local cross-border access records into a
// per-terminal path view: user → line (egress node) → target, with a
// verdict of which side is at fault. It is pure aggregation over
// xborder.Record values so it can be tested without a running gateway.
package observability

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/xborder"
)

// Verdicts reported on Result.Verdict.
const (
	VerdictOK      = "ok"      // 正常
	VerdictLine    = "line"    // 线路异常
	VerdictTarget  = "target"  // 目标异常
	VerdictPending = "pending" // 待查 (no control evidence)
	VerdictNoData  = "no_data" // 无数据
)

// Per-line, per-target and per-edge statuses.
const (
	StatusOK       = "ok"
	StatusAbnormal = "abnormal"
	StatusPending  = "pending"
	StatusNoData   = "no_data"
)

// Failure reasons. Wording shown to the operator lives in the console.
const (
	ReasonDialError  = "dial_error"  // mihomo could not dial the node
	ReasonNoResponse = "no_response" // connection hung, nothing came back
	ReasonZeroBytes  = "zero_bytes"  // closed before any byte moved
)

// Who a failing edge is blamed on.
const (
	BlameLine    = "line"
	BlameTarget  = "target"
	BlamePending = "pending"
)

const (
	// noResponseThreshold: a tracked connection that carried zero downstream
	// bytes and lived at least this long hung instead of closing quickly.
	noResponseThreshold = 10 * time.Second
	// rescueWindow: a hedge winner and the loser close on the same terminal
	// port within a couple of seconds; a confirmed success within this
	// distance of the failure means the user never saw the failure.
	rescueWindow = 10 * time.Second
	// failureListLimit caps FailureList; TotalFailures carries the full
	// count.
	failureListLimit = 100
)

// ParseWindow maps a window key to its duration.
func ParseWindow(w string) (time.Duration, error) {
	switch w {
	case "1h":
		return time.Hour, nil
	case "24h":
		return 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("unknown window %q (want 1h or 24h)", w)
}

// LineInfo is one egress line assigned to the terminal.
type LineInfo struct {
	Node string
	Pool string
	Role string // "primary" | "secondary"
}

// GroupTarget resolves a mihomo proxy-group name to the line it dispatches
// to. Dial-error records carry only the group, never the egress node.
type GroupTarget struct {
	Pool string
	Node string
}

// Assignment is the terminal's current routing: the lines expected to show
// up in a diagram (even with no traffic) and the group → line mapping.
type Assignment struct {
	Lines  []LineInfo
	Groups map[string]GroupTarget
}

// Input is everything Aggregate needs.
type Input struct {
	IP         string
	Window     string
	From, To   time.Time
	Records    []xborder.Record
	Assignment Assignment
}

// Result is the body of GET /api/observability/user.
type Result struct {
	IP      string    `json:"ip"`
	Window  string    `json:"window"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Verdict string    `json:"verdict"`
	Summary string    `json:"summary"`
	// Connections counts every record for the terminal in the window,
	// including failures and rescued failures.
	Connections int `json:"connections"`
	// Failures counts failures that actually reached the terminal (rescued
	// hedge attempts excluded). TotalFailures is the raw failure count.
	Failures      int       `json:"failures"`
	TotalFailures int       `json:"total_failures"`
	Rescued       int       `json:"rescued"`
	Lines         []Line    `json:"lines"`
	Targets       []Target  `json:"targets"`
	FailureList   []Failure `json:"failure_list"`
}

// Line is one egress node in the path diagram.
type Line struct {
	Node   string `json:"node"`
	Pool   string `json:"pool"`
	Role   string `json:"role,omitempty"`
	Status string `json:"status"`
	// Connections includes failures and rescued failures.
	Connections int `json:"connections"`
	Failures    int `json:"failures"`
	// MedianDurationMs is the median connection duration of successful
	// tracked connections (the only timing the collector has).
	MedianDurationMs int64 `json:"median_duration_ms"`
}

// Target is one destination host in the path diagram.
type Target struct {
	Host        string       `json:"host"`
	Connections int          `json:"connections"`
	Failures    int          `json:"failures"`
	Status      string       `json:"status"`
	Lines       []TargetLine `json:"lines"`
}

// TargetLine is one line→target edge.
type TargetLine struct {
	Node        string `json:"node"`
	Pool        string `json:"pool"`
	Connections int    `json:"connections"`
	Failures    int    `json:"failures"`
	Status      string `json:"status"`
	// Blame is set when the edge has failures: line | target | pending.
	Blame string `json:"blame,omitempty"`
}

// Failure is one row of the failure detail list.
type Failure struct {
	TS         string `json:"ts"`
	Host       string `json:"host"`
	Node       string `json:"node"`
	Pool       string `json:"pool"`
	Reason     string `json:"reason"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

type lineKey struct{ node, pool string }

type lineAgg struct {
	key       lineKey
	role      string
	conns     int
	failures  int
	durations []int64
}

type edgeAgg struct {
	line      lineKey
	host      string
	conns     int
	failures  int
	firstFail time.Time
	blame     string
}

type targetAgg struct {
	host     string
	conns    int
	failures int
	edges    map[lineKey]*edgeAgg
}

type successEvent struct {
	ts   time.Time
	host string
	line lineKey
}

type failEvent struct {
	rec    xborder.Record
	ts     time.Time
	host   string
	line   lineKey
	port   int
	reason string
}

// Aggregate computes the per-terminal path view.
func Aggregate(in Input) Result {
	res := Result{
		IP: in.IP, Window: in.Window, From: in.From, To: in.To,
		Lines: []Line{}, Targets: []Target{}, FailureList: []Failure{},
	}
	label := windowLabel(in.Window)

	lines := map[lineKey]*lineAgg{}
	order := []lineKey{}
	getLine := func(k lineKey, role string) *lineAgg {
		if l, ok := lines[k]; ok {
			if l.role == "" && role != "" {
				l.role = role
			}
			return l
		}
		l := &lineAgg{key: k, role: role}
		lines[k] = l
		order = append(order, k)
		return l
	}
	for _, li := range in.Assignment.Lines {
		if li.Node == "" {
			continue
		}
		getLine(lineKey{li.Node, li.Pool}, li.Role)
	}
	poolPrimary := map[string]string{}
	for _, li := range in.Assignment.Lines {
		if li.Role == "primary" && li.Pool != "" {
			if _, ok := poolPrimary[li.Pool]; !ok {
				poolPrimary[li.Pool] = li.Node
			}
		}
	}
	targets := map[string]*targetAgg{}
	getTarget := func(host string) *targetAgg {
		if t, ok := targets[host]; ok {
			return t
		}
		t := &targetAgg{host: host, edges: map[lineKey]*edgeAgg{}}
		targets[host] = t
		return t
	}

	var fails []failEvent
	var okEvents []successEvent
	var medians = map[lineKey][]int64{}

	for _, r := range in.Records {
		if r.Src.IP != in.IP {
			continue
		}
		ts, err := xborder.ParseTS(r.TS)
		if err != nil {
			continue
		}
		if ts.Before(in.From) || ts.After(in.To) {
			continue
		}
		host := targetHost(r)
		node, pool := resolveNode(r, in.Assignment, poolPrimary)
		lk := lineKey{node, pool}
		res.Connections++
		if node != "" {
			getLine(lk, "")
		}

		tg := getTarget(host)
		tg.conns++
		if node != "" {
			e := tg.edges[lk]
			if e == nil {
				e = &edgeAgg{line: lk, host: host}
				tg.edges[lk] = e
			}
			e.conns++
			lines[lk].conns++
		}

		if reason := failureReason(r); reason != "" {
			fails = append(fails, failEvent{rec: r, ts: ts, host: host, line: lk, port: r.Src.Port, reason: reason})
			continue
		}
		if isConfirmedSuccess(r) {
			okEvents = append(okEvents, successEvent{ts: ts, host: host, line: lk})
			if node != "" && r.Conn.DurationMs >= 0 {
				medians[lk] = append(medians[lk], r.Conn.DurationMs)
			}
		}
	}

	// Hedge rescue: a confirmed success on the same terminal port for the
	// same host shortly after a failure means the forwarder raced an
	// alternative and the user never saw the failure.
	res.TotalFailures = len(fails)
	rescued := make([]bool, len(fails))
	// Rescue pairs on the same terminal port, which only the raw records
	// carry.
	type okPort struct {
		ts   time.Time
		host string
		port int
	}
	var okPorts []okPort
	for _, r := range in.Records {
		if r.Src.IP != in.IP || !isConfirmedSuccess(r) {
			continue
		}
		ts, err := xborder.ParseTS(r.TS)
		if err != nil || ts.Before(in.From) || ts.After(in.To) {
			continue
		}
		okPorts = append(okPorts, okPort{ts: ts, host: targetHost(r), port: r.Src.Port})
	}
	for i, f := range fails {
		for _, ok := range okPorts {
			if ok.host != f.host || ok.port != f.port {
				continue
			}
			d := ok.ts.Sub(f.ts)
			if d < 0 {
				d = -d
			}
			if d <= rescueWindow {
				rescued[i] = true
				res.Rescued++
				break
			}
		}
	}

	// Real failures: count per line/edge/target and keep for the detail list.
	var counted []failEvent
	for i, f := range fails {
		if rescued[i] {
			continue
		}
		counted = append(counted, f)
		res.Failures++
		tg := targets[f.host]
		tg.failures++
		if f.line.node != "" {
			l := lines[f.line]
			l.failures++
			e := tg.edges[f.line]
			e.failures++
			if e.firstFail.IsZero() || f.ts.Before(e.firstFail) {
				e.firstFail = f.ts
			}
		}
	}

	// Attribute every failing edge using only evidence after its first
	// failure in the window.
	for _, tg := range targets {
		for lk, e := range tg.edges {
			if e.failures == 0 {
				continue
			}
			targetControl := false // same target succeeded on another line
			lineControl := false   // same line succeeded for another target
			for _, ok := range okEvents {
				if !ok.ts.After(e.firstFail) {
					continue
				}
				if ok.host == tg.host && ok.line != lk {
					targetControl = true
				}
				if ok.line == lk && ok.host != tg.host {
					lineControl = true
				}
			}
			switch {
			case targetControl:
				e.blame = BlameLine
			case lineControl:
				e.blame = BlameTarget
			default:
				e.blame = BlamePending
			}
		}
	}

	// Build Lines.
	lineStatus := map[lineKey]string{}
	for _, lk := range order {
		l := lines[lk]
		st := StatusOK
		anyLineBlame, anyPending := false, false
		for _, tg := range targets {
			if e := tg.edges[lk]; e != nil && e.failures > 0 {
				switch e.blame {
				case BlameLine:
					anyLineBlame = true
				case BlamePending:
					anyPending = true
				}
			}
		}
		switch {
		case l.conns == 0 && l.failures == 0:
			st = StatusNoData
		case l.failures == 0:
			st = StatusOK
		case anyLineBlame:
			st = StatusAbnormal
		case anyPending:
			st = StatusPending
		default:
			st = StatusOK // all failures blamed on targets
		}
		lineStatus[lk] = st
		res.Lines = append(res.Lines, Line{
			Node: lk.node, Pool: lk.pool, Role: l.role, Status: st,
			Connections: l.conns, Failures: l.failures,
			MedianDurationMs: median(medians[lk]),
		})
	}

	// Build Targets.
	targetStatus := map[string]string{}
	for _, tg := range targets {
		st := StatusOK
		anyTargetBlame, anyPending, unknownNodeFail := false, false, false
		for _, e := range tg.edges {
			if e.failures == 0 {
				continue
			}
			switch e.blame {
			case BlameTarget:
				anyTargetBlame = true
			case BlamePending:
				anyPending = true
			}
		}
		for _, f := range counted {
			if f.host == tg.host && f.line.node == "" {
				unknownNodeFail = true
			}
		}
		switch {
		case tg.failures == 0:
			st = StatusOK
		case anyTargetBlame:
			st = StatusAbnormal
		case anyPending || unknownNodeFail:
			st = StatusPending
		default:
			st = StatusOK // all failures blamed on lines
		}
		targetStatus[tg.host] = st
		tv := Target{Host: tg.host, Connections: tg.conns, Failures: tg.failures, Status: st}
		for lk, e := range tg.edges {
			es := StatusOK
			if e.failures > 0 {
				if e.blame == BlamePending {
					es = StatusPending
				} else {
					es = StatusAbnormal
				}
			}
			tv.Lines = append(tv.Lines, TargetLine{
				Node: lk.node, Pool: lk.pool, Connections: e.conns, Failures: e.failures,
				Status: es, Blame: e.blame,
			})
		}
		sort.Slice(tv.Lines, func(i, j int) bool {
			if tv.Lines[i].Failures != tv.Lines[j].Failures {
				return tv.Lines[i].Failures > tv.Lines[j].Failures
			}
			if tv.Lines[i].Connections != tv.Lines[j].Connections {
				return tv.Lines[i].Connections > tv.Lines[j].Connections
			}
			return tv.Lines[i].Node < tv.Lines[j].Node
		})
		res.Targets = append(res.Targets, tv)
	}
	sort.Slice(res.Targets, func(i, j int) bool {
		a, b := res.Targets[i], res.Targets[j]
		if a.Failures != b.Failures {
			return a.Failures > b.Failures
		}
		if a.Connections != b.Connections {
			return a.Connections > b.Connections
		}
		return a.Host < b.Host
	})

	// Failure detail list: newest first.
	sort.SliceStable(counted, func(i, j int) bool { return counted[i].ts.After(counted[j].ts) })
	for _, f := range counted {
		if len(res.FailureList) >= failureListLimit {
			break
		}
		res.FailureList = append(res.FailureList, Failure{
			TS: f.rec.TS, Host: f.host, Node: f.line.node, Pool: f.line.pool,
			Reason: f.reason, Error: f.rec.Result.Error, DurationMs: f.rec.Conn.DurationMs,
		})
	}

	res.Verdict, res.Summary = verdict(&res, label, lineStatus, targetStatus, okEvents, counted, targets)
	return res
}

func targetHost(r xborder.Record) string {
	h := r.Dst.Host
	if h == "" {
		h = r.Dst.SniffHost
	}
	if h == "" {
		h = r.Dst.IP
	}
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if h == "" {
		return "未知目标"
	}
	return h
}

func resolveNode(r xborder.Record, a Assignment, poolPrimary map[string]string) (node, pool string) {
	if r.Egress.Node != "" {
		pool = r.Route.Pool
		if pool == "" {
			for _, li := range a.Lines {
				if li.Node == r.Egress.Node {
					pool = li.Pool
					break
				}
			}
		}
		return r.Egress.Node, pool
	}
	// Dial errors carry only the proxy group that failed.
	if g, ok := a.Groups[r.Route.Group]; ok && g.Node != "" {
		p := g.Pool
		if p == "" {
			p = r.Route.Pool
		}
		return g.Node, p
	}
	p := r.Route.Pool
	if p != "" {
		return poolPrimary[p], p
	}
	return "", ""
}

// failureReason returns "" for records that are not definite failures.
// Log-only closes carry zero bytes by construction (unknown traffic) and
// must not be classified as failures.
func failureReason(r xborder.Record) string {
	if r.Event == xborder.EventDialError {
		return ReasonDialError
	}
	if r.Event != xborder.EventClose || !r.Collect.Tracked || r.Traffic == nil {
		return ""
	}
	if r.Traffic.DownBytes > 0 {
		return ""
	}
	if r.Conn.DurationMs >= noResponseThreshold.Milliseconds() {
		return ReasonNoResponse
	}
	return ReasonZeroBytes
}

func isConfirmedSuccess(r xborder.Record) bool {
	return r.Event == xborder.EventClose && r.Collect.Tracked && r.Traffic != nil && r.Traffic.DownBytes > 0
}

func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]int64(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func windowLabel(w string) string {
	switch w {
	case "1h":
		return "1 小时"
	case "24h":
		return "24 小时"
	}
	return w
}

func verdict(res *Result, label string, lineStatus map[lineKey]string, targetStatus map[string]string,
	okEvents []successEvent, counted []failEvent, targets map[string]*targetAgg) (string, string) {
	if res.Connections == 0 {
		return VerdictNoData, fmt.Sprintf("近 %s没有该终端的跨境连接。", label)
	}
	if res.Failures == 0 {
		s := fmt.Sprintf("近 %s %d 条连接全部正常。", label, res.Connections)
		if res.Rescued > 0 {
			s += fmt.Sprintf("另有 %d 次尝试失败已被备用线路自动绕开。", res.Rescued)
		}
		return VerdictOK, s
	}

	var badLines []Line
	for _, l := range res.Lines {
		if l.Status == StatusAbnormal {
			badLines = append(badLines, l)
		}
	}
	sort.Slice(badLines, func(i, j int) bool { return badLines[i].Failures > badLines[j].Failures })
	if len(badLines) > 0 {
		top := badLines[0]
		if len(badLines) == 1 {
			// Name a control line that still reached one of the failing targets.
			ctrl := ""
			for _, f := range counted {
				if f.line.node != top.Node || f.line.pool != top.Pool {
					continue
				}
				for _, ok := range okEvents {
					if ok.host == f.host && ok.line.node != top.Node && ok.ts.After(f.ts) {
						ctrl = ok.line.node
						break
					}
				}
				if ctrl != "" {
					break
				}
			}
			if ctrl != "" {
				return VerdictLine, fmt.Sprintf("近 %s %d 次失败都走线路 %s；同样的目标走线路 %s 正常。", label, top.Failures, top.Node, ctrl)
			}
			return VerdictLine, fmt.Sprintf("近 %s %d 次失败都走线路 %s。", label, top.Failures, top.Node)
		}
		return VerdictLine, fmt.Sprintf("近 %s %d 次失败集中在 %d 条线路，其中 %s 失败 %d 次。",
			label, res.Failures, len(badLines), top.Node, top.Failures)
	}

	var badTargets []Target
	for _, t := range res.Targets {
		if t.Status == StatusAbnormal {
			badTargets = append(badTargets, t)
		}
	}
	if len(badTargets) > 0 {
		top := badTargets[0]
		if len(badTargets) == 1 {
			// Name the line that still worked for other targets.
			ctrl := ""
			for _, f := range counted {
				if f.host != top.Host {
					continue
				}
				for _, ok := range okEvents {
					if ok.line == f.line && ok.host != top.Host && ok.ts.After(f.ts) {
						ctrl = f.line.node
						break
					}
				}
				if ctrl != "" {
					break
				}
			}
			if ctrl != "" {
				return VerdictTarget, fmt.Sprintf("近 %s %d 次失败都指向 %s；线路 %s 访问其他目标正常。", label, top.Failures, top.Host, ctrl)
			}
			return VerdictTarget, fmt.Sprintf("近 %s %d 次失败都指向 %s。", label, top.Failures, top.Host)
		}
		return VerdictTarget, fmt.Sprintf("近 %s %d 次失败集中在 %d 个目标，其中 %s 失败 %d 次。",
			label, res.Failures, len(badTargets), top.Host, top.Failures)
	}

	// No control evidence either way.
	top := res.FailureList[0]
	if top.Node != "" {
		return VerdictPending, fmt.Sprintf("近 %s %d 次失败都走线路 %s → %s，缺少对照记录，待查。", label, res.Failures, top.Node, top.Host)
	}
	return VerdictPending, fmt.Sprintf("近 %s %d 次失败集中在 %s，缺少对照记录，待查。", label, res.Failures, top.Host)
}
