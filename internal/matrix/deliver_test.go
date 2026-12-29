package matrix

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func entry(id int64, feed, title, link string) *store.Entry {
	return &store.Entry{Item: store.Item{ID: id, Title: title, URL: link, PublishedAt: time.Now()}, FeedTitle: feed}
}

func TestArticleContent(t *testing.T) {
	e := entry(1, "Small <Circuits>", "Tiny & fast", "https://example.org/a?x=1&y=2")
	e.Author = "Ana"
	e.Summary = "<p>A <b>short</b> look at chips.</p>"
	c := articleContent(e, false, false)
	for _, want := range []string{`<a href="https://example.org/a?x=1&amp;y=2">Tiny &amp; fast</a>`, "Small &lt;Circuits&gt;", "Ana", "A short look at chips."} {
		if !strings.Contains(c.FormattedBody, want) {
			t.Errorf("HTML lacks %q: %s", want, c.FormattedBody)
		}
	}
	if !strings.Contains(c.Body, "Tiny & fast") || !strings.Contains(c.Body, "https://example.org/a?x=1&y=2") {
		t.Errorf("plain body: %q", c.Body)
	}
	if c.Mentions == nil || len(c.Mentions.UserIDs) != 0 || c.Mentions.Room {
		t.Errorf("articles must not mention anyone: %+v", c.Mentions)
	}

	// Links other than http(s) are dropped.
	c = articleContent(entry(2, "", "Hi", "javascript:alert(1)"), false, false)
	if strings.Contains(c.FormattedBody, "javascript") || strings.Contains(c.Body, "javascript") {
		t.Errorf("unsafe link kept: %s", c.FormattedBody)
	}
}

func TestDigestContent(t *testing.T) {
	var entries []*store.Entry
	for i := range digestMax + 4 {
		feed := "Orbital Weekly"
		if i%2 == 1 {
			feed = "Tidewater Journal"
		}
		entries = append(entries, entry(int64(i), feed, fmt.Sprintf("Story %d", i), fmt.Sprintf("https://example.org/%d", i)))
	}
	c := digestContent(entries, "https://vigilum.example.org")
	if !strings.Contains(c.Body, fmt.Sprintf("%d new articles", digestMax+4)) {
		t.Errorf("no count: %q", c.Body)
	}
	if strings.Count(c.FormattedBody, "<li>") != digestMax {
		t.Errorf("listed %d titles, want %d", strings.Count(c.FormattedBody, "<li>"), digestMax)
	}
	if strings.Count(c.FormattedBody, "Orbital Weekly") != 1 || strings.Index(c.FormattedBody, "Orbital") > strings.Index(c.FormattedBody, "Tidewater") {
		t.Errorf("feeds not grouped in order: %s", c.FormattedBody)
	}
	if !strings.Contains(c.FormattedBody, "and 4 more") {
		t.Errorf("no remainder: %s", c.FormattedBody)
	}
}

func TestNewEntriesBatchesPerUser(t *testing.T) {
	b := New(config.MatrixConfig{}, "https://vigilum.example.org", nil, nil, zerolog.Nop())
	b.Window = time.Hour
	b.NewEntries(context.Background(), map[int64][]int64{1: {10, 11}, 2: {20}})
	b.NewEntries(context.Background(), map[int64][]int64{1: {11, 12}})
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	if len(b.pending) != 2 || len(b.pending[1]) != 3 || len(b.pending[2]) != 1 {
		t.Fatalf("pending: %v", b.pending)
	}
}

func TestArticleImages(t *testing.T) {
	e := entry(1, "Wallhaven", "w1", "https://wallhaven.example/w/1")
	e.ImageURL = "https://th.example/small/1.jpg"
	e.Content = `<p><a href="https://w.example/full/1.jpg"><img src="https://th.example/lg/1.jpg"></a></p>`
	if full, thumb := articleImages(e); full != "https://w.example/full/1.jpg" || thumb != e.ImageURL {
		t.Errorf("linked original: %q %q", full, thumb)
	}
	e.Content = "<p>text only</p>"
	if full, thumb := articleImages(e); full != e.ImageURL || thumb != e.ImageURL {
		t.Errorf("list image only: %q %q", full, thumb)
	}
	e.ImageURL, e.Content = "", `<img src="https://example.org/a.png">`
	if full, thumb := articleImages(e); full != "https://example.org/a.png" || thumb != full {
		t.Errorf("content image only: %q %q", full, thumb)
	}
	e.Content = `<img src="data:image/png;base64,AAAA">`
	if full, _ := articleImages(e); full != "" {
		t.Errorf("non-http image kept: %q", full)
	}
}

func TestSameShape(t *testing.T) {
	img := func(w, h int) *fetchedImage { return &fetchedImage{width: w, height: h} }
	portrait := img(3808, 5712)
	for _, c := range []struct {
		thumb *fetchedImage
		want  bool
	}{
		{img(432, 243), false}, // the feed's 16:9 crop of a portrait wallpaper
		{img(640, 960), true},
		{img(639, 960), true}, // rounding
		{img(0, 0), false},
		{nil, false},
	} {
		if got := sameShape(c.thumb, portrait); got != c.want {
			t.Errorf("sameShape(%+v): %v, want %v", c.thumb, got, c.want)
		}
	}
}
