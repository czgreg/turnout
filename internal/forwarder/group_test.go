package forwarder

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/config"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/hub/executor"
	"github.com/metacubex/mihomo/log"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
)

// Engine goroutines outlive the test that started them, so process-wide
// settings are fixed once, before any test runs.
func TestMain(m *testing.M) {
	log.SetLevel(log.SILENT)
	settleWithin = 400 * time.Millisecond
	os.Exit(m.Run())
}

const (
	lineOK int32 = iota
	// lineRefuse closes every connection as soon as it is accepted.
	lineRefuse
	// lineStallDial accepts and never answers the CONNECT.
	lineStallDial
	// lineStallData answers the CONNECT and then swallows everything.
	lineStallData
	// lineMute answers the CONNECT and closes on the first data.
	lineMute
)

// fakeLine is a relay the engine reaches as an `http` proxy.
type fakeLine struct {
	ln         net.Listener
	mode       atomic.Int32
	dialDelay  atomic.Int64
	firstDelay atomic.Int64
	// carried counts connections this line delivered a reply on.
	carried atomic.Int64
}

func newLine(t *testing.T) *fakeLine {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &fakeLine{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	return l
}

func (l *fakeLine) port() int { return l.ln.Addr().(*net.TCPAddr).Port }

func (l *fakeLine) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	mode := l.mode.Load()
	switch mode {
	case lineRefuse:
		return
	case lineStallDial:
		_, _ = io.Copy(io.Discard, c)
		return
	}
	br := bufio.NewReader(c)
	target := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "CONNECT" {
			target = f[1]
		}
		if line == "\r\n" {
			break
		}
	}
	time.Sleep(time.Duration(l.dialDelay.Load()))
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	switch mode {
	case lineStallData:
		_, _ = io.Copy(io.Discard, br)
		return
	case lineMute:
		_, _ = br.ReadByte()
		return
	}
	up, err := net.DialTimeout("tcp", target, 2*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	go func() {
		_, _ = io.Copy(up, br)
		_ = up.(*net.TCPConn).CloseWrite()
	}()
	buf := make([]byte, 32<<10)
	first := true
	for {
		n, err := up.Read(buf)
		if n > 0 {
			if first {
				first = false
				time.Sleep(time.Duration(l.firstDelay.Load()))
				l.carried.Add(1)
			}
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// origin answers the first bytes of every connection with "hello:<n>" where
// n is how many bytes it received, then echoes.
func newOrigin(t *testing.T) netip.AddrPort {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 32<<10)
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				fmt.Fprintf(c, "hello:%d\n", n)
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

type bench struct {
	t      *testing.T
	a, b   *fakeLine
	origin netip.AddrPort
	reg    *registry
	set    *lineconf.Settings
	cfg    *config.Config
	group  C.Proxy
	text   []byte
	port   uint16
}

func testSettings(mode lineconf.Mode) *lineconf.Settings {
	s := lineconf.Default()
	s.Mode = mode
	// Short enough to keep the tests quick, long enough for loopback noise.
	s.DelayMin, s.DelayMax, s.StickyDelayMin = 60*time.Millisecond, 120*time.Millisecond, 100*time.Millisecond
	return s
}

func newBench(t *testing.T, set *lineconf.Settings) *bench {
	b := &bench{t: t, a: newLine(t), b: newLine(t), origin: newOrigin(t), reg: newRegistry(), set: set, port: 20000}
	b.text = []byte(fmt.Sprintf(`
mode: rule
log-level: silent
proxies:
  - {name: A, type: http, server: 127.0.0.1, port: %d}
  - {name: B, type: http, server: 127.0.0.1, port: %d}
proxy-groups:
  - {name: pair, type: fallback, url: "http://192.0.2.10/pulse", interval: 0, lazy: true, proxies: [A, B]}
  - {name: single, type: fallback, url: "http://192.0.2.10/pulse", interval: 0, lazy: true, proxies: [A]}
rules:
  - MATCH,REJECT
`, b.a.port(), b.b.port()))
	b.load()
	return b
}

// load parses the configuration again, the way a reload does.
func (b *bench) load() map[string]*lineGroup {
	cfg, err := executor.ParseWithBytes(b.text)
	if err != nil {
		b.t.Fatal(err)
	}
	groups := wrap(cfg, b.set, b.reg)
	b.cfg, b.group = cfg, cfg.Proxies["pair"]
	b.reg.adopt(&liveSet{settings: b.set, groups: groups})
	return groups
}

func (b *bench) meta(src string) *C.Metadata {
	b.port++
	return &C.Metadata{NetWork: C.TCP, Type: C.HTTP, SrcIP: netip.MustParseAddr(src), SrcPort: b.port, DstIP: b.origin.Addr(), DstPort: b.origin.Port()}
}

func (b *bench) dial(md *C.Metadata) (C.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)
	defer cancel()
	return b.group.DialContext(ctx, md)
}

// hello is a well-formed TLS ClientHello record of the given body size.
func hello(body int) []byte {
	p := make([]byte, 9+body)
	_, _ = rand.Read(p[9:])
	record := 4 + body
	p[0], p[1], p[2], p[3], p[4] = 0x16, 0x03, 0x01, byte(record>>8), byte(record)
	p[5], p[6], p[7], p[8] = 0x01, byte(body>>16), byte(body>>8), byte(body)
	return p
}

// exchange sends a first flight and returns the origin's reply line and the
// member the connection ended up on.
func (b *bench) exchange(md *C.Metadata, first []byte) (reply, member string, err error) {
	c, err := b.dial(md)
	if err != nil {
		return "", "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err = c.Write(first); err != nil {
		return "", "", err
	}
	reply, err = bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(reply), c.Chains()[0], err
}

func (b *bench) must(md *C.Metadata, first []byte, member string) {
	b.t.Helper()
	reply, got, err := b.exchange(md, first)
	if err != nil || reply != fmt.Sprintf("hello:%d", len(first)) {
		b.t.Fatalf("exchange: reply %q err %v", reply, err)
	}
	if member != "" && got != member {
		b.t.Fatalf("carried by %s, want %s", got, member)
	}
}

func (b *bench) stat(name string) (m struct {
	dials, dialFails, lead, ok, slow, dead, noResponse, hedges, would int64
	avoided                                                           bool
}) {
	r := b.reg.member(name).report()
	m.dials, m.dialFails, m.lead, m.ok, m.slow, m.dead = r.Dials, r.DialFails, r.Lead, r.OK, r.Slow, r.Dead
	m.noResponse, m.hedges, m.would = r.NoResponse, r.Hedges, r.WouldHedge
	m.avoided = b.reg.member(name).avoided(time.Now(), b.set.Hold)
	return
}

func (b *bench) now() string { return b.group.Adapter().(interface{ Now() string }).Now() }

// settle waits for the grace period in which a losing member is judged.
func settle() { time.Sleep(minGrace + 250*time.Millisecond) }

const client = "10.0.0.5"

func TestOffLeavesGroupsAlone(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeOff))
	if n := len(b.load()); n != 0 {
		t.Fatalf("wrapped %d groups in off mode", n)
	}
	b.must(b.meta(client), hello(300), "A")
	if s := b.reg.snapshot(); len(s.Groups) != 0 || len(s.Members) != 0 || s.Mode != "off" {
		t.Fatalf("off mode reports %+v", s)
	}
}

func TestObserveMeasuresAndChangesNothing(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeObserve))
	for i := 0; i < 5; i++ {
		b.must(b.meta(client), hello(300), "A")
	}
	b.a.firstDelay.Store(int64(250 * time.Millisecond))
	for i := 0; i < 3; i++ {
		b.must(b.meta(client), hello(300), "A")
	}
	a, bb := b.stat("A"), b.stat("B")
	if a.dials != 8 || a.lead != 8 || a.would != 3 || a.hedges != 0 || a.dead != 0 || a.avoided {
		t.Fatalf("A: %+v", a)
	}
	if bb.dials != 0 || b.b.carried.Load() != 0 {
		t.Fatalf("observe mode used the other member: %+v", bb)
	}
	r := b.reg.member("A").report()
	if r.Samples != 8 || r.FirstP99 < 200 || r.DialP50 <= 0 {
		t.Fatalf("latency report: %+v", r)
	}
	// A dead line stays the engine's business in observe mode.
	b.a.mode.Store(lineRefuse)
	if _, _, err := b.exchange(b.meta(client), hello(300)); err == nil {
		t.Fatal("observe mode rescued a connection")
	}
	if a = b.stat("A"); a.dialFails != 1 || b.now() != "A" {
		t.Fatalf("after refusal: %+v now=%s", a, b.now())
	}
}

func TestDialFailureIsCarriedByTheOtherMember(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.must(b.meta(client), hello(300), "A")
	b.a.mode.Store(lineRefuse)
	b.must(b.meta(client), hello(300), "B")
	if a := b.stat("A"); a.dead != 1 || a.avoided || b.now() != "A" {
		t.Fatalf("after one failure: %+v now=%s", a, b.now())
	}
	b.must(b.meta(client), hello(300), "B")
	if a := b.stat("A"); a.dead != 2 || !a.avoided || b.now() != "B" {
		t.Fatalf("after two failures: %+v now=%s", a, b.now())
	}
	// With A passed over, B leads and nothing is raced against a dead line.
	before := b.stat("A").dials
	b.must(b.meta(client), hello(300), "B")
	if a, bb := b.stat("A"), b.stat("B"); a.dials != before || bb.lead != 1 {
		t.Fatalf("A=%+v B=%+v", a, bb)
	}
	g := b.reg.snapshot().Groups["pair"]
	if g.Now != "B" || g.HedgedDials != 2 || g.AltWon != 2 || g.Distress != nil {
		t.Fatalf("group: %+v", g)
	}
}

func TestSilentLineLosesTheFirstFlight(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.must(b.meta(client), hello(300), "A")
	b.a.mode.Store(lineStallData)
	start := time.Now()
	b.must(b.meta(client), hello(300), "B")
	if took := time.Since(start); took > 400*time.Millisecond {
		t.Fatalf("rescue took %v", took)
	}
	settle()
	if a := b.stat("A"); a.dead != 1 || a.avoided {
		t.Fatalf("after one silent connection: %+v", a)
	}
	b.must(b.meta(client), hello(300), "B")
	settle()
	if a := b.stat("A"); a.dead != 2 || !a.avoided || b.now() != "B" {
		t.Fatalf("after two: %+v now=%s", a, b.now())
	}
	if g := b.reg.snapshot().Groups["pair"]; g.HedgedFirst != 2 || g.AltWon != 2 {
		t.Fatalf("group: %+v", g)
	}
}

func TestSlowIsNotDead(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.firstDelay.Store(int64(300 * time.Millisecond))
	for i := 0; i < 3; i++ {
		b.must(b.meta(client), hello(300), "B")
		settle()
	}
	if a := b.stat("A"); a.slow != 3 || a.dead != 0 || a.avoided || b.now() != "A" {
		t.Fatalf("A: %+v now=%s", a, b.now())
	}
}

func TestAnAnswerBetweenFailuresKeepsTheLine(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	for i := 0; i < 3; i++ {
		b.a.mode.Store(lineRefuse)
		b.must(b.meta(client), hello(300), "B")
		b.a.mode.Store(lineOK)
		b.must(b.meta(client), hello(300), "A")
	}
	if a := b.stat("A"); a.dead != 3 || a.avoided {
		t.Fatalf("A: %+v", a)
	}
}

func TestBothMembersFailingRaisesDistress(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.mode.Store(lineRefuse)
	b.b.mode.Store(lineRefuse)
	md := b.meta(client)
	for i := 0; i < 3; i++ {
		// The engine retries a failed dial for the same client connection.
		if _, err := b.dial(md); err == nil {
			t.Fatal("dial succeeded with both lines refusing")
		}
	}
	g := b.reg.snapshot().Groups["pair"]
	if g.Distress == nil || g.Distress.Count != 1 || g.Distress.Destinations != 1 || g.BothDead != 3 {
		t.Fatalf("after one failed connection: %+v %+v", g, g.Distress)
	}
	b.a.mode.Store(lineStallData)
	b.b.mode.Store(lineStallData)
	c, err := b.dial(b.meta(client))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Write(hello(300)); err != nil {
		t.Fatal(err)
	}
	c.Close()
	g = b.reg.snapshot().Groups["pair"]
	if g.Distress == nil || g.Distress.Count != 2 {
		t.Fatalf("after a silent connection: %+v %+v", g, g.Distress)
	}
	if a, bb := b.stat("A"), b.stat("B"); a.dead != 0 || bb.dead != 0 || a.avoided || bb.avoided {
		t.Fatalf("a failure of both members blamed one: A=%+v B=%+v", a, bb)
	}
	b.a.mode.Store(lineOK)
	b.b.mode.Store(lineOK)
	b.must(b.meta(client), hello(300), "")
	if g = b.reg.snapshot().Groups["pair"]; g.Distress != nil {
		t.Fatalf("distress survived a success: %+v", g.Distress)
	}
}

// The engine gives a client connection one deadline for all its attempts.
// When both lines hang, that deadline is what ends the dial.
func TestDialTimeoutOnBothMembersRaisesDistress(t *testing.T) {
	for name, altMode := range map[string]int32{"both hang": lineStallDial, "other refuses": lineRefuse} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, testSettings(lineconf.ModeHedge))
			b.a.mode.Store(lineStallDial)
			b.b.mode.Store(altMode)
			for i := int64(1); i <= 3; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
				_, err := b.group.DialContext(ctx, b.meta(client))
				cancel()
				if err == nil {
					t.Fatal("dial succeeded with no line answering")
				}
				g := b.reg.snapshot().Groups["pair"]
				if g.BothDead != i || g.Distress == nil || int64(g.Distress.Count) != i {
					t.Fatalf("after %d timed out connections: %+v %+v", i, g, g.Distress)
				}
			}
			settle()
			m := b.reg.snapshot().Members
			if m["A"].DialFails != 3 || m["B"].DialFails != 3 {
				t.Fatalf("dial failures: A=%d B=%d", m["A"].DialFails, m["B"].DialFails)
			}
			if a, bb := b.stat("A"), b.stat("B"); a.dead != 0 || bb.dead != 0 || a.avoided || bb.avoided {
				t.Fatalf("a failure of both members blamed one: A=%+v B=%+v", a, bb)
			}
		})
	}
}

func TestCancelledDialIsNotAFailure(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.mode.Store(lineStallDial)
	b.b.mode.Store(lineStallDial)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := b.group.DialContext(ctx, b.meta(client)); err == nil {
		t.Fatal("dial succeeded with no line answering")
	}
	settle()
	s := b.reg.snapshot()
	if g := s.Groups["pair"]; g.HedgedDials != 1 || g.BothDead != 0 || g.Distress != nil {
		t.Fatalf("group: %+v %+v", g, g.Distress)
	}
	if s.Members["A"].DialFails != 0 || s.Members["B"].DialFails != 0 {
		t.Fatalf("members: %+v", s.Members)
	}
}

func TestOnlyClientsInScopeAreHedged(t *testing.T) {
	set := testSettings(lineconf.ModeHedge)
	set.Scope = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}
	b := newBench(t, set)
	b.a.mode.Store(lineRefuse)
	if _, _, err := b.exchange(b.meta("10.0.1.5"), hello(300)); err == nil {
		t.Fatal("a client outside the scope was rescued")
	}
	probe := b.meta(client)
	probe.SpecialProxy = "ta-live"
	if _, _, err := b.exchange(probe, hello(300)); err == nil {
		t.Fatal("a probe was rescued")
	}
	if a, g := b.stat("A"), b.reg.snapshot().Groups["pair"]; a.dials != 0 || a.dead != 0 || g.Conns != 0 {
		t.Fatalf("counted traffic that is not a client in scope: %+v %+v", a, g)
	}
	b.must(b.meta(client), hello(300), "B")
	b.must(b.meta(client), hello(300), "B")
	if b.now() != "B" {
		t.Fatalf("now=%s", b.now())
	}
	// Probes follow the member client traffic is on.
	b.must(probe, hello(300), "B")
	if g := b.reg.snapshot().Groups["pair"]; g.Conns != 2 {
		t.Fatalf("probe was counted: %+v", g)
	}
}

func TestOtherFirstFlightsAreNeverRepeated(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.firstDelay.Store(int64(300 * time.Millisecond))
	for _, first := range [][]byte{
		[]byte("POST /pay HTTP/1.1\r\nHost: x\r\n\r\n"),
		hello(300)[:200],
		append(hello(300), 0x17),
	} {
		b.must(b.meta(client), first, "A")
	}
	if b.b.carried.Load() != 0 || b.stat("B").dials != 0 {
		t.Fatalf("a first flight that is not a ClientHello reached the other member")
	}
	if g := b.reg.snapshot().Groups["pair"]; g.Unhedged != 3 || g.HedgedFirst != 0 {
		t.Fatalf("group: %+v", g)
	}
	if r := b.reg.member("A").report(); r.Samples != 3 || r.FirstP50 < 250 {
		t.Fatalf("passive samples: %+v", r)
	}
}

func TestNoReplyWithoutComparisonIsOnlyCounted(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.group = b.cfg.Proxies["single"]
	b.a.mode.Store(lineMute)
	for i := 0; i < 3; i++ {
		if _, _, err := b.exchange(b.meta(client), hello(300)); err == nil {
			t.Fatal("mute line answered")
		}
	}
	if a := b.stat("A"); a.noResponse != 3 || a.dead != 0 || a.avoided {
		t.Fatalf("A: %+v", a)
	}
}

func TestWhatWasLearnedSurvivesAReload(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.mode.Store(lineRefuse)
	b.must(b.meta(client), hello(300), "B")
	b.must(b.meta(client), hello(300), "B")
	b.load()
	if b.now() != "B" || b.stat("A").dead != 2 {
		t.Fatalf("after reload: now=%s %+v", b.now(), b.stat("A"))
	}
	if s := b.reg.snapshot(); s.Reloads != 2 || s.Groups["pair"].AltWon != 2 {
		t.Fatalf("snapshot: reloads=%d %+v", s.Reloads, s.Groups["pair"])
	}
	// A line that left the configuration is forgotten.
	b.text = bytes.ReplaceAll(b.text, []byte("proxies: [A, B]"), []byte("proxies: [B]"))
	b.text = bytes.ReplaceAll(b.text, []byte("proxies: [A]"), []byte("proxies: [B]"))
	b.load()
	if _, ok := b.reg.members.Load("A"); ok {
		t.Fatal("A is still remembered")
	}
}

func TestHoldExpires(t *testing.T) {
	set := testSettings(lineconf.ModeHedge)
	set.Hold = 400 * time.Millisecond
	set.StickyHold = time.Hour
	set.Sticky["single"] = true
	b := newBench(t, set)
	b.a.mode.Store(lineRefuse)
	b.must(b.meta(client), hello(300), "B")
	b.must(b.meta(client), hello(300), "B")
	if b.now() != "B" {
		t.Fatalf("now=%s", b.now())
	}
	time.Sleep(500 * time.Millisecond)
	if b.now() != "A" {
		t.Fatalf("hold did not expire: now=%s", b.now())
	}
	if !b.reg.member("A").avoided(time.Now(), set.StickyHold) {
		t.Fatal("a sticky group forgot the failure early")
	}
}

func TestDelayFollowsTheLine(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.set.DelayMax = time.Second
	m := b.reg.member("A")
	if d := m.delay(phaseFirst, b.set.DelayMin, b.set.DelayMax); d != coldDelay {
		t.Fatalf("cold delay %v", d)
	}
	b.a.firstDelay.Store(int64(150 * time.Millisecond))
	for i := 0; i < minSamples; i++ {
		b.must(b.meta(client), []byte("GET / HTTP/1.1\r\n\r\n"), "A")
	}
	if d := m.delay(phaseFirst, b.set.DelayMin, b.set.DelayMax); d < 150*time.Millisecond || d > 300*time.Millisecond {
		t.Fatalf("delay %v does not follow a 150ms line", d)
	}
	// A line that normally takes 150ms is not hedged at 150ms.
	b.must(b.meta(client), hello(300), "A")
	if g := b.reg.snapshot().Groups["pair"]; g.HedgedFirst != 0 {
		t.Fatalf("hedged a line at its normal latency: %+v", g)
	}
}

func TestBytesSurviveTheRace(t *testing.T) {
	b := newBench(t, testSettings(lineconf.ModeHedge))
	b.a.mode.Store(lineStallData)
	c, err := b.dial(b.meta(client))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	lc := c.(*lineConn)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	first := hello(700)
	if !lc.NeedHandshake() || lc.WriterReplaceable() || lc.ReaderReplaceable() {
		t.Fatal("connection left the first exchange early")
	}
	if _, err = c.Write(nil); err != nil || lc.settled.Load() {
		t.Fatalf("an empty first write settled the connection: %v", err)
	}
	if _, err = c.Write(first); err != nil {
		t.Fatal(err)
	}
	if !lc.WriterReplaceable() || lc.ReaderReplaceable() {
		t.Fatal("after the race the writer should be direct and the reader should hold the reply")
	}
	cached := lc.ReadCached()
	if cached == nil || string(cached.Bytes()) != "hello:709\n" || !lc.ReaderReplaceable() {
		t.Fatalf("cached reply %v", cached)
	}
	payload := make([]byte, 1<<20)
	_, _ = rand.Read(payload)
	go func() { _, _ = c.Write(payload) }()
	got := make([]byte, len(payload))
	if _, err = io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("payload corrupted: %v", err)
	}
	if c.Chains()[0] != "B" || b.b.carried.Load() != 1 {
		t.Fatalf("chain %v", c.Chains())
	}
}

func TestClientHello(t *testing.T) {
	good := hello(300)
	for name, tc := range map[string]struct {
		p    []byte
		want bool
	}{
		"complete":        {good, true},
		"truncated":       {good[:100], false},
		"trailing bytes":  {append(append([]byte(nil), good...), 1), false},
		"not a handshake": {append([]byte{0x17}, good[1:]...), false},
		"server hello":    {append(append([]byte(nil), good[:5]...), append([]byte{0x02}, good[6:]...)...), false},
		"http":            {[]byte("GET / HTTP/1.1\r\n\r\n"), false},
		"empty":           {nil, false},
	} {
		if got := clientHello(tc.p); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
