package xborder

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

func day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, time.Local)
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestLocalStoreWritesDailyFiles(t *testing.T) {
	dir := t.TempDir()
	now := day(time.Date(2026, 12, 25, 14, 0, 0, 0, time.Local))
	s, err := NewLocalStore(dir, 0, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, seq := range []uint64{1, 2} {
		r := Record{Schema: Schema, Event: EventClose, Seq: seq, TS: fmtTS(now), Src: SrcFields{IP: "10.0.0.5", Port: 50000 + int(seq)}}
		if err := s.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	lines := readLines(t, filepath.Join(dir, "xborder-2026-12-25.jsonl"))
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	var r Record
	if err := json.Unmarshal([]byte(lines[1]), &r); err != nil {
		t.Fatal(err)
	}
	if r.Seq != 2 || r.Src.IP != "10.0.0.5" || r.Schema != Schema {
		t.Errorf("round-trip record = %+v", r)
	}
	if s.Written() != 2 {
		t.Errorf("Written() = %d, want 2", s.Written())
	}
	// Default retention is applied when retainDays <= 0.
	if s.RetainDays() != DefaultRetainDays {
		t.Errorf("RetainDays() = %d, want %d", s.RetainDays(), DefaultRetainDays)
	}
}

func TestLocalStoreRotatesAtDayChange(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 25, 23, 59, 0, 0, time.Local)
	s, err := NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Append(Record{Seq: 1, TS: fmtTS(now)}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute) // 00:01 next day
	if err := s.Append(Record{Seq: 2, TS: fmtTS(now)}); err != nil {
		t.Fatal(err)
	}
	if n := len(readLines(t, filepath.Join(dir, "xborder-2026-12-25.jsonl"))); n != 1 {
		t.Errorf("day-1 file has %d lines, want 1", n)
	}
	if n := len(readLines(t, filepath.Join(dir, "xborder-2026-12-26.jsonl"))); n != 1 {
		t.Errorf("day-2 file has %d lines, want 1", n)
	}
}

func TestLocalStorePrunesOldFiles(t *testing.T) {
	dir := t.TempDir()
	now := day(time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local))
	mk := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// retain 7 days keeps today and the previous 6 days (Dec 19..25).
	keep := []string{"xborder-2026-12-25.jsonl", "xborder-2026-12-19.jsonl", "unrelated.txt", "xborder-notadate.jsonl"}
	drop := []string{"xborder-2026-12-18.jsonl", "xborder-2026-11-01.jsonl"}
	for _, n := range append(append([]string{}, keep...), drop...) {
		mk(n)
	}
	s, err := NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range keep {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s must be kept: %v", n, err)
		}
	}
	for _, n := range drop {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s must be pruned", n)
		}
	}
}

func TestLocalStorePrunesOnDayRollover(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 25, 23, 59, 0, 0, time.Local)
	old := filepath.Join(dir, "xborder-2026-12-19.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// On Dec 25, Dec 19 is the oldest retained day (today..today-6) and
	// kept. Roll to Dec 26: Dec 19 drops out of the window and is pruned.
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("Dec 19 should still be kept on Dec 25: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "xborder-2026-12-18.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if err := s.Append(Record{Seq: 1, TS: fmtTS(now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("Dec 19 should be pruned after rolling to Dec 26")
	}
}

func TestReadLocalFiltersWindow(t *testing.T) {
	dir := t.TempDir()
	now := day(time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local))
	s, err := NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	recs := []Record{
		{Seq: 1, TS: fmtTS(now.Add(-2 * time.Hour))},
		{Seq: 2, TS: fmtTS(now.Add(-30 * time.Minute))},
		{Seq: 3, TS: fmtTS(now.Add(-5 * time.Minute))},
		{Seq: 4, TS: fmtTS(now.Add(30 * time.Minute))}, // future (clock skew / after `to`)
	}
	for _, r := range recs {
		if err := s.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	// A corrupt line must be skipped, not fail the whole read.
	f, _ := os.OpenFile(filepath.Join(dir, "xborder-2026-12-25.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("not json\n")
	f.Close()

	var got []uint64
	n, err := ReadLocal(dir, now.Add(-time.Hour), now, func(r Record) { got = append(got, r.Seq) })
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("ReadLocal = %d %v, want seq 2,3", n, got)
	}
}

func TestReadLocalSpansMidnight(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 25, 0, 30, 0, 0, time.Local)
	s, err := NewLocalStore(dir, 7, func() time.Time { return now.Add(-45 * time.Minute) })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Record{Seq: 1, TS: fmtTS(now.Add(-45 * time.Minute))}); err != nil { // Dec 24 23:45
		t.Fatal(err)
	}
	s.Close()
	s2, err := NewLocalStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Append(Record{Seq: 2, TS: fmtTS(now.Add(-10 * time.Minute))}); err != nil { // Dec 25 00:20
		t.Fatal(err)
	}
	s2.Close()
	var got []uint64
	_, err = ReadLocal(dir, now.Add(-time.Hour), now, func(r Record) { got = append(got, r.Seq) })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("midnight read = %v, want [1 2]", got)
	}
}

func TestManagerRecordsLocallyWithoutSyslog(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	m := NewManager(Options{APIAddr: "127.0.0.1:1", Hostname: "gw", LocalDir: dir})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// xborder_log disabled (no syslog sink): local recording must still run.
	if err := m.Start(ctx, config.XBorderLogConfig{}); err != nil {
		t.Fatal(err)
	}
	defer m.Apply(config.XBorderLogConfig{})
	if m.coll == nil {
		t.Fatal("collector must run for local recording even when syslog is disabled")
	}
	m.emit(Record{Schema: Schema, Event: EventClose, Seq: 7, TS: fmtTS(now), Src: SrcFields{IP: "10.0.0.9"}})

	st := m.Status()
	if st.Running {
		t.Errorf("syslog status must stay not-running: %+v", st)
	}
	if st.Local.Written != 1 || st.Local.RetainDays != DefaultRetainDays || st.Local.Dir != dir {
		t.Errorf("local status = %+v", st.Local)
	}
	var got []uint64
	if _, err := ReadLocal(dir, now.Add(-time.Minute), now.Add(time.Minute), func(r Record) { got = append(got, r.Seq) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 7 {
		t.Errorf("local records = %v, want [7]", got)
	}
}

func TestManagerLocalAndSyslogBothReceive(t *testing.T) {
	dir := t.TempDir()
	srv := listen(t)
	m := NewManager(Options{APIAddr: "127.0.0.1:1", Hostname: "gw", LocalDir: dir})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.XBorderLogConfig{Enabled: true, Address: srv.Addr().String(), RetainDays: 3}
	if err := m.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	m.emit(Record{Schema: Schema, Event: EventClose, Seq: 11, TS: fmtTS(time.Now())})
	if st := m.Status(); st.Local.RetainDays != 3 {
		t.Errorf("retain days = %d, want 3 from config", st.Local.RetainDays)
	}
	c := accept(t, srv)
	defer c.Close()
	// Drain one syslog line so the sender flushes; local file must have the record too.
	buf := make([]byte, 4096)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(buf); err != nil {
		t.Fatalf("syslog read: %v", err)
	}
	var got []uint64
	if _, err := ReadLocal(dir, time.Now().Add(-time.Minute), time.Now().Add(time.Minute), func(r Record) { got = append(got, r.Seq) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 11 {
		t.Errorf("local records = %v, want [11]", got)
	}
}
