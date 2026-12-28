package sample

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

func TestSampleFeed(t *testing.T) {
	start := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	f := New("https://vigilum.example/", start)
	f.now = func() time.Time { return start.Add(50 * time.Minute) }

	feed, err := gofeed.NewParser().ParseString(f.XML())
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Items) != 3+len(articles)+3 {
		t.Fatalf("items = %d", len(feed.Items))
	}
	if !strings.HasPrefix(feed.Items[0].Title, "Tick 3:") || feed.Items[1].Title[:6] != "Tick 2" {
		t.Fatalf("ticks first, newest first: %q", feed.Items[0].Title)
	}
	guids := map[string]bool{}
	for _, it := range feed.Items {
		if guids[it.GUID] || !strings.HasPrefix(it.GUID, "vigilum-sample-1798459200-") {
			t.Fatalf("guid %q", it.GUID)
		}
		guids[it.GUID] = true
		if strings.Contains(it.Content, "{img}") || strings.Contains(it.Content, "{base}") {
			t.Fatalf("placeholder left in %q", it.Title)
		}
	}
	// Another start: all new ids.
	if other := New("https://vigilum.example", start.Add(time.Hour)).XML(); strings.Contains(other, "vigilum-sample-1798459200-") {
		t.Fatal("ids repeat across starts")
	}

	h := f.Handler()
	for path, typ := range map[string]string{
		"/sample/": "text/html", "/sample/feed.xml": "application/rss+xml", "/sample/img/hero.png": "image/png",
		"/sample/img/pixel.png": "image/png", "/sample/media/tone.wav": "audio/wav",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", path, nil))
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), typ) {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/sample/img/nope.png", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown image: %d", rec.Code)
	}
}
