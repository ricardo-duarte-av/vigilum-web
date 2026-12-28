package web

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

const testRSS = `<?xml version="1.0"?><rss version="2.0"><channel><title>Example Blog</title><link>%[1]s/</link>
<item><title>Alpha</title><link>%[1]s/a</link><guid>a</guid><pubDate>Mon, 21 Dec 2026 10:00:00 GMT</pubDate>
<description><![CDATA[<p>Alpha body <img src="/alpha.jpg"></p>]]></description></item>
<item><title>Beta</title><link>%[1]s/b</link><guid>b</guid><pubDate>Tue, 22 Dec 2026 10:00:00 GMT</pubDate>
<description>Beta body</description></item>
</channel></rss>`

func feedServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, `<html><head><link rel="alternate" type="application/rss+xml" href="/rss.xml">
				<link rel="icon" href="/icon.png" sizes="32x32"></head></html>`)
		case "/icon.png", "/alpha.jpg":
			_, _ = w.Write(testPNG)
		case "/rss.xml":
			_, _ = fmt.Fprintf(w, testRSS, "http://"+r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

var (
	itemLink  = regexp.MustCompile(`href="/items/(\d+)"`)
	proxyLink = regexp.MustCompile(`src="(/img/[^"]+)"`)
	// A 1×1 PNG.
	testPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89" +
		"\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")
)

// fetchImage loads a proxied image.
func fetchImage(t *testing.T, env *testEnv, c *http.Client, path string) {
	t.Helper()
	r, body := env.do(c, "GET", strings.ReplaceAll(path, "&amp;", "&"), nil)
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "image/png" || body != string(testPNG) {
		t.Errorf("proxied image %s: %d %s", path, r.StatusCode, r.Header.Get("Content-Type"))
	}
}

func TestReaderFlow(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	feeds := feedServer(t)

	r, body := env.do(c, "GET", "/", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "No feeds yet") {
		t.Fatal("empty reader should invite to add feeds")
	}

	// Subscribing to the website discovers its feed and fetches it at once.
	r, _ = env.do(c, "POST", "/feeds/subscribe", url.Values{"url": {feeds.URL + "/"}, "folder": {"0"}})
	if r.StatusCode != http.StatusSeeOther || !strings.HasPrefix(r.Header.Get("Location"), "/?feed=") {
		t.Fatalf("subscribe: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	r, body = env.do(c, "GET", "/", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "Alpha") || !strings.Contains(body, "Beta") || !strings.Contains(body, "Example Blog") {
		t.Fatalf("reader lacks entries:\n%s", body)
	}
	if !strings.Contains(r.Header.Get("Content-Security-Policy"), "img-src 'self' data:;") {
		t.Errorf("reader CSP should only allow proxied images: %s", r.Header.Get("Content-Security-Policy"))
	}
	// The site's icon is found and shown through the proxy.
	icon := regexp.MustCompile(`class="feed-icon" src="(/img/[^"]+)"`).FindStringSubmatch(body)
	if icon == nil {
		t.Fatalf("no proxied feed icon:\n%s", body)
	}
	fetchImage(t, env, c, icon[1])
	if strings.Index(body, "Beta") > strings.Index(body, "Alpha") {
		t.Error("newest entry should come first")
	}
	ids := itemLink.FindAllStringSubmatch(body, -1)
	if len(ids) < 2 {
		t.Fatal("no item links")
	}
	beta, alpha := ids[0][1], ids[1][1]

	// Card view is remembered.
	_, body = env.do(c, "GET", "/?view=cards", nil)
	if !strings.Contains(body, `class="cards"`) {
		t.Fatal("cards view not shown")
	}
	_, body = env.do(c, "GET", "/", nil)
	if !strings.Contains(body, `class="cards"`) {
		t.Fatal("cards view not remembered")
	}

	// Opening an article marks it read; it then leaves the unread list.
	r, body = env.do(c, "GET", "/items/"+alpha, nil)
	expect(t, r, 200)
	if !strings.Contains(body, "Alpha body") || strings.Contains(body, feeds.URL+"/alpha.jpg") {
		t.Fatalf("article content missing or image not proxied:\n%s", body)
	}
	img := proxyLink.FindAllStringSubmatch(body, -1)
	if len(img) == 0 {
		t.Fatal("no proxied article image")
	}
	fetchImage(t, env, c, img[len(img)-1][1])
	// Images need no session (signed URLs), but tampered ones are refused.
	fetchImage(t, env, env.client(false), img[len(img)-1][1])
	r, _ = env.do(c, "GET", strings.Replace(img[len(img)-1][1], "/img/", "/img/x", 1), nil)
	expect(t, r, http.StatusNotFound)
	_, body = env.do(c, "GET", "/", nil)
	if strings.Contains(body, ">Alpha<") {
		t.Error("read article still listed as unread")
	}

	// htmx star toggle returns just the button.
	r, body = env.do(c, "POST", "/items/"+beta+"/star", url.Values{"value": {"1"}}, "HX-Request", "true")
	expect(t, r, 200)
	if strings.Contains(body, "<html") || !strings.Contains(body, `aria-pressed="true"`) {
		t.Fatalf("htmx star response: %s", body)
	}
	_, body = env.do(c, "GET", "/?starred=1&show=all", nil)
	if !strings.Contains(body, "Beta") {
		t.Error("starred view lacks Beta")
	}

	// Mark all read.
	r, _ = env.do(c, "POST", "/entries/mark-all-read", url.Values{"scope": {"all"}, "id": {"0"}, "up_to": {"0"}, "back": {"/"}})
	expect(t, r, http.StatusSeeOther)
	_, body = env.do(c, "GET", "/", nil)
	if !strings.Contains(body, "All caught up") {
		t.Error("expected empty unread list after mark-all-read")
	}

	// Another user cannot open this user's articles.
	env.do(c, "POST", "/admin/settings/registration", url.Values{"mode": {"open"}})
	other := env.client(false)
	env.do(other, "POST", "/register", url.Values{"email": {"o@example.org"}, "password": {testPW}, "password2": {testPW}})
	r, _ = env.do(other, "GET", "/items/"+alpha, nil)
	expect(t, r, http.StatusNotFound)

	// OPML export, then import into the other account.
	r, opml := env.do(c, "GET", "/feeds/export.opml", nil)
	expect(t, r, 200)
	if !strings.Contains(opml, feeds.URL+"/rss.xml") {
		t.Fatalf("export: %s", opml)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("opml", "subs.opml")
	_, _ = fw.Write([]byte(opml))
	_ = mw.Close()
	req, _ := http.NewRequestWithContext(t.Context(), "POST", env.srv.URL+"/feeds/import", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := other.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	expect(t, resp, http.StatusSeeOther)
	_, body = env.do(other, "GET", "/feeds", nil)
	if !strings.Contains(body, "Imported 1 feeds") || !strings.Contains(body, "Example Blog") {
		t.Fatalf("import result:\n%s", body)
	}
	// The feed already has items, so the importing user gets them at once.
	_, body = env.do(other, "GET", "/", nil)
	if !strings.Contains(body, "Alpha") {
		t.Error("imported subscription should show existing items")
	}
}

func TestSubscribeErrors(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	r, body := env.do(c, "POST", "/feeds/subscribe", url.Values{"url": {"ftp://nope"}, "folder": {"0"}})
	expect(t, r, http.StatusBadRequest)
	if !strings.Contains(body, "Could not find a feed") {
		t.Fatalf("expected error message:\n%s", body)
	}
}
