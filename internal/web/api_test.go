package web

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ricardo-duarte-av/vigilum-web/internal/push"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	appClient   = "vigilum-android"
	appRedirect = "pt.aguiarvieira.vigilum:/oauth/callback"
)

type app struct {
	t       *testing.T
	env     *testEnv
	access  string
	refresh string
}

func pkce() (verifier, challenge string) {
	verifier = "verifier-" + strings.Repeat("x", 50)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeURL(challenge string, extra ...string) string {
	v := url.Values{"client_id": {appClient}, "redirect_uri": {appRedirect}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {"st4te"}, "device_name": {"Pixel 10"}}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return "/oauth/authorize?" + v.Encode()
}

// signInApp runs the browser part of the flow with a signed-in web client
// and returns the authorization code.
func signInApp(t *testing.T, env *testEnv, c *http.Client, challenge string) string {
	t.Helper()
	r, body := env.do(c, "GET", authorizeURL(challenge), nil)
	expect(t, r, 200)
	if !strings.Contains(body, "Vigilum for Android") || !strings.Contains(body, "Pixel 10") {
		t.Fatalf("consent page:\n%s", body)
	}
	// Browsers apply form-action to the redirect that answers Allow/Deny:
	// the app's scheme must be allowed there, and only there.
	if csp := r.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' pt.aguiarvieira.vigilum:") {
		t.Fatalf("consent page CSP does not allow the app's redirect: %s", csp)
	}
	if r2, _ := env.do(c, "GET", "/account", nil); !strings.HasSuffix(r2.Header.Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("other pages' CSP changed: %s", r2.Header.Get("Content-Security-Policy"))
	}
	q, _ := url.Parse(authorizeURL(challenge))
	form := q.Query()
	form.Set("decision", "allow")
	r, _ = env.do(c, "POST", "/oauth/authorize", form)
	expect(t, r, http.StatusSeeOther)
	loc := r.Header.Get("Location")
	if !strings.HasPrefix(loc, appRedirect+"?") {
		t.Fatalf("redirect: %s", loc)
	}
	u, _ := url.Parse(loc)
	if u.Query().Get("state") != "st4te" || u.Query().Get("code") == "" {
		t.Fatalf("redirect query: %s", loc)
	}
	return u.Query().Get("code")
}

func tokenRequest(t *testing.T, env *testEnv, form url.Values) (int, map[string]any) {
	t.Helper()
	resp, err := postForm(t, env.srv.URL+"/oauth/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func postForm(t *testing.T, u string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return http.DefaultClient.Do(req)
}

func (a *app) call(method, path string, body any) (*http.Response, []byte) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(a.t.Context(), method, a.env.srv.URL+path, rd)
	if a.access != "" {
		req.Header.Set("Authorization", "Bearer "+a.access)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func (a *app) json(method, path string, body any, status int, into any) {
	a.t.Helper()
	r, b := a.call(method, path, body)
	if r.StatusCode != status {
		a.t.Fatalf("%s %s: %d, want %d: %s", method, path, r.StatusCode, status, b)
	}
	if into != nil {
		if err := json.Unmarshal(b, into); err != nil {
			a.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
}

// mutableFeed serves an RSS feed whose items can change between fetches.
type mutableFeed struct {
	*httptest.Server
	mu    sync.Mutex
	items []string
}

func newMutableFeed(t *testing.T, items ...string) *mutableFeed {
	f := &mutableFeed{items: items}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			f.mu.Lock()
			defer f.mu.Unlock()
			var b strings.Builder
			fmt.Fprintf(&b, `<?xml version="1.0"?><rss version="2.0"><channel><title>Mutable</title><link>http://%s/</link>`, r.Host)
			for i, it := range f.items {
				fmt.Fprintf(&b, `<item><title>%s</title><link>http://%s/%s</link><guid>%s</guid><pubDate>%s</pubDate>
					<description><![CDATA[<p>%s body</p><img src="/%s.png">]]></description></item>`,
					it, r.Host, it, it, time.Now().Add(-time.Duration(len(f.items)-i)*time.Minute).UTC().Format(time.RFC1123Z), it, it)
			}
			b.WriteString("</channel></rss>")
			_, _ = io.WriteString(w, b.String())
		case "/":
			_, _ = io.WriteString(w, `<html><head><link rel="icon" href="/icon.png"></head></html>`)
		default:
			if strings.HasSuffix(r.URL.Path, ".png") {
				_, _ = w.Write(testPNG)
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *mutableFeed) add(item string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, item)
}

func TestAppSignInAPIAndPush(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)

	// Discovery.
	r, body := env.do(env.client(false), "GET", "/.well-known/vigilum", nil)
	expect(t, r, 200)
	var wk WellKnown
	_ = json.Unmarshal([]byte(body), &wk)
	if wk.OAuth == nil || wk.OAuth.TokenEndpoint != env.srv.URL+"/oauth/token" || wk.API == nil ||
		wk.Push.UnifiedPush == nil || len(wk.Push.UnifiedPush.VAPIDPublicKey) < 80 || wk.Push.FCM != nil || wk.Push.Polling.MinIntervalSeconds != 900 {
		t.Fatalf("well-known: %s", body)
	}

	verifier, challenge := pkce()

	// Signed out: the authorize page sends the user to the login page first.
	r, _ = env.do(env.client(false), "GET", authorizeURL(challenge), nil)
	if r.StatusCode != http.StatusSeeOther || !strings.HasPrefix(r.Header.Get("Location"), "/login?next=%2Foauth%2Fauthorize") {
		t.Fatalf("signed-out authorize: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	// A foreign redirect URI is never redirected to.
	r, _ = env.do(c, "GET", authorizeURL(challenge, "redirect_uri", "https://evil.example/cb"), nil)
	expect(t, r, http.StatusBadRequest)
	// Missing PKCE goes back to the app as an error.
	r, _ = env.do(c, "GET", authorizeURL(""), nil)
	if loc := r.Header.Get("Location"); r.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("no PKCE: %d %s", r.StatusCode, loc)
	}

	// Wrong verifier fails, and burns the code.
	code := signInApp(t, env, c, challenge)
	tok := url.Values{"grant_type": {"authorization_code"}, "client_id": {appClient}, "redirect_uri": {appRedirect}, "code": {code}, "code_verifier": {"wrong-" + verifier}}
	if st, out := tokenRequest(t, env, tok); st != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("bad verifier: %d %v", st, out)
	}
	tok.Set("code_verifier", verifier)
	if st, _ := tokenRequest(t, env, tok); st != 400 {
		t.Fatal("code reusable after a failed exchange")
	}
	tok.Set("code", signInApp(t, env, c, challenge))
	st, out := tokenRequest(t, env, tok)
	if st != 200 || out["token_type"] != "Bearer" || out["expires_in"].(float64) != 3600 {
		t.Fatalf("token: %d %v", st, out)
	}
	a := &app{t: t, env: env, access: out["access_token"].(string), refresh: out["refresh_token"].(string)}

	// The API needs the token.
	if r, _ := (&app{t: t, env: env}).call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Errorf("no token: %d", r.StatusCode)
	}
	if r, _ := (&app{t: t, env: env, access: "nope"}).call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Errorf("bad token: %d", r.StatusCode)
	}
	var me apiUser
	a.json("GET", "/api/v1/me", nil, 200, &me)
	if me.Email != "admin@example.org" || !me.IsAdmin {
		t.Errorf("me: %+v", me)
	}

	// Feeds and entries.
	feed := newMutableFeed(t, "alpha", "beta")
	var folder apiFolder
	a.json("POST", "/api/v1/folders", map[string]any{"name": "Tech"}, 201, &folder)
	var sub apiSubscription
	a.json("POST", "/api/v1/subscriptions", map[string]any{"url": feed.URL + "/feed.xml", "folder_id": folder.ID}, 201, &sub)
	if sub.Title != "Mutable" || sub.FolderID == nil || *sub.FolderID != folder.ID || !sub.Push || sub.Unread != 2 {
		t.Fatalf("subscription: %+v", sub)
	}
	var list struct {
		Entries []apiEntry `json:"entries"`
		Next    string     `json:"next"`
	}
	a.json("GET", "/api/v1/entries?limit=1", nil, 200, &list)
	if len(list.Entries) != 1 || list.Entries[0].Title != "beta" || list.Next == "" || list.Entries[0].Content != nil {
		t.Fatalf("entries page 1: %+v", list)
	}
	a.json("GET", "/api/v1/entries?limit=1&before="+list.Next, nil, 200, &list)
	if len(list.Entries) != 1 || list.Entries[0].Title != "alpha" {
		t.Fatalf("entries page 2: %+v", list)
	}
	alphaID := list.Entries[0].ID
	var full apiEntry
	a.json("GET", "/api/v1/entries/"+strconv.FormatInt(alphaID, 10), nil, 200, &full)
	if full.Content == nil || !strings.Contains(*full.Content, `src="/img/`) || strings.Contains(*full.Content, feed.URL) || full.Read {
		t.Fatalf("entry: %+v", full)
	}
	// The app's own event stream (bearer token) hears its changes.
	if r, _ := (&app{t: t, env: env}).call("GET", "/api/v1/events", nil); r.StatusCode != 401 {
		t.Fatalf("events without a token: %d", r.StatusCode)
	}
	evReq, _ := http.NewRequestWithContext(t.Context(), "GET", env.srv.URL+"/api/v1/events", nil)
	evReq.Header.Set("Authorization", "Bearer "+a.access)
	events := openStream(t, http.DefaultClient, evReq)
	waitForLine(t, events, ": connected")
	a.json("PATCH", "/api/v1/entries", map[string]any{"ids": []int64{alphaID}, "read": true, "starred": true}, 204, nil)
	waitForLine(t, events, "event: changed")
	var counts apiCounts
	a.json("GET", "/api/v1/counts", nil, 200, &counts)
	if counts.Unread != 1 || counts.Starred != 1 || counts.Feeds[sub.FeedID] != 1 || counts.Folders[folder.ID] != 1 {
		t.Errorf("counts: %+v", counts)
	}

	// Sync: full, then incremental.
	var syncRes apiSync
	a.json("GET", "/api/v1/sync", nil, 200, &syncRes)
	if !syncRes.Full || len(syncRes.Entries) != 2 || len(syncRes.Subscriptions) != 1 || len(syncRes.Folders) != 1 || syncRes.Entries[0].Content == nil {
		t.Fatalf("full sync: %+v", syncRes)
	}
	cursor := syncRes.Cursor
	a.json("PATCH", "/api/v1/subscriptions/"+strconv.FormatInt(sub.ID, 10), map[string]any{"title": "Renamed", "view_app": "gallery"}, 204, nil)
	a.json("GET", "/api/v1/sync?content=false&cursor="+url.QueryEscape(cursor), nil, 200, &syncRes)
	if syncRes.Full || len(syncRes.Subscriptions) != 1 || syncRes.Subscriptions[0].Title != "Renamed" ||
		syncRes.Subscriptions[0].ViewApp != "gallery" || syncRes.Subscriptions[0].ViewWeb != "" {
		t.Fatalf("incremental sync: %+v", syncRes)
	}
	a.json("PATCH", "/api/v1/subscriptions/"+strconv.FormatInt(sub.ID, 10), map[string]any{"view_web": "mosaic"}, 400, nil)

	// Push: register a UnifiedPush endpoint with this device's keys.
	recv, _ := ecdh.P256().GenerateKey(nil)
	authSecret := []byte("0123456789abcdef")
	var upMu sync.Mutex
	var upBodies [][]byte
	got := make(chan struct{}, 10)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upMu.Lock()
		upBodies = append(upBodies, b)
		upMu.Unlock()
		w.WriteHeader(201)
		got <- struct{}{}
	}))
	defer up.Close()
	b64 := base64.RawURLEncoding.EncodeToString
	a.json("PUT", "/api/v1/push", map[string]any{"kind": "fcm", "endpoint": "x", "p256dh": b64(recv.PublicKey().Bytes()), "auth": b64(authSecret)}, 409, nil)
	a.json("PUT", "/api/v1/push", map[string]any{"kind": "unifiedpush", "endpoint": up.URL + "/up/1", "p256dh": "short", "auth": b64(authSecret)}, 400, nil)
	a.json("PUT", "/api/v1/push", map[string]any{"kind": "unifiedpush", "endpoint": up.URL + "/up/1", "p256dh": b64(recv.PublicKey().Bytes()), "auth": b64(authSecret)}, 200, nil)
	a.json("POST", "/api/v1/push/test", nil, 204, nil)
	decrypt := func() push.Payload {
		t.Helper()
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("no push received")
		}
		upMu.Lock()
		b := upBodies[len(upBodies)-1]
		upMu.Unlock()
		plain, err := push.Decrypt(b, recv, authSecret)
		if err != nil {
			t.Fatal(err)
		}
		var p push.Payload
		_ = json.Unmarshal(plain, &p)
		return p
	}
	if p := decrypt(); p.Type != "test" {
		t.Fatalf("test push: %+v", p)
	}

	// A new article arrives: one encrypted push with what the notification
	// needs, image path included once its thumbnail is ready.
	feed.add("gamma")
	f, _ := env.store.GetFeed(t.Context(), sub.FeedID)
	if err := env.fetcher.FetchNow(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	p := decrypt()
	if p.Type != "entries" || p.Total != 1 || len(p.Entries) != 1 || p.Entries[0].Title != "gamma" || p.Entries[0].Feed != "Renamed" ||
		!strings.HasSuffix(p.Entries[0].URL, "/gamma") {
		t.Fatalf("entries push: %+v", p)
	}
	if img := p.Entries[0].Image; img != "" && !strings.HasPrefix(img, "/img/") {
		t.Errorf("push image is not a proxy path: %s", img)
	}

	// The account page lists the app, with its push registration.
	_, body = env.do(c, "GET", "/account", nil)
	if !strings.Contains(body, "Vigilum for Android") || !strings.Contains(body, "Pixel 10") || !strings.Contains(body, "UnifiedPush") {
		t.Errorf("account page lacks the app:\n%s", body)
	}

	// Refresh rotates tokens; the old access token stops working.
	oldAccess, oldRefresh := a.access, a.refresh
	ref := url.Values{"grant_type": {"refresh_token"}, "client_id": {appClient}, "refresh_token": {oldRefresh}}
	st, out = tokenRequest(t, env, ref)
	if st != 200 || out["refresh_token"] == oldRefresh {
		t.Fatalf("refresh: %d %v", st, out)
	}
	a.access, a.refresh = out["access_token"].(string), out["refresh_token"].(string)
	a.json("GET", "/api/v1/me", nil, 200, nil)
	if r, _ := (&app{t: t, env: env, access: oldAccess}).call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Error("old access token still works")
	}
	// Replaying the used refresh token signs the app out entirely.
	if st, _ := tokenRequest(t, env, ref); st != 400 {
		t.Fatal("refresh token reuse accepted")
	}
	if r, _ := a.call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Error("tokens still valid after refresh reuse")
	}
	_, body = env.do(c, "GET", "/account", nil)
	if strings.Contains(body, "Pixel 10") {
		t.Error("revoked app still listed")
	}
}

func TestAppRevokeAndSignOut(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	verifier, challenge := pkce()
	issue := func() *app {
		code := signInApp(t, env, c, challenge)
		st, out := tokenRequest(t, env, url.Values{"grant_type": {"authorization_code"}, "client_id": {appClient},
			"redirect_uri": {appRedirect}, "code": {code}, "code_verifier": {verifier}})
		if st != 200 {
			t.Fatalf("token: %d %v", st, out)
		}
		return &app{t: t, env: env, access: out["access_token"].(string), refresh: out["refresh_token"].(string)}
	}

	// RFC 7009 revocation from the app.
	a := issue()
	resp, err := postForm(t, env.srv.URL+"/oauth/revoke", url.Values{"token": {a.refresh}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	expect(t, resp, 200)
	if r, _ := a.call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Error("revoked app still signed in")
	}

	// Signing the app out from the account page.
	a = issue()
	grants, _ := env.apps.List(t.Context(), mustUser(t, env, "admin@example.org"))
	if len(grants) != 1 {
		t.Fatalf("grants: %d", len(grants))
	}
	r, _ := env.do(c, "POST", "/account/apps/"+strconv.FormatInt(grants[0].ID, 10)+"/signout", url.Values{})
	expect(t, r, http.StatusSeeOther)
	if r, _ := a.call("GET", "/api/v1/me", nil); r.StatusCode != 401 {
		t.Error("app still signed in after sign-out")
	}
}

func mustUser(t *testing.T, env *testEnv, email string) *store.User {
	t.Helper()
	u, err := env.store.GetUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestOpenAPIMatchesRoutes checks every path and method in the spec exists.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	r, body := env.do(env.client(false), "GET", "/api/v1/openapi.yaml", nil)
	expect(t, r, 200)
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatal(err)
	}
	a := &app{t: t, env: env, access: "invalid"}
	n := 0
	for path, ops := range spec.Paths {
		for method := range ops {
			if method == "parameters" {
				continue
			}
			n++
			resp, out := a.call(strings.ToUpper(method), "/api/v1"+strings.ReplaceAll(path, "{id}", "1"), nil)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s: %d %s (route missing?)", strings.ToUpper(method), path, resp.StatusCode, out)
			}
		}
	}
	if n < 20 {
		t.Errorf("only %d operations in the spec", n)
	}
}
