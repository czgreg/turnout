package xborder

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultLocalDir is where the collector always keeps its local copy of
	// records, whether or not a syslog server is configured. systemd's
	// ReadWritePaths already covers /var/lib/turnout.
	DefaultLocalDir = "/var/lib/turnout/xborder"
	// DefaultRetainDays is how many days of local records are kept.
	DefaultRetainDays = 7

	localFilePrefix = "xborder-"
	localFileSuffix = ".jsonl"
	localDateLayout = "2006-01-02"
)

// LocalStore appends every record as one JSON line to a per-day file
// <dir>/xborder-YYYY-MM-DD.jsonl and prunes files older than retainDays.
// Closing the store is cheap; writes go straight to the file (no buffer),
// so a crash loses at most the record being written.
type LocalStore struct {
	dir        string
	retainDays int
	now        func() time.Time

	mu      sync.Mutex
	day     string
	f       *os.File
	written atomic.Uint64
	lastErr atomic.Value // string
}

// NewLocalStore opens dir (creating it), prunes old day files and opens
// today's file. retainDays <= 0 selects DefaultRetainDays.
func NewLocalStore(dir string, retainDays int, now func() time.Time) (*LocalStore, error) {
	if now == nil {
		now = time.Now
	}
	if retainDays <= 0 {
		retainDays = DefaultRetainDays
	}
	if dir == "" {
		return nil, fmt.Errorf("xborder local store: empty dir")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("xborder local store: %w", err)
	}
	s := &LocalStore{dir: dir, retainDays: retainDays, now: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now())
	if err := s.openDayLocked(now()); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *LocalStore) RetainDays() int { return s.retainDays }
func (s *LocalStore) Dir() string     { return s.dir }
func (s *LocalStore) Written() uint64 { return s.written.Load() }

func (s *LocalStore) LastError() string {
	if v := s.lastErr.Load(); v != nil {
		if str, ok := v.(string); ok {
			return str
		}
	}
	return ""
}

func (s *LocalStore) dayFile(t time.Time) string {
	return filepath.Join(s.dir, localFilePrefix+t.Format(localDateLayout)+localFileSuffix)
}

// openDayLocked switches to t's file when the day changed, pruning first so
// a long-running process keeps the retention window without a cron job.
func (s *LocalStore) openDayLocked(t time.Time) error {
	d := t.Format(localDateLayout)
	if s.f != nil && s.day == d {
		return nil
	}
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	f, err := os.OpenFile(s.dayFile(t), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("xborder local store: open: %w", err)
	}
	s.f, s.day = f, d
	s.pruneLocked(t)
	return nil
}

// pruneLocked deletes xborder-YYYY-MM-DD.jsonl files whose day is older than
// today - (retainDays - 1), so a retain of 7 keeps today and the 6 days
// before it. Other files in dir are never touched.
func (s *LocalStore) pruneLocked(t time.Time) {
	today := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
	cutoff := today.AddDate(0, 0, -(s.retainDays - 1))
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, localFilePrefix) || !strings.HasSuffix(name, localFileSuffix) {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, localFilePrefix), localFileSuffix)
		d, err := time.ParseInLocation(localDateLayout, mid, time.Local)
		if err != nil {
			continue
		}
		if d.Before(cutoff) {
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
				slog.Warn("xborder: prune local record failed", "file", name, "err", err)
			}
		}
	}
}

// Append writes r as one JSON line. Errors are recorded in LastError and
// returned; the collector keeps running so a transient disk problem does
// not stop syslog shipping.
func (s *LocalStore) Append(r Record) error {
	line, err := json.Marshal(r)
	if err != nil {
		s.setErr(err)
		return err
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if err := s.openDayLocked(now); err != nil {
		s.setErr(err)
		return err
	}
	if _, err := s.f.Write(line); err != nil {
		s.setErr(err)
		return fmt.Errorf("xborder local store: write: %w", err)
	}
	s.written.Add(1)
	return nil
}

func (s *LocalStore) setErr(err error) {
	s.lastErr.Store(err.Error())
	slog.Warn("xborder: local record write failed", "err", err)
}

func (s *LocalStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	s.day = ""
	return err
}

// ReadLocal streams records from dir whose ts falls in [from, to] to fn, in
// file order (day order, then append order). Day files outside the range
// are not opened; corrupt lines are skipped. Returns the number of records
// passed to fn.
func ReadLocal(dir string, from, to time.Time, fn func(Record)) (int, error) {
	if dir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	// A record's file is named by the local day it was appended, which is
	// the local day of its ts; include one day of slack on each side for
	// clock adjustments.
	lo := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
	hi := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, 1)
	var files []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, localFilePrefix) || !strings.HasSuffix(name, localFileSuffix) {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, localFilePrefix), localFileSuffix)
		d, err := time.ParseInLocation(localDateLayout, mid, time.Local)
		if err != nil || d.Before(lo) || d.After(hi) {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	sort.Strings(files)
	n := 0
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue // pruned between ReadDir and open
			}
			return n, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		for sc.Scan() {
			b := sc.Bytes()
			if len(b) == 0 || b[0] != '{' {
				continue
			}
			var r Record
			if json.Unmarshal(b, &r) != nil {
				continue
			}
			t, err := ParseTS(r.TS)
			if err != nil {
				continue
			}
			if t.Before(from) || t.After(to) {
				continue
			}
			if fn != nil {
				fn(r)
			}
			n++
		}
		f.Close()
	}
	return n, nil
}
