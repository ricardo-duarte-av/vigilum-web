// Package sample serves a feed of test articles that covers everything the
// web and Android readers render: formatting, structure, images, tables,
// media, unsafe markup, international text and more. Its articles get new
// ids on every start, so a restart brings a fresh unread set; a "tick"
// article appears every 15 minutes, for live updates and notifications.
package sample

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Path is where the sample lives under the public URL.
const Path = "/sample/"

// TickEvery is how often a new tick article appears; the feed keeps the
// last few.
const (
	TickEvery = 15 * time.Minute
	keepTicks = 8
)

type Feed struct {
	base  string // public URL + /sample
	start time.Time
	now   func() time.Time

	mu     sync.Mutex
	images map[string][]byte
	tone   []byte
}

// New makes the sample for the server at publicURL, started at start.
func New(publicURL string, start time.Time) *Feed {
	return &Feed{
		base: strings.TrimSuffix(publicURL, "/") + strings.TrimSuffix(Path, "/"), start: start, now: time.Now,
		images: map[string][]byte{},
	}
}

// URL is the address to subscribe to (the page, which links the feed).
func (f *Feed) URL() string { return f.base + "/" }

// FeedURL is the feed itself.
func (f *Feed) FeedURL() string { return f.base + "/feed.xml" }

func (f *Feed) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Path+"{$}", f.page)
	mux.HandleFunc("GET "+Path+"feed.xml", f.feed)
	mux.HandleFunc("GET "+Path+"img/{name}", f.image)
	mux.HandleFunc("GET "+Path+"media/tone.wav", f.audio)
	mux.HandleFunc("GET "+Path+"media/clip.mp4", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "The sample video has no file: only its card and poster are tested.", http.StatusNotFound)
	})
	return mux
}

// page lets "subscribe to <url>" discover the feed and the site icon.
func (f *Feed) page(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>Vigilum sample feed</title>
<link rel="alternate" type="application/rss+xml" title="Vigilum sample feed" href="%[1]s/feed.xml">
<link rel="icon" type="image/png" sizes="64x64" href="%[1]s/img/icon.png"></head>
<body><h1>Vigilum sample feed</h1><p>Test articles for the Vigilum readers. Subscribe to this page's address in Vigilum.</p></body></html>`, f.base)
}

func (f *Feed) image(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(r.PathValue("name"), ".png")
	f.mu.Lock()
	data, ok := f.images[name]
	if !ok {
		if data, ok = renderImage(name); ok {
			f.images[name] = data
		}
	}
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (f *Feed) audio(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.tone == nil {
		f.tone = renderTone()
	}
	data := f.tone
	f.mu.Unlock()
	w.Header().Set("Content-Type", "audio/wav")
	http.ServeContent(w, r, "tone.wav", f.start, strings.NewReader(string(data)))
}

func (f *Feed) feed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "max-age=300")
	_, _ = w.Write([]byte(f.XML()))
}

// XML is the RSS document as of now.
func (f *Feed) XML() string {
	now := f.now()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:media="http://search.yahoo.com/mrss/" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:dc="http://purl.org/dc/elements/1.1/">
<channel>
<title>Vigilum sample feed</title>
`)
	fmt.Fprintf(&b, "<link>%s</link>\n<description>Test articles, made when the server started (%s).</description>\n",
		esc(f.URL()), f.start.UTC().Format(time.RFC1123))
	fmt.Fprintf(&b, "<image><url>%s</url><title>Vigilum sample feed</title><link>%s</link></image>\n", esc(f.base+"/img/icon.png"), esc(f.URL()))
	fmt.Fprintf(&b, "<lastBuildDate>%s</lastBuildDate>\n", now.UTC().Format(time.RFC1123Z))

	for _, t := range f.ticks(now) {
		f.item(&b, t, t.published)
	}
	all := append(append([]article{}, articles...), longArticle(), untitled, international)
	for _, a := range all {
		f.item(&b, tickOrFixed{article: a}, f.start.Add(-time.Duration(a.ageHours*float64(time.Hour))))
	}
	b.WriteString("</channel>\n</rss>\n")
	return b.String()
}

type tickOrFixed struct {
	article
	published time.Time
}

// ticks are the recent 15-minute articles since the start.
func (f *Feed) ticks(now time.Time) []tickOrFixed {
	n := int(now.Sub(f.start) / TickEvery)
	var out []tickOrFixed
	for k := n; k >= 1 && k > n-keepTicks; k-- {
		at := f.start.Add(time.Duration(k) * TickEvery)
		out = append(out, tickOrFixed{
			article: article{
				slug: fmt.Sprintf("tick-%d", k), title: fmt.Sprintf("Tick %d: a new article at %s UTC", k, at.UTC().Format("15:04")),
				image:   []string{"hero", "square", "poster", "wide"}[k%4],
				content: fmt.Sprintf(`<p>A new article every %d minutes, to try live updates and notifications. This is number %d.</p><img src="{img}/%s.png" alt="">`, int(TickEvery.Minutes()), k, []string{"hero", "square", "poster", "wide"}[k%4]),
			},
			published: at,
		})
	}
	return out
}

func (f *Feed) item(b *strings.Builder, a tickOrFixed, published time.Time) {
	expand := func(s string) string {
		return strings.NewReplacer("{img}", f.base+"/img", "{base}", f.base).Replace(s)
	}
	b.WriteString("<item>\n")
	if a.title != "" {
		fmt.Fprintf(b, "<title>%s</title>\n", esc(a.title))
	}
	fmt.Fprintf(b, "<link>%s</link>\n", esc(f.URL()+"#"+a.slug))
	fmt.Fprintf(b, "<guid isPermaLink=\"false\">vigilum-sample-%d-%s</guid>\n", f.start.Unix(), a.slug)
	fmt.Fprintf(b, "<pubDate>%s</pubDate>\n", published.UTC().Format(time.RFC1123Z))
	if a.author != "" {
		fmt.Fprintf(b, "<dc:creator>%s</dc:creator>\n", esc(a.author))
	}
	if a.image != "" {
		fmt.Fprintf(b, "<media:content url=\"%s\" medium=\"image\" type=\"image/png\"/>\n", esc(f.base+"/img/"+a.image+".png"))
	}
	if a.description != "" {
		fmt.Fprintf(b, "<description>%s</description>\n", esc(a.description))
	}
	if a.content != "" {
		fmt.Fprintf(b, "<content:encoded><![CDATA[%s]]></content:encoded>\n", expand(a.content))
	}
	if a.enclosure != "" {
		fmt.Fprintf(b, "<enclosure url=\"%s\" type=\"%s\" length=\"64044\"/>\n<itunes:duration>0:02</itunes:duration>\n",
			esc(f.base+a.enclosure), esc(a.enclosureType))
	}
	b.WriteString("</item>\n")
}

func esc(s string) string { return html.EscapeString(s) }
