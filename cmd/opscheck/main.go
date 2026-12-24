// Command opscheck reads recent turnout-healthwatch samples and judges
// whether the node is operating as expected: the forwarder is reporting in
// the configured mode, health checks and the watchdog are green, the pool
// and DNS are up, the rendered engine config is intact, and resources are
// within bounds.
//
// It is read-only: it reads health-*.jsonl under --dir (default
// /var/lib/turnout/health) and appends one verdict line to
// ops-YYYY-MM-DD.jsonl there. No API session, credentials or config are
// needed, because turnout-healthwatch already collects all of it once a
// minute.
//
// Exit status: 0 pass or warn, 1 fail, 2 usage or read/write error.
//
// Usage:
//
//	turnout-opscheck [--dir /var/lib/turnout/health] [--window 15m]
//	                 [--expect-mode off] [--expect-forwarder a69f439]
//	                 [--json] [--no-write]
//
// OPSCHECK_EXPECT_MODE, OPSCHECK_EXPECT_FORWARDER and
// OPSCHECK_EXPECT_TAKEOVER (default 1) supply the defaults of the matching
// flags; deploy/node/turnout-opscheck.service loads them from
// /etc/turnout/opscheck.env.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("turnout-opscheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "/var/lib/turnout/health", "directory holding healthwatch health-*.jsonl records")
	outDir := fs.String("out", "", "directory for ops-*.jsonl verdicts (default: --dir)")
	window := fs.Duration("window", 15*time.Minute, "how far back to read healthwatch samples")
	minSamples := fs.Int("min-samples", 5, "fewer samples than this in the window is a failure")
	maxAge := fs.Duration("max-age", 3*time.Minute, "oldest acceptable latest sample is a failure")
	expectMode := fs.String("expect-mode", os.Getenv("OPSCHECK_EXPECT_MODE"),
		"expected line mode: off | observe | hedge (empty: accept whatever the forwarder reports)")
	expectForwarder := fs.String("expect-forwarder", os.Getenv("OPSCHECK_EXPECT_FORWARDER"),
		"expected forwarder version (empty: accept any)")
	expectTakeover := fs.Bool("expect-takeover", envBool("OPSCHECK_EXPECT_TAKEOVER", true),
		"require takeover to be enabled with active units")
	noWrite := fs.Bool("no-write", false, "print the verdict only; do not append to ops-*.jsonl")
	asJSON := fs.Bool("json", false, "print the verdict as a JSON object")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	now := time.Now()
	recs, err := loadRecords(*dir, *window, now)
	if err != nil {
		fmt.Fprintf(stderr, "opscheck: read %s: %v\n", *dir, err)
		return 2
	}
	opt := Options{
		Window:          *window,
		MinSamples:      *minSamples,
		MaxAge:          *maxAge,
		ExpectMode:      *expectMode,
		ExpectForwarder: *expectForwarder,
		ExpectTakeover:  *expectTakeover,
	}
	v := Evaluate(recs, opt, now)

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(v); err != nil {
			fmt.Fprintf(stderr, "opscheck: encode: %v\n", err)
			return 2
		}
	} else {
		printVerdict(stdout, v)
	}

	if !*noWrite {
		od := *outDir
		if od == "" {
			od = *dir
		}
		if err := appendVerdict(od, now, v); err != nil {
			fmt.Fprintf(stderr, "opscheck: write verdict: %v\n", err)
			return 2
		}
	}
	if v.Result == "fail" {
		return 1
	}
	return 0
}

func envBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return fallback
}

func printVerdict(w io.Writer, v Verdict) {
	fmt.Fprintf(w, "opscheck %s  %s  (%d samples, window %s)\n",
		v.TS, strings.ToUpper(v.Result), v.Samples, v.Window)
	for _, c := range v.Checks {
		fmt.Fprintf(w, "  %-4s %-9s %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
	}
}

func appendVerdict(dir string, now time.Time, v Verdict) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "ops-"+now.Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(v)
}
