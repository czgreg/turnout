package api

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

type authFixture struct {
	t    *testing.T
	dir  string
	yaml string
	cfg  *config.Config
	auth *Auth
	h    http.Handler
	now  time.Time
	ttl  time.Duration
}

// newAuthFixture builds a real server mux around a temporary credentials
// file and a controllable clock.
func newAuthFixture(t *testing.T, ttl time.Duration) *authFixture {
	t.Helper()
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "gateway.yaml")
	body := "api:\n  listen: \"127.0.0.1:18080\"\n  credentials_file: " + filepath.Join(dir, "credentials.json") + "\n"
	if err := os.WriteFile(yamlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &authFixture{
		t:    t,
		dir:  dir,
		yaml: yamlPath,
		now:  time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
		ttl:  ttl,
	}
	f.reload()
	return f
}

// reload simulates a process restart: re-read yaml, rebuild Auth + mux.
func (f *authFixture) reload() {
	f.t.Helper()
	cfg, err := config.Load(f.yaml)
	if err != nil {
		f.t.Fatal(err)
	}
	f.cfg = cfg
	a, err := NewAuth(AuthOptions{
		Cfg: cfg,
		TTL: f.ttl,
		Now: func() time.Time { return f.now },
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.auth = a
	f.h = NewServer(Deps{Cfg: cfg, Auth: a}).srv.Handler
}

func (f *authFixture) do(method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.RemoteAddr = "10.1.3.77:5555"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *authFixture) login(user, pass string) (*http.Cookie, *httptest.ResponseRecorder) {
	f.t.Helper()
	rec := f.do("POST", "/api/auth/login", nil, map[string]string{"username": user, "password": pass})
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}
	return cookie, rec
}

func (f *authFixture) mustLogin() *http.Cookie {
	f.t.Helper()
	cookie, rec := f.login(DefaultAdminUser, DefaultAdminPassword)
	if rec.Code != http.StatusOK || cookie == nil {
		f.t.Fatalf("login = %d %q, want 200 + cookie", rec.Code, rec.Body)
	}
	return cookie
}

func errorOf(rec *httptest.ResponseRecorder) string {
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error
}

func TestDefaultAccountIsCreatedAndClosesEverythingElse(t *testing.T) {
	f := newAuthFixture(t, 0)

	path := f.cfg.API.CredentialsPath()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("credentials file not created: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("credentials file mode = %o, want 600", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), `"password"`) || strings.Contains(string(raw), `"plaintext"`) {
		t.Error("credentials file must not contain a plaintext password field")
	}
	if f.auth.Username() != DefaultAdminUser || !f.auth.IsDefaultPassword() {
		t.Fatalf("defaults = %q/%v", f.auth.Username(), f.auth.IsDefaultPassword())
	}

	// Unauthenticated state probe: password mode, no secret in the body.
	rec := f.do("GET", "/api/auth/state", nil, nil)
	var st AuthState
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if rec.Code != 200 || st.State != "active" || st.AuthMode != "password" {
		t.Fatalf("state = %d %+v", rec.Code, st)
	}

	// No cookie: guarded routes are closed.
	if rec := f.do("GET", "/api/auth/check", nil, nil); rec.Code != http.StatusUnauthorized || errorOf(rec) != "unauthorized" {
		t.Fatalf("check without session = %d %q", rec.Code, rec.Body)
	}

	cookie, rec := f.login(DefaultAdminUser, DefaultAdminPassword)
	if rec.Code != http.StatusOK || cookie == nil {
		t.Fatalf("login = %d %q", rec.Code, rec.Body)
	}
	var res LoginResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Username != DefaultAdminUser || !res.DefaultCredentials {
		t.Fatalf("login body = %+v", res)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie flags = HttpOnly %v SameSite %v", cookie.HttpOnly, cookie.SameSite)
	}
	if rec := f.do("GET", "/api/auth/check", cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("check with session = %d, want 204", rec.Code)
	}
	rec = f.do("GET", "/api/auth/me", cookie, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.Username != DefaultAdminUser || !res.DefaultCredentials {
		t.Fatalf("me = %d %+v", rec.Code, res)
	}
}

func TestLoginRejectsWrongCredentialsAndBadBodies(t *testing.T) {
	f := newAuthFixture(t, 0)

	cases := []struct {
		name string
		body any
		code int
		err  string
	}{
		{"wrong password", map[string]string{"username": DefaultAdminUser, "password": "nope"}, 401, "invalid_credentials"},
		{"wrong username", map[string]string{"username": "admin", "password": DefaultAdminPassword}, 401, "invalid_credentials"},
		{"empty", map[string]string{}, 401, "invalid_credentials"},
		{"unknown field", map[string]any{"username": DefaultAdminUser, "password": DefaultAdminPassword, "extra": 1}, 400, ""},
	}
	for _, c := range cases {
		rec := f.do("POST", "/api/auth/login", nil, c.body)
		if rec.Code != c.code || (c.err != "" && errorOf(rec) != c.err) {
			t.Errorf("%s = %d %q, want %d %q", c.name, rec.Code, rec.Body, c.code, c.err)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s must not set a cookie", c.name)
		}
	}

	// A missing/empty body is a 400, not a panic.
	if rec := f.do("POST", "/api/auth/login", nil, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("empty body = %d, want 400", rec.Code)
	}
	// Oversized body is rejected by the cap.
	big := map[string]string{"username": DefaultAdminUser, "password": strings.Repeat("A", authBodyLimit)}
	if rec := f.do("POST", "/api/auth/login", nil, big); rec.Code != http.StatusBadRequest {
		t.Errorf("oversized body = %d, want 400", rec.Code)
	}
}

func TestSessionExpiresAndForgeriesFail(t *testing.T) {
	f := newAuthFixture(t, 30*time.Minute)
	cookie := f.mustLogin()

	if rec := f.do("GET", "/api/auth/check", cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("fresh session = %d", rec.Code)
	}
	f.now = f.now.Add(31 * time.Minute)
	if rec := f.do("GET", "/api/auth/check", cookie, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", rec.Code)
	}

	// Unknown id, no signature to verify — must simply not exist.
	bogus := &http.Cookie{Name: sessionCookieName, Value: "made-up"}
	if rec := f.do("GET", "/api/auth/check", bogus, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged session = %d, want 401", rec.Code)
	}
}

func TestLogoutKillsTheSession(t *testing.T) {
	f := newAuthFixture(t, 0)
	cookie := f.mustLogin()
	if rec := f.do("POST", "/api/auth/logout", cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d", rec.Code)
	}
	if rec := f.do("GET", "/api/auth/check", cookie, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session survived logout: %d", rec.Code)
	}
	// Logging out without a session is still a clean 204.
	if rec := f.do("POST", "/api/auth/logout", nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("anonymous logout = %d", rec.Code)
	}
}

func TestChangeCredentials(t *testing.T) {
	f := newAuthFixture(t, 0)
	oldCookie := f.mustLogin()

	if rec := f.do("PUT", "/api/auth/credentials", oldCookie, map[string]string{
		"current_password": "wrong", "username": "ops", "new_password": "s3cret-pass",
	}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current password = %d, want 401", rec.Code)
	}
	if rec := f.do("PUT", "/api/auth/credentials", oldCookie, map[string]string{
		"current_password": DefaultAdminPassword, "username": "ab", "new_password": "s3cret-pass",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("short username = %d, want 400", rec.Code)
	}
	if rec := f.do("PUT", "/api/auth/credentials", oldCookie, map[string]string{
		"current_password": DefaultAdminPassword, "username": "ops", "new_password": "123",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("short password = %d, want 400", rec.Code)
	}
	// A caller without a session cannot even reach it.
	if rec := f.do("PUT", "/api/auth/credentials", nil, map[string]string{
		"current_password": DefaultAdminPassword, "username": "ops", "new_password": "s3cret-pass",
	}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated change = %d, want 401", rec.Code)
	}

	rec := f.do("PUT", "/api/auth/credentials", oldCookie, map[string]string{
		"current_password": DefaultAdminPassword, "username": "ops", "new_password": "s3cret-pass",
	})
	if rec.Code != 200 {
		t.Fatalf("change = %d %q", rec.Code, rec.Body)
	}
	var newCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			newCookie = c
		}
	}
	if newCookie == nil {
		t.Fatal("change must keep the current tab logged in with a new session")
	}
	// Old sessions die with the old password.
	if rec := f.do("GET", "/api/auth/check", oldCookie, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old session survived the change: %d", rec.Code)
	}
	if rec := f.do("GET", "/api/auth/check", newCookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("new session = %d, want 204", rec.Code)
	}

	// Old credentials no longer work; the new ones do.
	if _, rec := f.login(DefaultAdminUser, DefaultAdminPassword); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password still works: %d", rec.Code)
	}
	cookie, rec := f.login("ops", "s3cret-pass")
	if rec.Code != 200 || cookie == nil {
		t.Fatalf("new login = %d %q", rec.Code, rec.Body)
	}
	var res LoginResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.DefaultCredentials {
		t.Error("default_credentials must be false after a change")
	}

	raw, _ := os.ReadFile(f.cfg.API.CredentialsPath())
	if strings.Contains(string(raw), "s3cret-pass") {
		t.Error("password must never be written in plaintext")
	}
	if !strings.Contains(string(raw), `"username": "ops"`) {
		t.Errorf("credentials file did not keep the new username:\n%s", raw)
	}

	// Survives a restart.
	f.reload()
	if f.auth.IsDefaultPassword() || f.auth.Username() != "ops" {
		t.Fatalf("after restart: default=%v user=%q", f.auth.IsDefaultPassword(), f.auth.Username())
	}
	if _, rec := f.login("ops", "s3cret-pass"); rec.Code != 200 {
		t.Fatalf("login after restart = %d", rec.Code)
	}
}

func TestMalformedCredentialsFileFailsStartup(t *testing.T) {
	f := newAuthFixture(t, 0)
	if err := os.WriteFile(f.cfg.API.CredentialsPath(), []byte(`{"username":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAuth(AuthOptions{Cfg: f.cfg}); err == nil {
		t.Fatal("a garbled credentials file must stop startup, not silently reset to the default password")
	}
}

func TestResetCredentialsRestoresDefault(t *testing.T) {
	f := newAuthFixture(t, 0)
	f.mustLogin()
	if rec := f.do("PUT", "/api/auth/credentials", f.mustLogin(), map[string]string{
		"current_password": DefaultAdminPassword, "username": "ops", "new_password": "s3cret-pass",
	}); rec.Code != 200 {
		t.Fatalf("change = %d", rec.Code)
	}
	if err := ResetCredentials(f.cfg); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if !f.auth.IsDefaultPassword() || f.auth.Username() != DefaultAdminUser {
		t.Fatalf("after reset: default=%v user=%q", f.auth.IsDefaultPassword(), f.auth.Username())
	}
	if _, rec := f.login(DefaultAdminUser, DefaultAdminPassword); rec.Code != 200 {
		t.Fatalf("default login after reset = %d", rec.Code)
	}
}

// The old lockout reasoning ("tokens are unguessable, throttling buys
// nothing") does not hold for a password, so repeated failures from one
// source are blocked and still raise exactly one alert per window.
func TestRepeatedFailuresBlockAndAlertOnce(t *testing.T) {
	f := newAuthFixture(t, 0)

	for i := 0; i < failAlertAt-1; i++ {
		if rec := f.do("POST", "/api/auth/login", nil, map[string]string{"username": DefaultAdminUser, "password": "bad"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d", i+1, rec.Code)
		}
	}
	if _, ok := f.auth.alerted["10.1.3.77"]; ok {
		t.Fatal("alerted before the threshold")
	}
	f.do("POST", "/api/auth/login", nil, map[string]string{"username": DefaultAdminUser, "password": "bad"})
	first, ok := f.auth.alerted["10.1.3.77"]
	if !ok {
		t.Fatal("no alert at the threshold")
	}

	// Keep failing until the block engages; the alert must not repeat.
	for i := 0; i < loginBlockAt; i++ {
		f.do("POST", "/api/auth/login", nil, map[string]string{"username": DefaultAdminUser, "password": "bad"})
	}
	rec := f.do("POST", "/api/auth/login", nil, map[string]string{"username": DefaultAdminUser, "password": DefaultAdminPassword})
	if rec.Code != http.StatusTooManyRequests || errorOf(rec) != "too_many_attempts" {
		t.Fatalf("blocked login = %d %q, want 429", rec.Code, rec.Body)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 must carry Retry-After")
	}
	if f.auth.alerted["10.1.3.77"] != first {
		t.Error("alert must fire once per window, not per failure")
	}

	// Once the window passes, the right password works again.
	f.now = f.now.Add(failWindow + time.Minute)
	if _, rec := f.login(DefaultAdminUser, DefaultAdminPassword); rec.Code != 200 {
		t.Fatalf("login after the block window = %d %q", rec.Code, rec.Body)
	}
}

// Known-answer test for the hand-written PBKDF2: vectors generated with
// Python's hashlib.pbkdf2_hmac (RFC 8018, HMAC-SHA256).
func TestPBKDF2KnownAnswer(t *testing.T) {
	cases := []struct {
		iter int
		want string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), c.iter, 32))
		if got != c.want {
			t.Errorf("pbkdf2(iter=%d) = %s, want %s", c.iter, got, c.want)
		}
	}

	// Round-trip through the stored record.
	creds, err := newCredentials("turnout", "turnout", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	salt, _ := base64.StdEncoding.DecodeString(creds.Salt)
	if len(salt) < 8 {
		t.Fatalf("salt = %d bytes", len(salt))
	}
	if !verifyPassword(creds, "turnout") {
		t.Error("verifyPassword rejected the correct password")
	}
	if verifyPassword(creds, "Turnout") {
		t.Error("verifyPassword accepted a different password")
	}
}
