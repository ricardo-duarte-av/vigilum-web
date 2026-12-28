package fetcher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/safehttp"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const rss = `<?xml version="1.0"?>
<rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/">
<channel>
  <title>Test &amp; Feed</title>
  <link>%[1]s/</link>
  <description>A test feed</description>
  <item>
    <title>First post</title>
    <link>/posts/1</link>
    <guid>post-1</guid>
    <pubDate>Mon, 21 Dec 2026 10:00:00 GMT</pubDate>
    <description><![CDATA[<p>Hello <img src="/a.jpg"> world</p><script>x()</script>]]></description>
  </item>
  <item>
    <title>Second post</title>
    <link>%[1]s/posts/2</link>
    <pubDate>Tue, 22 Dec 2026 10:00:00 GMT</pubDate>
    <media:thumbnail url="https://cdn.example.org/thumb.jpg"/>
    <enclosure url="/ep2.mp3" type="audio/mpeg" length="1234"/>
  </item>
</channel>
</rss>`

type recorder struct {
	mu  sync.Mutex
	got map[int64]int
}

func (r *recorder) NewEntries(_ context.Context, perUser map[int64][]int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range perUser {
		r.got[k] += len(v)
	}
}

func newTestStore(t *testing.T) *store.Store {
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
	return st
}

func newTestFetcher(st *store.Store, allowPrivate bool, n Notifier) *Fetcher {
	cfg := config.Default()
	cfg.Fetcher.AllowPrivate = allowPrivate
	return New(st, cfg, n, zerolog.Nop())
}

func TestFetchStoresItemsAndIsPolite(t *testing.T) {
	ctx := context.Background()
	var hits, conditional, iconLookups atomic.Int32
	var busy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.UserAgent(), "Vigilum/") {
			t.Errorf("user agent: %q", r.UserAgent())
		}
		switch r.URL.Path {
		case "/":
			iconLookups.Add(1)
			_, _ = fmt.Fprint(w, `<html><head><link rel="icon" href="/small.png" sizes="16x16">
				<link rel="apple-touch-icon" href="/touch.png"><link rel="mask-icon" href="/mask.svg"></head></html>`)
			return
		case "/touch.png":
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n0000000000000000"))
			return
		case "/small.png", "/favicon.ico":
			t.Errorf("unexpected icon request %s: the apple-touch-icon is better", r.URL.Path)
			return
		}
		hits.Add(1)
		if busy.Load() {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			conditional.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = fmt.Fprintf(w, rss, "http://"+r.Host)
	}))
	defer srv.Close()

	st := newTestStore(t)
	u := &store.User{Email: "u@example.org"}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	feed, _, err := st.GetOrCreateFeed(ctx, srv.URL+"/feed.xml")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Subscribe(ctx, &store.Subscription{UserID: u.ID, FeedID: feed.ID, PushEnabled: true}); err != nil {
		t.Fatal(err)
	}
	// A feed fetched before (its first fetch's backlog is not notified;
	// see TestFirstFetchDoesNotNotify).
	if err := st.RecordFetch(ctx, store.FetchResult{FeedID: feed.ID, Success: true, FetchedAt: time.Now().Add(-time.Hour), NextFetchAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	feed, _ = st.GetFeed(ctx, feed.ID)
	rec := &recorder{got: map[int64]int{}}
	f := newTestFetcher(st, true, rec)
	pre := &prefetchRecorder{}
	f.SetPrefetcher(pre)

	if err := f.FetchNow(ctx, feed); err != nil {
		t.Fatal(err)
	}
	if rec.got[u.ID] != 2 {
		t.Fatalf("notifier got %v", rec.got)
	}
	entries, err := st.ListEntries(ctx, u.ID, store.EntryFilter{UnreadOnly: true})
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries: %d %v", len(entries), err)
	}
	second, first := entries[0], entries[1] // newest first
	if first.Title != "First post" || first.URL != srv.URL+"/posts/1" || first.ImageURL != srv.URL+"/a.jpg" {
		t.Errorf("first item: %+v", first.Item)
	}
	if second.GUID != srv.URL+"/posts/2" || second.ImageURL != "https://cdn.example.org/thumb.jpg" ||
		!strings.Contains(second.Enclosures, srv.URL+"/ep2.mp3") {
		t.Errorf("second item: %+v", second.Item)
	}
	full, _ := st.GetEntry(ctx, u.ID, first.ID)
	if strings.Contains(full.Content, "<script") || !strings.Contains(full.Content, "Hello") {
		t.Errorf("content not sanitized: %s", full.Content)
	}
	feed, _ = st.GetFeed(ctx, feed.ID)
	if feed.Title != "Test & Feed" || feed.ETag != `"v1"` || feed.ErrorCount != 0 || !feed.NextFetchAt.After(time.Now()) {
		t.Errorf("feed after fetch: %+v", feed)
	}
	if feed.IconURL != srv.URL+"/touch.png" || feed.IconCheckedAt.IsZero() {
		t.Errorf("icon: %q checked %v", feed.IconURL, feed.IconCheckedAt)
	}
	// New items' images and the icon are queued for download.
	queued := strings.Join(pre.urls, " ")
	for _, want := range []string{srv.URL + "/a.jpg", "https://cdn.example.org/thumb.jpg", srv.URL + "/touch.png"} {
		if !strings.Contains(queued, want) {
			t.Errorf("not prefetched: %s (queued %v)", want, pre.urls)
		}
	}
	pre.urls = nil

	// Second fetch is conditional and adds nothing.
	if err := f.FetchNow(ctx, feed); err != nil {
		t.Fatal(err)
	}
	if conditional.Load() != 1 || rec.got[u.ID] != 2 {
		t.Errorf("conditional=%d notified=%v", conditional.Load(), rec.got)
	}
	if len(pre.urls) != 0 {
		t.Errorf("unchanged feed prefetched %v", pre.urls)
	}

	// Retry-After is respected.
	busy.Store(true)
	feed, _ = st.GetFeed(ctx, feed.ID)
	if err := f.FetchNow(ctx, feed); err == nil {
		t.Fatal("expected error on 503")
	}
	feed, _ = st.GetFeed(ctx, feed.ID)
	if feed.ErrorCount != 1 || time.Until(feed.NextFetchAt) < 100*time.Minute {
		t.Errorf("after 503: errors=%d next in %s", feed.ErrorCount, time.Until(feed.NextFetchAt))
	}
	if hits.Load() != 3 {
		t.Errorf("hits: %d", hits.Load())
	}
	if iconLookups.Load() != 1 {
		t.Errorf("icon looked up %d times, want once a week", iconLookups.Load())
	}
}

func TestPrivateAddressesBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("blocked request reached the server")
	}))
	defer srv.Close()
	f := newTestFetcher(newTestStore(t), false, nil)
	_, err := f.Discover(context.Background(), srv.URL)
	if !errors.Is(err, safehttp.ErrBlockedAddress) {
		t.Fatalf("expected blocked address, got %v", err)
	}
}

func TestDiscoverFromHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, `<html><head>
				<link rel="alternate" type="application/rss+xml" title="Posts" href="/feed.xml">
				<link rel="alternate" type="application/rss+xml" title="Comments" href="/comments/feed">
				<link rel="stylesheet" href="/s.css"></head><body>hi</body></html>`)
		case "/blog":
			_, _ = fmt.Fprint(w, `<html><body>no links</body></html>`)
		case "/index.xml":
			_, _ = fmt.Fprintf(w, rss, "http://"+r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f := newTestFetcher(newTestStore(t), true, nil)
	c, err := f.Discover(context.Background(), srv.URL+"/")
	if err != nil || len(c) != 1 || c[0].URL != srv.URL+"/feed.xml" || c[0].Title != "Posts" {
		t.Fatalf("linked feeds: %+v %v", c, err)
	}
	c, err = f.Discover(context.Background(), srv.URL+"/blog")
	if err != nil || len(c) != 1 || c[0].URL != srv.URL+"/index.xml" || c[0].Title != "Test & Feed" {
		t.Fatalf("common path: %+v %v", c, err)
	}
	if _, err := f.Discover(context.Background(), "ftp://example.org"); err == nil {
		t.Fatal("ftp accepted")
	}
}

type prefetchRecorder struct{ urls []string }

func (p *prefetchRecorder) Prefetch(raw string, _ ...int) { p.urls = append(p.urls, raw) }

func TestFirstFetchDoesNotNotify(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed.xml" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, rss, "http://"+r.Host)
	}))
	defer srv.Close()
	st := newTestStore(t)
	u := &store.User{Email: "u@example.org"}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	feed, _, _ := st.GetOrCreateFeed(ctx, srv.URL+"/feed.xml")
	if err := st.Subscribe(ctx, &store.Subscription{UserID: u.ID, FeedID: feed.ID, PushEnabled: true}); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{got: map[int64]int{}}
	if err := newTestFetcher(st, true, rec).FetchNow(ctx, feed); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 0 {
		t.Errorf("backlog notified: %v", rec.got)
	}
	if entries, _ := st.ListEntries(ctx, u.ID, store.EntryFilter{UnreadOnly: true}); len(entries) != 2 {
		t.Errorf("backlog not stored: %d entries", len(entries))
	}
}

func TestFetchLogging(t *testing.T) {
	ctx := context.Background()
	var down atomic.Bool
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed.xml" {
			http.NotFound(w, r)
			return
		}
		if down.Load() {
			http.Error(w, "oops", http.StatusInternalServerError)
			return
		}
		// A new item on every successful fetch.
		i := n.Add(1)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>T</title>
			<item><title>i%d</title><guid>g%d</guid><link>http://%s/%d</link></item></channel></rss>`, i, i, r.Host, i)
	}))
	defer srv.Close()
	st := newTestStore(t)
	u := &store.User{Email: "u@example.org"}
	_ = st.CreateUser(ctx, u)
	feed, _, _ := st.GetOrCreateFeed(ctx, srv.URL+"/feed.xml")
	_ = st.Subscribe(ctx, &store.Subscription{UserID: u.ID, FeedID: feed.ID})

	var buf syncBuffer
	cfg := config.Default()
	cfg.Fetcher.AllowPrivate = true
	f := New(st, cfg, nil, zerolog.New(&buf).Level(zerolog.InfoLevel))
	fetch := func() {
		feed, _ = st.GetFeed(ctx, feed.ID)
		_ = f.FetchNow(ctx, feed)
	}
	fetch()
	down.Store(true)
	fetch()
	fetch()
	down.Store(false)
	fetch()
	f.logSummary()

	out := buf.String()
	for _, want := range []string{`"new":1,"subscribers":1,"message":"New articles"`, `"level":"warn"`, `"errors_in_row":1`,
		`"errors_before":2,"message":"Feed is working again"`, `"fetched":2,"unchanged":0,"failed":2,"new_articles":2`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"errors_in_row":2`) {
		t.Errorf("repeated failure logged at info or above:\n%s", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
