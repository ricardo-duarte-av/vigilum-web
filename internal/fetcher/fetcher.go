// Package fetcher downloads and parses feeds, politely: conditional
// requests, per-host limits, backoff on errors and Retry-After.
package fetcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/rs/zerolog"
	"go.mau.fi/util/retryafter"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/safehttp"
	"github.com/ricardo-duarte-av/vigilum-web/internal/sanitize"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/version"
)

const (
	maxBodySize = 10 << 20 // 10 MiB
	maxInterval = 24 * time.Hour
	tick        = 30 * time.Second
	acceptHdr   = "application/rss+xml, application/atom+xml, application/feed+json, application/json;q=0.9, " +
		"application/xml;q=0.9, text/xml;q=0.8, text/html;q=0.5, */*;q=0.3"
)

// Notifier is told which new entries (item IDs) each user got from a fetch.
type Notifier interface {
	NewEntries(ctx context.Context, perUser map[int64][]int64)
}

// Notifiers tells each of its notifiers (push, the Matrix bot).
type Notifiers []Notifier

func (ns Notifiers) NewEntries(ctx context.Context, perUser map[int64][]int64) {
	for _, n := range ns {
		n.NewEntries(ctx, perUser)
	}
}

type Fetcher struct {
	store    *store.Store
	client   *http.Client
	interval time.Duration
	workers  int
	ua       string

	prefetcher ImagePrefetcher
	observer   func(userIDs []int64)
	log        zerolog.Logger
	notifier   Notifier

	mu       sync.Mutex
	inflight map[int64]bool
	hosts    map[string]bool

	// Counters for the periodic summary in the log.
	nFetched, nUnchanged, nFailed, nNew atomic.Int64
}

// summaryEvery is how often Run logs fetch totals at info level.
const summaryEvery = time.Hour

func New(st *store.Store, cfg config.Config, notifier Notifier, log zerolog.Logger) *Fetcher {
	return &Fetcher{
		store:    st,
		client:   safehttp.NewClient(cfg.Fetcher.AllowPrivate),
		interval: cfg.Fetcher.Interval,
		workers:  cfg.Fetcher.Workers,
		ua:       UserAgent(cfg),
		log:      log.With().Str("component", "fetcher").Logger(),
		notifier: notifier,
		inflight: map[int64]bool{},
		hosts:    map[string]bool{},
	}
}

// Run fetches due feeds until ctx is done.
func (f *Fetcher) Run(ctx context.Context) {
	f.log.Info().Dur("interval", f.interval).Int("workers", f.workers).Msg("Feed fetcher started")
	sem := make(chan struct{}, f.workers)
	t := time.NewTicker(tick)
	defer t.Stop()
	nextSummary := time.Now().Add(summaryEvery)
	for {
		if time.Now().After(nextSummary) {
			nextSummary = time.Now().Add(summaryEvery)
			f.logSummary()
		}
		feeds, err := f.store.DueFeeds(ctx, time.Now(), f.workers*4)
		if err != nil && ctx.Err() == nil {
			f.log.Error().Err(err).Msg("Listing due feeds failed")
		}
		for _, feed := range feeds {
			if !f.claim(feed) {
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				f.release(feed)
				return
			}
			go func() {
				defer func() { <-sem }()
				defer f.release(feed)
				_ = f.fetch(ctx, feed)
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// claim marks a feed (and its host) busy. It fails if either already is,
// so each host gets one request at a time.
func (f *Fetcher) claim(feed *store.Feed) bool {
	host := hostOf(feed.URL)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inflight[feed.ID] || f.hosts[host] {
		return false
	}
	f.inflight[feed.ID], f.hosts[host] = true, true
	return true
}

func (f *Fetcher) release(feed *store.Feed) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.inflight, feed.ID)
	delete(f.hosts, hostOf(feed.URL))
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return strings.ToLower(u.Hostname())
	}
	return raw
}

// FetchNow fetches one feed right away (e.g. after subscribing). If the
// feed or its host is busy, it waits briefly and then gives up silently.
func (f *Fetcher) FetchNow(ctx context.Context, feed *store.Feed) error {
	for range 20 {
		if f.claim(feed) {
			defer f.release(feed)
			return f.fetch(ctx, feed)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil
}

// fetch downloads, parses and stores one feed, and records the outcome.
func (f *Fetcher) fetch(ctx context.Context, feed *store.Feed) error {
	now := time.Now()
	log := f.log.With().Int64("feed_id", feed.ID).Str("url", feed.URL).Logger()
	res := store.FetchResult{FeedID: feed.ID, FetchedAt: now, ETag: feed.ETag, LastModified: feed.LastModified}

	fail := func(err error, retryAfter time.Duration) error {
		res.Error = err.Error()
		backoff := f.interval << min(feed.ErrorCount+1, 6)
		res.NextFetchAt = now.Add(jitter(min(max(backoff, retryAfter), maxInterval)))
		f.nFailed.Add(1)
		// Warn when a feed starts failing; repeats are debug, the daily
		// admin report covers feeds that keep failing.
		e := log.Debug()
		if feed.ErrorCount == 0 {
			e = log.Warn()
		}
		e.Err(err).Int("errors_in_row", feed.ErrorCount+1).Time("next", res.NextFetchAt).Msg("Fetch failed")
		if rerr := f.store.RecordFetch(context.WithoutCancel(ctx), res); rerr != nil {
			log.Error().Err(rerr).Msg("Recording fetch failed")
		}
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feed.URL, nil)
	if err != nil {
		return fail(err, 0)
	}
	req.Header.Set("User-Agent", f.ua)
	req.Header.Set("Accept", acceptHdr)
	if feed.ETag != "" {
		req.Header.Set("If-None-Match", feed.ETag)
	}
	if feed.LastModified != "" {
		req.Header.Set("If-Modified-Since", feed.LastModified)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return fail(safehttp.SimplifyError(err), 0)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotModified:
		res.Success = true
		res.NextFetchAt = now.Add(f.nextInterval(resp))
		if err := f.store.RecordFetch(ctx, res); err != nil {
			return err
		}
		f.nFetched.Add(1)
		f.nUnchanged.Add(1)
		f.logRecovered(log, feed)
		f.updateIcon(ctx, feed, "", "")
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return fail(fmt.Errorf("server busy (HTTP %d)", resp.StatusCode), retryafter.Parse(resp.Header.Get("Retry-After"), f.interval))
	case resp.StatusCode >= 400:
		return fail(fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)), 0)
	}

	body, err := readLimited(resp.Body)
	if err != nil {
		return fail(err, 0)
	}
	parsed, err := gofeed.NewParser().Parse(bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("not a valid RSS, Atom or JSON feed: %w", err), 0)
	}

	base := resp.Request.URL
	if site, err := url.Parse(parsed.Link); err == nil && site.IsAbs() {
		base = site
	}
	items := make([]*store.Item, 0, len(parsed.Items))
	seen := map[string]bool{}
	for _, it := range parsed.Items {
		if it == nil {
			continue
		}
		si := convertItem(parsed, it, base, now)
		if seen[si.GUID] {
			continue
		}
		seen[si.GUID] = true
		items = append(items, si)
	}
	perUser, err := f.store.StoreItems(ctx, feed.ID, items)
	if err != nil {
		log.Error().Err(err).Msg("Storing items failed")
		return fail(errors.New("storing items failed"), 0)
	}
	f.prefetchItems(items)

	res.Success = true
	res.ETag = resp.Header.Get("ETag")
	res.LastModified = resp.Header.Get("Last-Modified")
	res.NextFetchAt = now.Add(f.nextInterval(resp))
	var feedImage string
	res.Title, res.SiteURL, res.Description, feedImage = feedMeta(parsed, base)
	if err := f.store.RecordFetch(ctx, res); err != nil {
		return err
	}
	f.updateIcon(ctx, feed, res.SiteURL, feedImage)
	if len(perUser) > 0 && f.observer != nil {
		users := make([]int64, 0, len(perUser))
		for id := range perUser {
			users = append(users, id)
		}
		f.observer(users)
	}
	// A feed's first fetch brings in its backlog, not news: notify only
	// about entries found on later fetches.
	if len(perUser) > 0 && f.notifier != nil && !feed.LastSuccessAt.IsZero() {
		f.notifier.NewEntries(ctx, perUser)
	}
	f.nFetched.Add(1)
	f.logRecovered(log, feed)
	newItems := map[int64]bool{}
	for _, ids := range perUser {
		for _, id := range ids {
			newItems[id] = true
		}
	}
	f.nNew.Add(int64(len(newItems)))
	if len(newItems) > 0 {
		log.Info().Int("new", len(newItems)).Int("subscribers", len(perUser)).Msg("New articles")
	} else {
		log.Debug().Int("items", len(items)).Msg("Feed fetched, nothing new")
	}
	return nil
}

func (f *Fetcher) logRecovered(log zerolog.Logger, feed *store.Feed) {
	if feed.ErrorCount > 0 {
		log.Info().Int("errors_before", feed.ErrorCount).Msg("Feed is working again")
	}
}

// logSummary logs and resets the fetch counters.
func (f *Fetcher) logSummary() {
	fetched, failed := f.nFetched.Swap(0), f.nFailed.Swap(0)
	unchanged, newItems := f.nUnchanged.Swap(0), f.nNew.Swap(0)
	if fetched+failed == 0 {
		return
	}
	f.log.Info().Int64("fetched", fetched).Int64("unchanged", unchanged).Int64("failed", failed).
		Int64("new_articles", newItems).Dur("period", summaryEvery).Msg("Fetch summary")
}

// nextInterval is the configured interval, stretched (up to 6 h) if the
// server asks for longer caching.
func (f *Fetcher) nextInterval(resp *http.Response) time.Duration {
	d := f.interval
	for _, part := range strings.Split(resp.Header.Get("Cache-Control"), ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "max-age="); ok {
			if secs, err := strconv.Atoi(v); err == nil {
				d = max(d, min(time.Duration(secs)*time.Second, 6*time.Hour))
			}
		}
	}
	return jitter(d)
}

// jitter spreads fetches by ±10% so feeds don't all fall due together.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d))
}

func readLimited(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBodySize+1))
	if err != nil {
		return nil, safehttp.SimplifyError(err)
	}
	if len(b) > maxBodySize {
		return nil, errors.New("feed is larger than 10 MiB")
	}
	return b, nil
}

// ImagePrefetcher downloads images ahead of time (see imageproxy.Proxy).
type ImagePrefetcher interface {
	Prefetch(raw string, widths ...int)
}

// SetPrefetcher makes the fetcher queue the images of new and changed items
// and site icons.
func (f *Fetcher) SetPrefetcher(p ImagePrefetcher) { f.prefetcher = p }

// SetObserver is called with the users who got new entries from a fetch,
// including a feed's first fetch (unlike the notifier).
func (f *Fetcher) SetObserver(o func(userIDs []int64)) { f.observer = o }

// Widths the web UI shows images at: list thumbnails and cards (320, 640),
// the article (1280) and icons (64, 160 for card placeholders).
var (
	leadImageWidths = []int{320, 640, 1280}
	iconWidths      = []int{64, 160}
)

// contentImages is how many images in an article body are prefetched.
const contentImages = 5

func (f *Fetcher) prefetchItems(items []*store.Item) {
	if f.prefetcher == nil {
		return
	}
	for _, it := range items {
		if !it.Changed {
			continue
		}
		if it.ImageURL != "" {
			f.prefetcher.Prefetch(it.ImageURL, leadImageWidths...)
		}
		for _, src := range sanitize.ImageSources(it.Content, contentImages) {
			if src != it.ImageURL {
				f.prefetcher.Prefetch(src, 1280)
			}
		}
	}
}

// UserAgent is the User-Agent Vigilum sends to websites.
func UserAgent(cfg config.Config) string {
	return fmt.Sprintf("Vigilum/%s (+%s)", version.Version, strings.TrimRight(cfg.Server.PublicURL, "/"))
}

// --- Discovery ---

// Candidate is a feed found at a URL.
type Candidate struct {
	URL   string
	Title string
}

var feedTypes = map[string]bool{
	"application/rss+xml": true, "application/atom+xml": true, "application/feed+json": true,
	"application/json": true, "application/xml": true, "text/xml": true,
}

// Discover finds feeds at a URL: the URL itself if it is a feed, else the
// feeds a web page links to, else feeds at common paths of that site.
func (f *Fetcher) Discover(ctx context.Context, raw string) ([]Candidate, error) {
	u, err := normalizeURL(raw)
	if err != nil {
		return nil, err
	}
	body, final, err := f.get(ctx, u)
	if err != nil {
		return nil, err
	}
	if parsed, err := gofeed.NewParser().Parse(bytes.NewReader(body)); err == nil {
		return []Candidate{{URL: final.String(), Title: sanitize.Text(parsed.Title)}}, nil
	}
	if c := linkedFeeds(body, final); len(c) > 0 {
		return c, nil
	}
	for _, p := range []string{"/feed", "/rss", "/feed.xml", "/rss.xml", "/atom.xml", "/index.xml", "/feed.json"} {
		try := final.ResolveReference(&url.URL{Path: p})
		b, fin, err := f.get(ctx, try)
		if err != nil {
			continue
		}
		if parsed, err := gofeed.NewParser().Parse(bytes.NewReader(b)); err == nil {
			return []Candidate{{URL: fin.String(), Title: sanitize.Text(parsed.Title)}}, nil
		}
	}
	return nil, errors.New("no feed found at this address")
}

func (f *Fetcher) get(ctx context.Context, u *url.URL) ([]byte, *url.URL, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", f.ua)
	req.Header.Set("Accept", acceptHdr)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, nil, safehttp.SimplifyError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	b, err := readLimited(resp.Body)
	return b, resp.Request.URL, err
}

// linkedFeeds returns <link rel="alternate"> feeds of an HTML page.
func linkedFeeds(body []byte, base *url.URL) []Candidate {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var out []Candidate
	seen := map[string]bool{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == atom.Link {
			var rel, typ, href, title string
			for _, a := range n.Attr {
				switch a.Key {
				case "rel":
					rel = strings.ToLower(a.Val)
				case "type":
					typ, _, _ = mime.ParseMediaType(a.Val)
				case "href":
					href = a.Val
				case "title":
					title = a.Val
				}
			}
			if strings.Contains(rel, "alternate") && feedTypes[typ] && href != "" {
				if ref, err := url.Parse(href); err == nil {
					abs := base.ResolveReference(ref).String()
					if !seen[abs] && !strings.Contains(abs, "/comments/feed") {
						seen[abs] = true
						out = append(out, Candidate{URL: abs, Title: title})
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return out
}

// normalizeURL accepts "example.org/feed" style input.
func normalizeURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("enter a feed or website address")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("enter a valid http or https address")
	}
	u.Fragment = ""
	return u, nil
}

// NormalizeURL is normalizeURL for other packages (e.g. OPML import).
func NormalizeURL(raw string) (string, error) {
	u, err := normalizeURL(raw)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}
