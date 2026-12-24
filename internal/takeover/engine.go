// Package takeover manages only the units and probe selectors rendered for it.
package takeover

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
	"github.com/turnout-gateway/turnout-gateway/internal/mihomo"
)

type proxy struct {
	Now   string         `json:"now"`
	All   []string       `json:"all"`
	Alive bool           `json:"alive"`
	Type  string         `json:"type"`
	Extra map[string]any `json:"extra"`
}
type connection struct {
	ID       string    `json:"id"`
	Chains   []string  `json:"chains"`
	Start    time.Time `json:"start"`
	Metadata struct {
		SourceIP   string `json:"sourceIP"`
		SourcePort string `json:"sourcePort"`
	} `json:"metadata"`
}
type sample struct {
	Duration  time.Duration
	Reachable bool
	Failed    bool
	Timeout   bool
	Valid     bool
	Leaf      string
}

type engine interface {
	read(context.Context, string) (proxy, error)
	selectMember(context.Context, string, string) error
	// A non-nil graph with an error means only connection telemetry is missing.
	inspect(context.Context) (map[string]proxy, []connection, error)
	probe(context.Context, string, string, int, bool) sample
	live(context.Context, int, string, string) sample
	doh(context.Context, string, string) bool
	// lines reads the forwarder's line report; nil with the stock engine.
	lines(context.Context) (*linestat.Snapshot, error)
}
type clash struct {
	api    config.ClashAPIConfig
	client *http.Client
}

func newClash(api config.ClashAPIConfig) *clash {
	return &clash{api: api, client: &http.Client{Timeout: 3 * time.Second, CheckRedirect: noRedirect}}
}

var errAbsent = errors.New("missing engine object")

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
func (e *clash) do(ctx context.Context, path string, body []byte, result any) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+e.api.ExternalController+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if e.api.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+e.api.Secret)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return errAbsent
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("mihomo %s: HTTP %d", method, resp.StatusCode)
	}
	if graph, ok := result.(*map[string]proxy); ok {
		return decodeGraph(io.LimitReader(resp.Body, 128<<20), graph)
	}
	if result != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(result)
	}
	return nil
}

// Stream individual entries. Thousands of unit selectors repeat the same
// candidate list; only a targeted read before a write needs those lists.
func decodeGraph(r io.Reader, dst *map[string]proxy) error {
	d := json.NewDecoder(r)
	open := func() error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		if t != json.Delim('{') {
			return errors.New("expected proxy object")
		}
		return nil
	}
	if err := open(); err != nil {
		return err
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		if key != "proxies" {
			var skip json.RawMessage
			if err = d.Decode(&skip); err != nil {
				return err
			}
			continue
		}
		if err = open(); err != nil {
			return err
		}
		graph := map[string]proxy{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := k.(string)
			if !ok {
				return errors.New("invalid proxy name")
			}
			var p proxy
			if strings.HasPrefix(name, "ta-u-") && !strings.Contains(name, "/") {
				var unit struct {
					Now string `json:"now"`
				}
				err = d.Decode(&unit)
				p.Now = unit.Now
			} else {
				err = d.Decode(&p)
			}
			if err != nil {
				return err
			}
			graph[name] = p
		}
		if _, err = d.Token(); err != nil {
			return err
		}
		*dst = graph
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	if *dst == nil {
		return errors.New("missing proxy graph")
	}
	return nil
}
func (e *clash) read(ctx context.Context, name string) (p proxy, err error) {
	err = e.do(ctx, "/proxies/"+url.PathEscape(name), nil, &p)
	return
}
func (e *clash) selectMember(ctx context.Context, unit, name string) error {
	data, _ := json.Marshal(map[string]string{"name": name})
	err := e.do(ctx, "/proxies/"+url.PathEscape(unit), data, nil)
	p, readErr := e.read(ctx, unit)
	if readErr == nil && p.Now == name {
		return nil
	}
	return errors.Join(errors.New("selector change not confirmed"), err, readErr)
}
func (e *clash) connections(ctx context.Context) ([]connection, error) {
	var cs struct {
		Connections []connection `json:"connections"`
	}
	err := e.do(ctx, "/connections", nil, &cs)
	return cs.Connections, err
}
func (e *clash) inspect(ctx context.Context) (map[string]proxy, []connection, error) {
	var graph map[string]proxy
	if err := e.do(ctx, "/proxies", nil, &graph); err != nil {
		return nil, nil, err
	}
	conns, err := e.connections(ctx)
	return graph, conns, err
}

const transferLimit = 6 * time.Second
const screenBytes = 64 << 10
const testBytes = 256 << 10

func (e *clash) live(ctx context.Context, lane int, via, target string) sample {
	return e.sampleVia(ctx, mihomo.LiveSelector(lane), config.TakeoverLivePortFor(lane), via, target, 0)
}
func (e *clash) probe(ctx context.Context, via, target string, size int, guard bool) sample {
	if guard {
		return e.live(ctx, 0, via, target)
	}
	return e.sampleVia(ctx, mihomo.QualityProbe, mihomo.QualityPort, via, target, size)
}
func (e *clash) sampleVia(ctx context.Context, selector string, port int, via, target string, size int) sample {
	if e.selectMember(ctx, selector, via) != nil {
		return sample{}
	}
	var leaf atomic.Pointer[string]
	var lookup func(httptrace.GotConnInfo)
	if size > 0 && strings.HasPrefix(via, "ta-u-") && !strings.Contains(via, "/") {
		// GotConn runs after TLS and before the GET. This very tunnel is still
		// open even for a tiny object that would disappear before the next poll.
		lookup = func(info httptrace.GotConnInfo) {
			host, port, err := net.SplitHostPort(info.Conn.LocalAddr().String())
			if err != nil {
				return
			}
			cs, err := e.connections(ctx)
			if err != nil {
				return
			}
			for _, conn := range cs {
				chain := conn.Chains
				if conn.Metadata.SourcePort == port && net.ParseIP(host).Equal(net.ParseIP(conn.Metadata.SourceIP)) && len(chain) >= 4 && chain[len(chain)-1] == selector && chain[len(chain)-2] == via {
					leaf.Store(&chain[0])
					return
				}
			}
		}
	}
	result := measureTransfer(ctx, port, target, size, transferLimit, lookup)
	if node := leaf.Load(); node != nil {
		result.Leaf = *node
	}
	if p, err := e.read(ctx, selector); err != nil || p.Now != via {
		return sample{}
	}
	return result
}
func transport(port int) *http.Transport {
	u := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	return &http.Transport{Proxy: http.ProxyURL(&u), DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10}
}
func measure(ctx context.Context, port int, target string, size int) sample {
	return measureTransfer(ctx, port, target, size, transferLimit, nil)
}

func measureTransfer(parent context.Context, port int, target string, size int, limit time.Duration, lookup func(httptrace.GotConnInfo)) sample {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	tr := transport(port)
	var badGateway, connected, verified atomic.Bool
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, r *http.Response) error {
		connected.Store(r.StatusCode == 200)
		badGateway.Store(r.StatusCode == 502 || r.StatusCode == 504)
		return nil
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{TLSHandshakeDone: func(s tls.ConnectionState, err error) {
		if err == nil && s.HandshakeComplete && len(s.VerifiedChains) > 0 {
			verified.Store(true)
		}
	}})
	client := &http.Client{Transport: tr, CheckRedirect: noRedirect}
	method := http.MethodGet
	if size == 0 {
		method = http.MethodHead
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return sample{}
	}
	if size > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", size-1))
	}
	req.Header.Set("Accept-Encoding", "identity")
	// GotConn blocks the transport before it can send the GET. Pause the
	// transfer clock, never the enclosing controller deadline, during that call.
	var paused atomic.Int64
	start := time.Now()
	elapsed := func() time.Duration { return time.Since(start) - time.Duration(paused.Load()) }
	expired := func() { cancel(context.DeadlineExceeded) }
	timer := time.AfterFunc(limit, expired)
	defer timer.Stop()
	if lookup != nil {
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if !timer.Stop() {
				return
			}
			since := time.Now()
			lookup(info)
			paused.Add(int64(time.Since(since)))
			timer.Reset(limit - elapsed())
		}}
		req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	}
	timedOut := func(err error) bool {
		return parent.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded))
	}
	resp, err := client.Do(req)
	if err != nil {
		closed := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || timedOut(err)
		ok := verified.Load()
		return sample{Duration: elapsed(), Reachable: ok, Failed: !ok && (badGateway.Load() || connected.Load() && closed) && parent.Err() == nil, Timeout: connected.Load() && timedOut(err)}
	}
	defer resp.Body.Close()
	s := sample{Reachable: true, Duration: elapsed()}
	if size == 0 {
		s.Valid = resp.StatusCode/100 == 2 && resp.Header.Get("cf-mitigated") == ""
		return s
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK || resp.Header.Get("cf-mitigated") != "" || resp.Header.Get("Content-Encoding") != "" || resp.ContentLength < int64(size) {
		return s
	}
	if resp.StatusCode == http.StatusPartialContent && (resp.ContentLength != int64(size) || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes 0-%d/", size-1))) {
		return s
	}
	n, err := io.CopyN(io.Discard, resp.Body, int64(size))
	s.Duration = elapsed()
	s.Valid = err == nil && n == int64(size)
	s.Timeout = timedOut(err)
	return s
}
