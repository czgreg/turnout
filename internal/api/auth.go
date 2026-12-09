// auth.go — console authentication: one admin account, server-side sessions.
//
// The control plane used to carry a bearer token. That made every request
// authenticated but made the console unusable across a reload: the token
// lived only in the page's memory (deliberately — see web/src/api.ts), so
// F5 meant logging in again. The console now logs in with a username and
// password and the server keeps the session:
//
//   - credentials live in a node-local 0600 file (api.credentials_file,
//     default /var/lib/turnout/credentials.json), never in gateway.yaml
//     (`make redeploy` copies that to the operator's laptop) and never in
//     an environment variable (visible in /proc/<pid>/environ and
//     `systemctl show`);
//   - the file starts as turnout/turnout (documented default) and the
//     console's 账号安全 page rewrites it;
//   - the password is stored as PBKDF2-HMAC-SHA256 with a per-file salt,
//     never in plaintext;
//   - a successful login mints a 32-byte random session id, kept in memory
//     and handed to the browser as an HttpOnly, SameSite=Strict cookie. A
//     reload sends the cookie automatically, so the console stays logged in
//     until the TTL expires (12 h), the process restarts, or the password
//     changes;
//   - sessions are in memory on purpose: no long-lived credential is
//     written to the browser's storage, which is what the old design was
//     protecting when the token lived in a JS variable.
//
// There is no bearer token path any more. Scripts and healthwatch log in
// the same way, with the account's username and password.
package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
	"github.com/turnout-gateway/turnout-gateway/internal/notify"
)

const (
	// DefaultAdminUser / DefaultAdminPassword seed the credentials file on
	// first start. The console warns while they are still in force.
	DefaultAdminUser     = "turnout"
	DefaultAdminPassword = "turnout"

	// DefaultSessionTTL bounds how long a browser stays logged in. Short
	// enough that a forgotten session on a shared ops machine dies by
	// itself, long enough that a work day does not need a re-login.
	DefaultSessionTTL = 12 * time.Hour

	// sessionCookieName carries the session id. HttpOnly: page scripts
	// never see it, so an XSS cannot exfiltrate it the way it could a
	// token kept in JS.
	sessionCookieName = "tgw_session"

	// credentialsAlgorithm is the only accepted KDF. PBKDF2 (RFC 8018) is
	// stdlib-only — the project deliberately has almost no dependencies —
	// and SHA-256 with 120k iterations is the OWASP 2023 recommendation.
	credentialsAlgorithm = "pbkdf2-sha256"
	credentialsIter      = 120_000
	credentialsKeyLen    = 32
	credentialsSaltLen   = 16

	// authBodyLimit caps /api/auth/* request bodies.
	authBodyLimit = 4 << 10

	// failWindow / failAlertAt: N failed logins from one source inside the
	// window raise one Lark alert and block further attempts until the
	// oldest failure ages out. Unlike the old 100-bit tokens, a password
	// can be guessed, so the block is enforced rather than advisory.
	failWindow   = 10 * time.Minute
	failAlertAt  = 5
	loginBlockAt = 8
)

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,32}$`)

// credentials is the on-disk shape. Password is never stored.
type credentials struct {
	Username   string    `json:"username"`
	Salt       string    `json:"salt"`       // base64 (std) of 16 random bytes
	Hash       string    `json:"hash"`       // base64 (std) of the derived key
	Iterations int       `json:"iterations"` // PBKDF2 rounds
	Algorithm  string    `json:"algorithm"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// AuthOptions configures NewAuth.
type AuthOptions struct {
	Cfg      *config.Config
	Notifier *notify.Notifier // may be nil in tests
	// TTL overrides DefaultSessionTTL (tests use a short one).
	TTL time.Duration
	Now func() time.Time
}

// Auth holds the live credentials and the session table.
type Auth struct {
	opts AuthOptions
	path string
	ttl  time.Duration

	creds   atomic.Pointer[credentials]
	isDefault atomic.Bool

	sessMu   sync.Mutex
	sessions map[string]time.Time // id → expiry

	failMu   sync.Mutex
	failures map[string][]time.Time
	alerted  map[string]time.Time

	// writeMu serializes credential-file writes.
	writeMu sync.Mutex
}

// NewAuth loads the credentials file. A missing file is created with the
// built-in default account; an unreadable or malformed one is an error,
// because silently falling back to the default password would turn a
// corrupt file into a security downgrade.
func NewAuth(opts AuthOptions) (*Auth, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	a := &Auth{
		opts:     opts,
		path:     opts.Cfg.API.CredentialsPath(),
		ttl:      ttl,
		sessions: map[string]time.Time{},
		failures: map[string][]time.Time{},
		alerted:  map[string]time.Time{},
	}
	creds, err := loadCredentials(a.path)
	if errors.Is(err, os.ErrNotExist) {
		creds, err = newCredentials(DefaultAdminUser, DefaultAdminPassword, opts.Now())
		if err != nil {
			return nil, err
		}
		if err := writeCredentials(a.path, creds); err != nil {
			return nil, err
		}
		a.creds.Store(creds)
		a.isDefault.Store(true)
		slog.Warn("api: admin credentials file created with the default account — change the password in the console (账号安全)",
			"path", a.path, "username", DefaultAdminUser)
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	a.creds.Store(creds)
	a.isDefault.Store(false)
	return a, nil
}

func loadCredentials(path string) (*credentials, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c credentials
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("api: parse %s: %w (reset it with --reset-admin)", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("api: %s: %w (reset it with --reset-admin)", path, err)
	}
	return &c, nil
}

func (c *credentials) validate() error {
	if !usernamePattern.MatchString(c.Username) {
		return fmt.Errorf("invalid username %q", c.Username)
	}
	if c.Algorithm != credentialsAlgorithm {
		return fmt.Errorf("unsupported algorithm %q", c.Algorithm)
	}
	if c.Iterations < 10_000 {
		return fmt.Errorf("iterations %d too low", c.Iterations)
	}
	salt, err := base64.StdEncoding.DecodeString(c.Salt)
	if err != nil || len(salt) < 8 {
		return fmt.Errorf("invalid salt")
	}
	hash, err := base64.StdEncoding.DecodeString(c.Hash)
	if err != nil || len(hash) != credentialsKeyLen {
		return fmt.Errorf("invalid hash")
	}
	return nil
}

func newCredentials(username, password string, now time.Time) (*credentials, error) {
	salt := make([]byte, credentialsSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("api: salt: %w", err)
	}
	key := pbkdf2SHA256([]byte(password), salt, credentialsIter, credentialsKeyLen)
	return &credentials{
		Username:   username,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Hash:       base64.StdEncoding.EncodeToString(key),
		Iterations: credentialsIter,
		Algorithm:  credentialsAlgorithm,
		UpdatedAt:  now.UTC(),
	}, nil
}

func writeCredentials(path string, c *credentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("api: mkdir for credentials: %w", err)
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("api: write credentials: %w", err)
	}
	return nil
}

// pbkdf2SHA256 is RFC 8018 PBKDF2 with HMAC-SHA256. Implemented here because
// the project targets Go 1.22 and crypto/pbkdf2 only landed in 1.24; keep it
// boring and covered by a known-answer test.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen
	var idx [4]byte
	dk := make([]byte, 0, blocks*hashLen)
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(idx[:], uint32(block))
		prf.Write(idx[:])
		u = prf.Sum(u[:0])
		copy(t, u)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func verifyPassword(c *credentials, password string) bool {
	salt, err := base64.StdEncoding.DecodeString(c.Salt)
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(c.Hash)
	if err != nil {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, c.Iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// safeEqual compares without leaking length-independent content; both
// operands are evaluated by the caller so a wrong username and a wrong
// password cost the same.
func safeEqual(a, b string) bool {
	if len(a) != len(b) {
		// Still burn a comparison so the compiler cannot fold this into a
		// branch-only path; length itself is not a secret here.
		subtle.ConstantTimeCompare([]byte(a), []byte(a))
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// current returns the credential record.
func (a *Auth) current() *credentials { return a.creds.Load() }

// IsDefaultPassword reports whether the built-in default is still in force.
func (a *Auth) IsDefaultPassword() bool { return a.isDefault.Load() }

// Username returns the current admin username (display only).
func (a *Auth) Username() string { return a.current().Username }

// ── sessions ────────────────────────────────────────────────────────────

func (a *Auth) newSession() (string, time.Time, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, fmt.Errorf("api: session id: %w", err)
	}
	id := base64.RawURLEncoding.EncodeToString(buf)
	expires := a.opts.Now().Add(a.ttl)
	a.sessMu.Lock()
	now := a.opts.Now()
	for k, exp := range a.sessions {
		if now.After(exp) {
			delete(a.sessions, k)
		}
	}
	a.sessions[id] = expires
	a.sessMu.Unlock()
	return id, expires, nil
}

func (a *Auth) validSession(id string) bool {
	if id == "" {
		return false
	}
	now := a.opts.Now()
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	exp, ok := a.sessions[id]
	if !ok {
		return false
	}
	if now.After(exp) {
		delete(a.sessions, id)
		return false
	}
	return true
}

func (a *Auth) deleteSession(id string) {
	a.sessMu.Lock()
	delete(a.sessions, id)
	a.sessMu.Unlock()
}

func (a *Auth) clearSessions() {
	a.sessMu.Lock()
	a.sessions = map[string]time.Time{}
	a.sessMu.Unlock()
}

func (a *Auth) setSessionCookie(w http.ResponseWriter, r *http.Request, id string) {
	c := &http.Cookie{
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(a.ttl.Seconds()),
	}
	if r.TLS != nil {
		c.Secure = true
	}
	http.SetCookie(w, c)
}

func (a *Auth) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	c := &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	}
	if r.TLS != nil {
		c.Secure = true
	}
	http.SetCookie(w, c)
}

// check reports whether r carries a live session cookie.
func (a *Auth) check(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return a.validSession(c.Value)
}

// wrap guards an /api/* handler.
func (a *Auth) wrap(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.check(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		h(w, r)
	}
}

// ── rate limiting / alerts ──────────────────────────────────────────────

// blocked reports how long the source must wait, or ok=false.
func (a *Auth) blocked(ip string) (time.Duration, bool) {
	now := a.opts.Now()
	a.failMu.Lock()
	defer a.failMu.Unlock()
	hist := a.failures[ip][:0]
	for _, t := range a.failures[ip] {
		if now.Sub(t) < failWindow {
			hist = append(hist, t)
		}
	}
	a.failures[ip] = hist
	if len(hist) < loginBlockAt {
		return 0, false
	}
	return hist[0].Add(failWindow).Sub(now), true
}

// recordFailure logs a failed login and raises one Lark alert per source
// per window once failAlertAt failures accumulate.
func (a *Auth) recordFailure(r *http.Request, what string) {
	src := remoteIP(r)
	slog.Warn("api: authentication failed", "remote", src, "path", r.URL.Path, "check", what)
	now := a.opts.Now()
	a.failMu.Lock()
	hist := a.failures[src][:0]
	for _, t := range a.failures[src] {
		if now.Sub(t) < failWindow {
			hist = append(hist, t)
		}
	}
	hist = append(hist, now)
	a.failures[src] = hist
	alert := len(hist) >= failAlertAt && now.Sub(a.alerted[src]) >= failWindow
	if alert {
		a.alerted[src] = now
	}
	// Bound memory against a spray of sources.
	if len(a.failures) > 1024 {
		for k, v := range a.failures {
			if len(v) == 0 || now.Sub(v[len(v)-1]) >= failWindow {
				delete(a.failures, k)
			}
		}
	}
	a.failMu.Unlock()
	if alert {
		a.emit(notify.SeverityUrgent, "api_auth_failures",
			"控制面登录连续失败："+src,
			fmt.Sprintf("%s 在 %s 内 %d 次登录失败（%s），最近一次请求 %s。连续失败 %d 次后该来源会被临时限流；如果不是你在操作，查一下这台主机。",
				src, failWindow, len(hist), what, r.URL.Path, loginBlockAt))
	}
}

func (a *Auth) emit(sev notify.Severity, typ, subject, body string) {
	if a.opts.Notifier == nil {
		return
	}
	a.opts.Notifier.Emit(notify.Event{Time: a.opts.Now(), Severity: sev, Type: typ, Subject: subject, Body: body})
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// ── handlers ────────────────────────────────────────────────────────────

// AuthState is GET /api/auth/state. Unauthenticated and carries no secret:
// it only tells the console's login page that password auth is the mode.
type AuthState struct {
	State    string `json:"state"`     // always "active"
	AuthMode string `json:"auth_mode"` // always "password"
}

func (a *Auth) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, AuthState{State: "active", AuthMode: "password"})
}

// LoginResult is the 200 body of POST /api/auth/login and
// PUT /api/auth/credentials.
type LoginResult struct {
	Username           string `json:"username"`
	DefaultCredentials bool   `json:"default_credentials"`
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	var dto struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeAuthBody(w, r, &dto); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	username := strings.TrimSpace(dto.Username)
	if wait, blocked := a.blocked(remoteIP(r)); blocked {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", fmt.Sprint(secs))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "too_many_attempts",
			"hint":  fmt.Sprintf("try again in %ds", secs),
		})
		return
	}
	creds := a.current()
	// Evaluate both halves so a wrong username costs the same as a wrong
	// password (no username-enumeration timing signal). The KDF runs even
	// when the username is wrong.
	okUser := safeEqual(username, creds.Username)
	okPass := verifyPassword(creds, dto.Password)
	if !(okUser && okPass) {
		a.recordFailure(r, "password")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_credentials"})
		return
	}
	id, _, err := a.newSession()
	if err != nil {
		slog.Error("api: login session", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session"})
		return
	}
	a.setSessionCookie(w, r, id)
	slog.Info("api: console login", "remote", remoteIP(r), "username", creds.Username)
	writeJSON(w, http.StatusOK, LoginResult{Username: creds.Username, DefaultCredentials: a.IsDefaultPassword()})
}

// handleLogout is deliberately unauthenticated: clearing a stale cookie
// must work even when the session behind it has expired.
func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		a.deleteSession(c.Value)
	}
	a.clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

// handleMe is GET /api/auth/me (guarded). The console reads it on boot to
// know the username and whether the default password is still in force.
func (a *Auth) handleMe(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, LoginResult{Username: a.Username(), DefaultCredentials: a.IsDefaultPassword()})
}

// handleCredentials is PUT /api/auth/credentials (guarded).
//
// It requires the current password even though the request already carries
// a session: an unattended logged-in tab on a shared machine must not be
// enough to take over the account.
func (a *Auth) handleCredentials(w http.ResponseWriter, r *http.Request) {
	var dto struct {
		CurrentPassword string `json:"current_password"`
		Username        string `json:"username"`
		NewPassword     string `json:"new_password"`
	}
	if err := decodeAuthBody(w, r, &dto); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	username := strings.TrimSpace(dto.Username)
	if !usernamePattern.MatchString(username) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_username", "hint": "3-32 chars of A-Z a-z 0-9 _ . -"})
		return
	}
	if len(dto.NewPassword) < 6 || len(dto.NewPassword) > 128 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_password", "hint": "6-128 characters"})
		return
	}
	creds := a.current()
	if !verifyPassword(creds, dto.CurrentPassword) {
		a.recordFailure(r, "password_change")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_credentials"})
		return
	}
	next, err := newCredentials(username, dto.NewPassword, a.opts.Now())
	if err != nil {
		slog.Error("api: hash new credentials", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "hash"})
		return
	}
	a.writeMu.Lock()
	err = writeCredentials(a.path, next)
	a.writeMu.Unlock()
	if err != nil {
		slog.Error("api: write credentials", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "write credentials: " + err.Error()})
		return
	}
	a.creds.Store(next)
	a.isDefault.Store(false)
	// Every existing session dies with the old password, including other
	// tabs. This request keeps its owner logged in with a fresh session.
	a.clearSessions()
	id, _, err := a.newSession()
	if err != nil {
		slog.Error("api: post-change session", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session"})
		return
	}
	a.setSessionCookie(w, r, id)
	src := remoteIP(r)
	slog.Info("api: admin credentials changed", "remote", src, "username", username)
	a.emit(notify.SeverityInfo, "api_credentials_changed", "控制面账号已修改",
		"来源 "+src+"，新用户名 "+username+"。其他已登录的标签页需要重新登录；脚本/healthwatch 里的用户名密码也要同步更新。")
	writeJSON(w, http.StatusOK, LoginResult{Username: username, DefaultCredentials: false})
}

// Server-side shims so the routes read like every other guarded route.
func (s *Server) handleAuthCheck(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	s.deps.Auth.handleMe(w, r)
}

func (s *Server) handleAuthCredentials(w http.ResponseWriter, r *http.Request) {
	s.deps.Auth.handleCredentials(w, r)
}

func decodeAuthBody(w http.ResponseWriter, r *http.Request, dst any) error {	r.Body = http.MaxBytesReader(w, r.Body, authBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return nil
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ResetCredentials is the offline recovery path behind `turnout-gateway
// --reset-admin`: remove the credentials file so the next start recreates
// the default account (turnout / turnout). Needs root on the node.
func ResetCredentials(cfg *config.Config) error {
	path := cfg.API.CredentialsPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
