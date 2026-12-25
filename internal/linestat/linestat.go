// Package linestat is the wire format of the forwarder's line report. It has
// no engine dependency, so the control program can decode a report without
// linking the engine.
package linestat

import "time"

// Path is where the forwarder serves the report on the engine's management
// listener. The stock engine answers 404 there.
const Path = "/turnout/lines"

type Snapshot struct {
	Mode      string            `json:"mode"`
	Forwarder string            `json:"forwarder"`
	Engine    string            `json:"engine"`
	Reloads   int64             `json:"reloads"`
	At        time.Time         `json:"at"`
	Members   map[string]Member `json:"members"`
	Groups    map[string]Group  `json:"groups"`
}

// Member counts are cumulative since the forwarder started. Latencies are
// over the member's most recent connections, in milliseconds; zero means no
// sample yet.
type Member struct {
	Dials     int64 `json:"dials"`
	DialFails int64 `json:"dial_fails"`
	// Lead is how many client connections preferred this member.
	Lead int64 `json:"lead"`
	// A verdict is reached only when the other member of the group gave a
	// result for the same connection: OK answered first, Slow answered late,
	// Dead failed or stayed silent while the other member answered.
	OK   int64 `json:"ok"`
	Slow int64 `json:"slow"`
	Dead int64 `json:"dead"`
	// NoResponse counts connections that ended before any reply and had no
	// second member to compare against.
	NoResponse int64 `json:"no_response"`
	// Hedges counts connections on which this member, as the preferred one,
	// had the other member brought in.
	Hedges int64 `json:"hedges"`
	// Reaped counts connections that were closed because they were waiting
	// on this member after it died.
	Reaped int64 `json:"reaped"`
	// WouldHedge is the observe-mode count of connections that exceeded the
	// delay hedging would have used.
	WouldHedge int64 `json:"would_hedge"`

	DialP50  float64 `json:"dial_p50_ms"`
	DialP99  float64 `json:"dial_p99_ms"`
	FirstP50 float64 `json:"first_p50_ms"`
	FirstP99 float64 `json:"first_p99_ms"`
	Samples  int     `json:"samples"`

	// AvoidedAt is when real traffic last put this member aside. Each group
	// applies its own hold time from that moment.
	AvoidedAt *time.Time `json:"avoided_at,omitempty"`
	LastOK    *time.Time `json:"last_ok,omitempty"`
	LastDead  *time.Time `json:"last_dead,omitempty"`
}

type Group struct {
	Now         string `json:"now"`
	Conns       int64  `json:"conns"`
	HedgedDials int64  `json:"hedged_dials"`
	HedgedFirst int64  `json:"hedged_first"`
	AltWon      int64  `json:"alt_won"`
	BothDead    int64  `json:"both_dead"`
	Unhedged    int64  `json:"unhedged"`
	// Distress is set while consecutive connections failed on both members
	// with no success in between.
	Distress *Distress `json:"distress,omitempty"`
}

type Distress struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
	// Count is the number of consecutive connections that failed on both
	// members; Destinations is how many distinct destinations they targeted.
	Count        int `json:"count"`
	Destinations int `json:"destinations"`
}

// A pair is in distress when this many consecutive client connections, to at
// least this many destinations, failed on both of its lines, and the latest
// failure is still fresh at the snapshot time.
const (
	DistressConns = 3
	DistressDests = 2
	DistressFresh = 15 * time.Second
)

// AvoidedShown is how long a line stays listed after real traffic put it
// aside.
const AvoidedShown = 30 * time.Minute

// Active reports whether d still describes failures happening at the snapshot
// time at. The controller uses it to decide whether to rescue a pair, and the
// sampler uses it to report how many pairs are distressed now.
func (d *Distress) Active(at time.Time) bool {
	return d != nil && d.Count >= DistressConns && d.Destinations >= DistressDests && at.Sub(d.Last) <= DistressFresh
}

// AvoidedWithin reports whether real traffic put m aside within window before at.
func (m Member) AvoidedWithin(at time.Time, window time.Duration) bool {
	return m.AvoidedAt != nil && at.Sub(*m.AvoidedAt) < window
}
