package fetcher

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// iconRecheck is how often a feed's site icon is looked up again.
const iconRecheck = 7 * 24 * time.Hour

// updateIcon looks up the site's icon if it has not been checked recently.
// The feed's own image (or, when unknown, the stored icon) is the fallback.
func (f *Fetcher) updateIcon(ctx context.Context, feed *store.Feed, siteURL, feedImage string) {
	if !feed.IconCheckedAt.IsZero() && time.Since(feed.IconCheckedAt) < iconRecheck {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if siteURL == "" {
		siteURL = feed.SiteURL
	}
	if siteURL == "" {
		siteURL = feed.URL
	}
	icon := f.findIcon(ctx, siteURL)
	f.log.Debug().Int64("feed_id", feed.ID).Str("site", siteURL).Str("icon", icon).Msg("Looked up site icon")
	if icon == "" {
		icon = feedImage
	}
	if icon == "" {
		icon = feed.IconURL
	}
	if err := f.store.SetFeedIcon(context.WithoutCancel(ctx), feed.ID, icon, time.Now()); err != nil {
		f.log.Warn().Err(err).Int64("feed_id", feed.ID).Msg("Saving feed icon failed")
	}
	if icon != "" && f.prefetcher != nil {
		f.prefetcher.Prefetch(icon, iconWidths...)
	}
}

type iconCandidate struct {
	url   string
	score int
}

// findIcon returns the best working icon of a website, or "".
func (f *Fetcher) findIcon(ctx context.Context, site string) string {
	u, err := url.Parse(site)
	if err != nil || u.Host == "" {
		return ""
	}
	var candidates []iconCandidate
	if body, final, err := f.get(ctx, u); err == nil {
		candidates = linkedIcons(body, final)
		u = final
	}
	candidates = append(candidates, iconCandidate{url: u.ResolveReference(&url.URL{Path: "/favicon.ico"}).String(), score: 1})
	for i, c := range candidates {
		if i >= 4 {
			break
		}
		if f.isImage(ctx, c.url) {
			return c.url
		}
	}
	return ""
}

// linkedIcons returns the page's <link rel="…icon…"> entries, best first:
// apple-touch-icon, then larger raster icons; SVG last, because not every
// client (Android) can draw it.
func linkedIcons(body []byte, base *url.URL) []iconCandidate {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var out []iconCandidate
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == atom.Link {
			var rel, href, sizes, typ string
			for _, a := range n.Attr {
				switch a.Key {
				case "rel":
					rel = strings.ToLower(a.Val)
				case "href":
					href = strings.TrimSpace(a.Val)
				case "sizes":
					sizes = strings.ToLower(a.Val)
				case "type":
					typ = strings.ToLower(a.Val)
				}
			}
			if strings.Contains(rel, "icon") && !strings.Contains(rel, "mask-icon") && href != "" && !strings.HasPrefix(href, "data:") {
				if ref, err := url.Parse(href); err == nil {
					out = append(out, iconCandidate{url: base.ResolveReference(ref).String(), score: iconScore(rel, sizes, typ, href)})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	return out
}

func iconScore(rel, sizes, typ, href string) int {
	if typ == "image/svg+xml" || strings.HasSuffix(strings.ToLower(href), ".svg") {
		return 10
	}
	size := 32
	if f := strings.Fields(sizes); len(f) > 0 {
		if w, _, ok := strings.Cut(f[0], "x"); ok {
			if n, err := strconv.Atoi(w); err == nil {
				size = n
			}
		}
	}
	size = min(size, 512)
	if strings.Contains(rel, "apple-touch-icon") {
		if size == 32 {
			size = 180 // apple-touch-icons without sizes are 180×180
		}
		return 1000 + size
	}
	return 100 + size
}

// isImage checks that a URL serves an image.
func (f *Fetcher) isImage(ctx context.Context, raw string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", f.ua)
	req.Header.Set("Accept", "image/*")
	resp, err := f.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if strings.HasPrefix(http.DetectContentType(head), "image/") {
		return true
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.HasPrefix(ct, "image/") && len(head) > 0 && !bytes.Contains(bytes.ToLower(head), []byte("<html"))
}
