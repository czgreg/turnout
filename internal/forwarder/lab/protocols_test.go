package lab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	gOpen int32 = iota
	// gRefused closes the port: open connections are reset and new ones are
	// refused. For a UDP line the port stops existing.
	gRefused
	// gBlackhole keeps accepting and carries nothing in either direction.
	gBlackhole
)

// gate stands between an engine and a real protocol server, so that a line
// can be broken without the server's cooperation.
type gate struct {
	mode     atomic.Int32
	target   string
	port     int
	ln       net.Listener
	pc       net.PacketConn
	mu       sync.Mutex
	open     map[net.Conn]struct{}
	accepted atomic.Int64
}

func newGate(t *testing.T, udp bool, target string) *gate {
	g := &gate{target: target, open: map[net.Conn]struct{}{}}
	var err error
	if udp {
		if g.pc, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		g.port = g.pc.LocalAddr().(*net.UDPAddr).Port
		go g.serveUDP()
	} else {
		if g.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		g.port = g.ln.Addr().(*net.TCPAddr).Port
		go g.serveTCP()
	}
	t.Cleanup(func() { g.shut(false) })
	return g
}

func (g *gate) track(c net.Conn) {
	g.mu.Lock()
	g.open[c] = struct{}{}
	g.mu.Unlock()
}

func (g *gate) shut(reset bool) {
	if g.ln != nil {
		g.ln.Close()
	}
	if g.pc != nil {
		g.pc.Close()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.open {
		if tc, ok := c.(*net.TCPConn); ok && reset {
			_ = tc.SetLinger(0)
		}
		c.Close()
		delete(g.open, c)
	}
}

func (g *gate) set(mode int32) {
	g.mode.Store(mode)
	if mode == gRefused {
		g.shut(true)
	}
}

func (g *gate) serveTCP() {
	for {
		c, err := g.ln.Accept()
		if err != nil {
			return
		}
		g.accepted.Add(1)
		up, err := net.DialTimeout("tcp", g.target, time.Second)
		if err != nil {
			c.Close()
			continue
		}
		g.track(c)
		g.track(up)
		go g.pipe(up, c)
		go g.pipe(c, up)
	}
}

func (g *gate) pipe(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && g.mode.Load() == gOpen {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			// A black hole does not deliver the other side's close either.
			if g.mode.Load() == gBlackhole {
				time.Sleep(90 * time.Second)
			}
			return
		}
	}
}

func (g *gate) serveUDP() {
	sessions := map[string]net.Conn{}
	buf := make([]byte, 64<<10)
	for {
		n, src, err := g.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if g.mode.Load() != gOpen {
			continue
		}
		up := sessions[src.String()]
		if up == nil {
			if up, err = net.Dial("udp", g.target); err != nil {
				continue
			}
			sessions[src.String()] = up
			g.track(up)
			g.accepted.Add(1)
			go func(up net.Conn, src net.Addr) {
				b := make([]byte, 64<<10)
				for {
					n, err := up.Read(b)
					if err != nil {
						return
					}
					if g.mode.Load() == gOpen {
						_, _ = g.pc.WriteTo(b[:n], src)
					}
				}
			}(up, src)
		}
		_, _ = up.Write(buf[:n])
	}
}

const (
	labUUID   = "9d0cb9d0-964f-4ef6-897d-6c6b3ccf9e68"
	labSecret = "lab-secret"
	labSNI    = "lab.test"
)

// protocol is one outbound type of the engine with the stock engine's own
// inbound of the same type as its server.
type protocol struct {
	name     string
	udp      bool
	listener map[string]any
	proxy    map[string]any
}

var protocols = []protocol{
	{name: "shadowsocks",
		listener: map[string]any{"type": "shadowsocks", "cipher": "aes-128-gcm", "password": labSecret},
		proxy:    map[string]any{"type": "ss", "cipher": "aes-128-gcm", "password": labSecret}},
	{name: "vmess",
		listener: map[string]any{"type": "vmess", "users": []map[string]any{{"username": "lab", "uuid": labUUID, "alterId": 0}}},
		proxy:    map[string]any{"type": "vmess", "uuid": labUUID, "alterId": 0, "cipher": "auto"}},
	{name: "vless",
		listener: map[string]any{"type": "vless", "tls": true, "users": []map[string]any{{"username": "lab", "uuid": labUUID}}},
		proxy:    map[string]any{"type": "vless", "uuid": labUUID, "tls": true, "servername": labSNI, "skip-cert-verify": true}},
	{name: "vless-vision",
		listener: map[string]any{"type": "vless", "tls": true, "users": []map[string]any{{"username": "lab", "uuid": labUUID, "flow": "xtls-rprx-vision"}}},
		proxy:    map[string]any{"type": "vless", "uuid": labUUID, "flow": "xtls-rprx-vision", "tls": true, "servername": labSNI, "skip-cert-verify": true}},
	{name: "trojan",
		listener: map[string]any{"type": "trojan", "tls": true, "users": []map[string]any{{"username": "lab", "password": labSecret}}},
		proxy:    map[string]any{"type": "trojan", "password": labSecret, "sni": labSNI, "skip-cert-verify": true}},
	{name: "anytls",
		listener: map[string]any{"type": "anytls", "tls": true, "users": map[string]any{"lab": labSecret}},
		proxy:    map[string]any{"type": "anytls", "password": labSecret, "sni": labSNI, "skip-cert-verify": true}},
	{name: "hysteria2", udp: true,
		listener: map[string]any{"type": "hysteria2", "tls": true, "users": map[string]any{"lab": labSecret}},
		proxy:    map[string]any{"type": "hysteria2", "password": labSecret, "sni": labSNI, "skip-cert-verify": true}},
	{name: "tuic", udp: true,
		listener: map[string]any{"type": "tuic", "tls": true, "users": map[string]any{labUUID: labSecret}, "congestion-controller": "bbr", "alpn": []string{"h3"}},
		proxy:    map[string]any{"type": "tuic", "uuid": labUUID, "password": labSecret, "sni": labSNI, "skip-cert-verify": true, "alpn": []string{"h3"}, "congestion-controller": "bbr"}},
}

// startServer runs the stock engine as the far end of a line and returns its
// address.
func startServer(t *testing.T, p protocol) string {
	dir := t.TempDir()
	port := 12100 + int(nextPort.Add(1))*10
	l := map[string]any{"name": "in", "listen": "127.0.0.1", "port": port}
	for k, v := range p.listener {
		l[k] = v
	}
	if l["tls"] == true {
		delete(l, "tls")
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: labSNI}, DNSNames: []string{labSNI}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "server.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "server.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0600); err != nil {
			t.Fatal(err)
		}
		l["certificate"], l["private-key"] = "./server.crt", "./server.key"
	}
	data, err := yaml.Marshal(map[string]any{"mode": "direct", "log-level": "warning", "listeners": []map[string]any{l}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Getenv(envOfficial), "-d", dir)
	logf, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			d, _ := os.ReadFile(logf.Name())
			t.Log("server", string(d[max(0, len(d)-1500):]))
		}
		logf.Close()
	})
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// TestProtocols repeats the two basic line failures with real protocols on
// the line instead of the lab's HTTP relay: the engine's own outbound on one
// side, the stock engine's inbound of the same type on the other. Sending a
// connection's first bytes down a second line is only safe if every outbound
// tolerates it, and that cannot be argued from the HTTP relay alone.
func TestProtocols(t *testing.T) {
	need(t)
	w := newWorld(t)
	const warm, span = 6 * time.Second, 36 * time.Second
	for _, p := range protocols {
		if !only("FORWARDER_LAB_PROTOCOLS", p.name) {
			continue
		}
		for _, sc := range []struct {
			name string
			mode int32
		}{{"refused", gRefused}, {"blackhole", gBlackhole}} {
			t.Run(p.name+"/"+sc.name, func(t *testing.T) {
				server := startServer(t, p)
				var gates [][2]*gate
				es := startAll(t, w, []arm{official, off, hedge}, options{doc: func(doc map[string]any) {
					var pair [2]*gate
					var proxies []map[string]any
					for i, tag := range []string{"labA", "labB"} {
						pair[i] = newGate(t, p.udp, server)
						px := map[string]any{"name": tag, "server": "127.0.0.1", "port": pair[i].port}
						for k, v := range p.proxy {
							px[k] = v
						}
						proxies = append(proxies, px)
					}
					gates = append(gates, pair)
					doc["proxies"] = proxies
					// The health check has to cross the line like
					// everything else.
					for _, g := range doc["proxy-groups"].([]map[string]any) {
						if g["url"] != nil {
							g["url"] = "http://" + w.plainAddr + "/pulse"
						}
					}
				}})
				time.Sleep(1500 * time.Millisecond)
				recs := run(es, "https://"+w.tlsAddr+"/task", w.pool, span, map[time.Duration]func(){warm: func() {
					for _, g := range gates {
						g[0].set(sc.mode)
					}
				}})
				for i, e := range es {
					before := 0
					for _, r := range recs[i] {
						if r.at < warm && !r.ok {
							before++
						}
					}
					s := summarize(recs[i], warm)
					t.Logf("PROTO %-12s %-9s %-9s failedBefore=%d %s gateA=%d gateB=%d%s", p.name, sc.name, e.name, before, s, gates[i][0].accepted.Load(), gates[i][1].accepted.Load(), lineNote(e))
					if before != 0 {
						t.Errorf("%s: %d requests failed on a healthy line", e.name, before)
					}
					if e.name == hedge.name && s.failed != 0 {
						t.Errorf("%d requests failed with hedging on", s.failed)
					}
				}
			})
		}
	}
}
