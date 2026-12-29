package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/imageproxy"
	"github.com/ricardo-duarte-av/vigilum-web/internal/live"
	"github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
	"github.com/ricardo-duarte-av/vigilum-web/internal/push"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	testToken = "setup-token-0123456789"
	testPW    = "a long enough password"
)

type testEnv struct {
	t        *testing.T
	srv      *httptest.Server
	store    *store.Store
	accounts *service.Accounts
	feeds    *service.Feeds
	images   *imageproxy.Proxy
	apps     *service.Apps
	push     *push.Notifier
	fetcher  *fetcher.Fetcher
	live     *live.Hub
}

// newEnv starts Vigilum on a fresh SQLite database. idp may be nil.
func newEnv(t *testing.T, idp *fakeIDP, mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	st, err := store.Open(dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + filepath.Join(t.TempDir(), "t.db") + "?_txlock=immediate", MaxOpenConns: 1,
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	env := &testEnv{t: t, store: st}
	var handler http.Handler
	env.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(env.srv.Close)

	cfg := config.Default()
	cfg.Server.PublicURL = env.srv.URL
	cfg.Server.SetupToken = testToken
	if idp != nil {
		cfg.OIDC.Issuer, cfg.OIDC.ClientID, cfg.OIDC.ClientSecret = idp.URL, "vigilum", "secret"
	}
	for _, m := range mutate {
		m(&cfg)
	}
	env.accounts = service.NewAccounts(st, mail.Disabled{}, cfg, zerolog.Nop())
	cfg.Fetcher.AllowPrivate = true // test feeds are served from localhost
	env.images, err = imageproxy.New([]byte("test-key-test-key-test-key-12345"), t.TempDir(), time.Hour, true, "Vigilum/test", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	vapidKey, _ := push.NewVAPIDKey()
	vapid, _ := push.NewVAPID(vapidKey, "https://vigilum.example")
	env.push = push.NewNotifier(st, nil, push.NewUnifiedPush(vapid, true, "Vigilum/test"), env.images, zerolog.Nop())
	env.push.Window = 50 * time.Millisecond
	go env.push.Run(t.Context())
	env.apps = service.NewApps(st, zerolog.Nop())
	env.fetcher = fetcher.New(st, cfg, env.push, zerolog.Nop())
	env.fetcher.SetPrefetcher(env.images)
	go env.images.Run(t.Context())
	env.feeds = service.NewFeeds(st, env.fetcher, zerolog.Nop())
	env.live = live.NewHub()
	env.feeds.SetLive(env.live)
	env.fetcher.SetObserver(func(users []int64) { env.live.PublishMany(users, live.New) })
	// A Matrix bot that never starts: its link pages only use the database.
	bot := matrix.New(config.MatrixConfig{}, env.srv.URL, st, []byte("pickle"), zerolog.Nop())
	handler = New(cfg, Deps{DB: st, Accounts: env.accounts, Feeds: env.feeds, Apps: env.apps, Images: env.images, Push: env.push, Live: env.live, Matrix: bot}, zerolog.Nop())
	return env
}

// client returns a browser-like client with its own cookies that does not
// follow redirects (unless follow is true).
func (e *testEnv) client(follow bool) *http.Client {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	if !follow {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

func (e *testEnv) do(c *http.Client, method, path string, form url.Values, header ...string) (*http.Response, string) {
	e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	target := path
	if strings.HasPrefix(path, "/") {
		target = e.srv.URL + path
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, target, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *testEnv) setup(c *http.Client) {
	e.t.Helper()
	resp, _ := e.do(c, "POST", "/setup", url.Values{"token": {testToken}, "email": {"admin@example.org"}, "name": {"Admin"},
		"password": {testPW}, "password2": {testPW}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/users" {
		e.t.Fatalf("setup: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func (e *testEnv) login(c *http.Client, email, password string) *http.Response {
	e.t.Helper()
	resp, _ := e.do(c, "POST", "/login", url.Values{"email": {email}, "password": {password}})
	return resp
}

func expect(t *testing.T, resp *http.Response, status int) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("%s %s: got %d, want %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status)
	}
}

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func TestHealthAndReady(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	r, _ := env.do(c, "GET", "/healthz", nil)
	expect(t, r, 200)
	r, _ = env.do(c, "GET", "/readyz", nil)
	expect(t, r, 200)
	r, body := env.do(c, "GET", "/.well-known/vigilum", nil)
	expect(t, r, 200)
	if !strings.Contains(body, `"registration":"closed"`) {
		t.Errorf("well-known: %s", body)
	}

	down := New(config.Default(), Deps{DB: fakePinger{err: errors.New("down")}, Accounts: env.accounts, Feeds: env.feeds, Apps: env.apps}, zerolog.Nop())
	rec := httptest.NewRecorder()
	down.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz when down: %d", rec.Code)
	}
}

func TestSetupFlow(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)

	r, _ := env.do(c, "GET", "/", nil)
	if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/setup" {
		t.Fatalf("fresh server should send to /setup, got %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	r, _ = env.do(c, "GET", "/login", nil)
	if r.Header.Get("Location") != "/setup" {
		t.Fatal("login should be gated until setup")
	}
	r, body := env.do(c, "POST", "/setup", url.Values{"token": {"wrong-token-xxxxxxx"}, "email": {"admin@example.org"},
		"password": {testPW}, "password2": {testPW}})
	expect(t, r, http.StatusForbidden)
	if !strings.Contains(body, "wrong setup token") {
		t.Error("expected wrong token message")
	}

	env.setup(c)
	r, body = env.do(c, "GET", "/admin/users", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "admin@example.org") || !strings.Contains(body, "Your admin account is ready.") {
		t.Error("admin page should list the admin and show the flash")
	}
	// Setup is closed now.
	r, _ = env.do(env.client(false), "GET", "/setup", nil)
	if r.Header.Get("Location") != "/login" {
		t.Fatalf("setup after done: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
}

func TestLoginLogoutAndRateLimit(t *testing.T) {
	env := newEnv(t, nil)
	admin := env.client(false)
	env.setup(admin)

	c := env.client(false)
	r, _ := env.do(c, "GET", "/account", nil)
	if r.StatusCode != http.StatusSeeOther || !strings.HasPrefix(r.Header.Get("Location"), "/login?next=") {
		t.Fatalf("anonymous /account: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	expect(t, env.login(c, "admin@example.org", "wrong password!!"), http.StatusUnauthorized)
	r = env.login(c, "ADMIN@example.org", testPW)
	expect(t, r, http.StatusSeeOther)
	r, _ = env.do(c, "GET", "/account", nil)
	expect(t, r, 200)
	r, _ = env.do(c, "POST", "/logout", url.Values{})
	expect(t, r, http.StatusSeeOther)
	r, _ = env.do(c, "GET", "/account", nil)
	expect(t, r, http.StatusSeeOther)

	// One failure above; 10 failures per IP and email within 15 minutes are allowed.
	attacker := env.client(false)
	for range 8 {
		env.login(attacker, "admin@example.org", "guess guess guess")
	}
	expect(t, env.login(attacker, "admin@example.org", "guess guess guess"), http.StatusUnauthorized)
	expect(t, env.login(attacker, "admin@example.org", testPW), http.StatusTooManyRequests)
}

func TestCrossOriginPostBlocked(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	r, _ := env.do(c, "POST", "/admin/settings/registration", url.Values{"mode": {"open"}}, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example")
	expect(t, r, http.StatusForbidden)
	if mode, _ := env.accounts.RegistrationMode(t.Context()); mode != config.RegistrationClosed {
		t.Fatal("cross-origin post changed settings")
	}
}

func TestAdminRules(t *testing.T) {
	env := newEnv(t, nil)
	admin := env.client(false)
	env.setup(admin)

	// Open registration; a new user registers and is not an admin.
	r, _ := env.do(admin, "POST", "/admin/settings/registration", url.Values{"mode": {"open"}})
	expect(t, r, http.StatusSeeOther)
	user := env.client(false)
	r, _ = env.do(user, "POST", "/register", url.Values{"email": {"user@example.org"}, "password": {testPW}, "password2": {testPW}})
	expect(t, r, http.StatusSeeOther)
	r, _ = env.do(user, "GET", "/admin/users", nil)
	expect(t, r, http.StatusNotFound)

	// The only local admin cannot remove their own admin rights.
	adminUser, _ := env.store.GetUserByEmail(t.Context(), "admin@example.org")
	r, _ = env.do(admin, "POST", "/admin/users/"+itoa(int(adminUser.ID))+"/admin", url.Values{"value": {"0"}})
	expect(t, r, http.StatusSeeOther)
	_, body := env.do(admin, "GET", "/admin/users", nil)
	if !strings.Contains(body, "last local admin") {
		t.Error("expected last-local-admin message")
	}

	// Promote the user, then the first admin can step down.
	u, _ := env.store.GetUserByEmail(t.Context(), "user@example.org")
	env.do(admin, "POST", "/admin/users/"+itoa(int(u.ID))+"/admin", url.Values{"value": {"1"}})
	r, _ = env.do(user, "GET", "/admin/users", nil)
	expect(t, r, 200)
	env.do(admin, "POST", "/admin/users/"+itoa(int(adminUser.ID))+"/admin", url.Values{"value": {"0"}})
	adminUser, _ = env.store.GetUserByEmail(t.Context(), "admin@example.org")
	if adminUser.IsAdmin {
		t.Fatal("demotion should work with another local admin")
	}

	// Admin password reset shows a temporary password once.
	r, body = env.do(user, "POST", "/admin/users/"+itoa(int(adminUser.ID))+"/reset-password", url.Values{"confirm": {"yes"}})
	expect(t, r, 200)
	if !strings.Contains(body, "New password for admin@example.org") {
		t.Fatal("expected temporary password panel")
	}
	expect(t, env.login(env.client(false), "admin@example.org", testPW), http.StatusUnauthorized)
}

func TestInviteRegistration(t *testing.T) {
	env := newEnv(t, nil, func(c *config.Config) { c.Registration = config.RegistrationInvite })
	admin := env.client(false)
	env.setup(admin)

	r, _ := env.do(env.client(false), "POST", "/register", url.Values{"email": {"x@example.org"}, "password": {testPW}, "password2": {testPW}})
	expect(t, r, http.StatusBadRequest)

	r, body := env.do(admin, "POST", "/admin/invites", url.Values{"email": {""}, "days": {"7"}})
	expect(t, r, 200)
	i := strings.Index(body, "/register?invite=")
	if i < 0 {
		t.Fatal("no invite link on page")
	}
	code := body[i+len("/register?invite="):]
	code = code[:strings.IndexAny(code, "<\"")]
	r, _ = env.do(env.client(false), "POST", "/register", url.Values{"invite": {code}, "email": {"x@example.org"}, "password": {testPW}, "password2": {testPW}})
	expect(t, r, http.StatusSeeOther)
}

// ssoSignIn walks the OIDC flow with a client that follows redirects up to
// Vigilum's own pages.
func (e *testEnv) ssoSignIn(c *http.Client, path string) (*http.Response, string) {
	e.t.Helper()
	resp, body := e.do(c, "GET", path, nil)
	for i := 0; i < 5 && resp.StatusCode/100 == 3; i++ {
		loc, _ := resp.Request.URL.Parse(resp.Header.Get("Location"))
		if loc.Host == strings.TrimPrefix(e.srv.URL, "http://") && !strings.HasPrefix(loc.Path, "/auth/oidc/") {
			return resp, body
		}
		resp, body = e.do(c, "GET", loc.String(), nil)
	}
	return resp, body
}

func TestSSO(t *testing.T) {
	idp := newFakeIDP(t)
	env := newEnv(t, idp)
	admin := env.client(false)
	env.setup(admin)

	// New SSO user is created and signed in.
	idp.User = idpUser{Subject: "u1", Email: "sso@example.org", EmailVerified: true, Name: "SSO User"}
	c := env.client(false)
	r, _ := env.ssoSignIn(c, "/auth/oidc/login?next=/account")
	if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/account" {
		t.Fatalf("SSO sign-in: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	r, body := env.do(c, "GET", "/account", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "sso@example.org") || !strings.Contains(body, "Set a password") {
		t.Error("SSO account page wrong")
	}

	// An admin can make the SSO user admin.
	u, _ := env.store.GetUserByEmail(t.Context(), "sso@example.org")
	env.do(admin, "POST", "/admin/users/"+itoa(int(u.ID))+"/admin", url.Values{"value": {"1"}})
	r, _ = env.do(c, "GET", "/admin/users", nil)
	expect(t, r, 200)

	// SSO with the local admin's email asks for the password, then links.
	idp.User = idpUser{Subject: "u2", Email: "admin@example.org", EmailVerified: true}
	c2 := env.client(false)
	r, body = env.ssoSignIn(c2, "/auth/oidc/login") // ends on the confirm page
	expect(t, r, 200)
	if !strings.Contains(body, "admin@example.org") {
		t.Fatal("confirm page should name the account")
	}
	r, _ = env.do(c2, "POST", "/auth/oidc/confirm-link", url.Values{"password": {"wrong password!!"}})
	expect(t, r, http.StatusUnauthorized)
	r, _ = env.do(c2, "POST", "/auth/oidc/confirm-link", url.Values{"password": {testPW}})
	expect(t, r, http.StatusSeeOther)
	// Next time SSO signs straight in.
	r, _ = env.ssoSignIn(env.client(false), "/auth/oidc/login")
	if r.Header.Get("Location") != "/" {
		t.Fatalf("linked SSO sign-in: %d %s", r.StatusCode, r.Header.Get("Location"))
	}

	// A tampered state is rejected.
	c3 := env.client(false)
	r, _ = env.do(c3, "GET", "/auth/oidc/callback?state=forged&code=x", nil)
	expect(t, r, http.StatusBadRequest)
}
