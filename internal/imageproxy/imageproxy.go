// Package imageproxy serves third-party images through Vigilum: browsers and
// apps only talk to this server, images are cached on disk, and common
// formats can be resized into thumbnails.
//
// URLs look like /img/<sig>/<base64url(original URL)>?w=<width>. The
// signature is an HMAC of the original URL, so only URLs Vigilum produced
// can be fetched; it is not an open proxy.
package imageproxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // register GIF decoding
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // register WebP decoding
	"golang.org/x/sync/singleflight"

	"github.com/ricardo-duarte-av/vigilum-web/internal/safehttp"
)

const (
	PathPrefix   = "/img/"
	maxImageSize = 20 << 20 // bytes
	maxPixels    = 40_000_000
	failTTL      = time.Hour
	// Responses are immutable: the URL names the content.
	cacheControl = "public, max-age=2592000, immutable"
	// Applied to every image response, so an SVG opened directly cannot run
	// scripts in Vigilum's origin.
	imageCSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox"
)

// Widths thumbnails are made at; requests round up to the next one.
var Widths = []int{64, 160, 320, 640, 960, 1280}

var (
	errNotImage = errors.New("not an image")
	errTooLarge = errors.New("image too large")
)

type Proxy struct {
	// stream fetches media: no overall timeout, so long episodes play.
	stream *http.Client
	key    []byte
	dir    string
	maxAge time.Duration
	client *http.Client
	ua     string
	log    zerolog.Logger

	group singleflight.Group
	mu    sync.Mutex
	fails map[string]time.Time // recent upstream failures, by URL

	queue chan prefetchJob
}

type prefetchJob struct {
	raw    string
	widths []int
}

const (
	prefetchWorkers = 2
	prefetchQueue   = 2000
)

// New creates a proxy. key signs URLs; dir holds the cache; files unused
// for maxAge are removed by Janitor.
func New(key []byte, dir string, maxAge time.Duration, allowPrivate bool, userAgent string, log zerolog.Logger) (*Proxy, error) {
	if len(key) < 16 {
		return nil, errors.New("image proxy key too short")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating image cache directory: %w", err)
	}
	return &Proxy{
		key: key, dir: dir, maxAge: maxAge, client: safehttp.NewClient(allowPrivate), stream: streamClient(allowPrivate), ua: userAgent,
		log: log.With().Str("component", "imageproxy").Logger(), fails: map[string]time.Time{},
		queue: make(chan prefetchJob, prefetchQueue),
	}, nil
}

func (p *Proxy) sign(raw string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

// URL returns the proxied path for an image. width 0 means the original
// size. Non-http(s) URLs return "".
func (p *Proxy) URL(raw string, width int) string {
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return ""
	}
	u := PathPrefix + p.sign(raw) + "/" + base64.RawURLEncoding.EncodeToString([]byte(raw))
	if w := snapWidth(width); w > 0 {
		u += "?w=" + strconv.Itoa(w)
	}
	return u
}

func snapWidth(w int) int {
	if w <= 0 {
		return 0
	}
	for _, s := range Widths {
		if w <= s {
			return s
		}
	}
	return Widths[len(Widths)-1]
}

// ServeHTTP handles GET /img/<sig>/<encoded>.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sig, enc, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, PathPrefix), "/")
	rawBytes, err := base64.RawURLEncoding.DecodeString(enc)
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(p.sign(string(rawBytes)))) {
		http.NotFound(w, r)
		return
	}
	raw := string(rawBytes)
	width, _ := strconv.Atoi(r.URL.Query().Get("w"))
	width = snapWidth(width)

	if p.recentlyFailed(raw) {
		http.NotFound(w, r)
		return
	}
	data, ctype, err := p.get(r.Context(), raw, width)
	if err != nil {
		if r.Context().Err() == nil {
			p.markFailed(raw)
			p.log.Debug().Err(err).Str("url", raw).Msg("Proxying image failed")
		}
		http.NotFound(w, r)
		return
	}
	etag := `"` + hex.EncodeToString(sha256Sum(data)[:8]) + `"`
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Cache-Control", cacheControl)
	h.Set("ETag", etag)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", imageCSP)
	h.Set("Cross-Origin-Resource-Policy", "same-site")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func sha256Sum(b []byte) []byte { s := sha256.Sum256(b); return s[:] }

func (p *Proxy) recentlyFailed(raw string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.fails[raw]
	if ok && time.Since(t) > failTTL {
		delete(p.fails, raw)
		return false
	}
	return ok
}

func (p *Proxy) markFailed(raw string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.fails) > 10000 {
		clear(p.fails)
	}
	p.fails[raw] = time.Now()
}

// --- Cache ---

func (p *Proxy) path(raw string, width int) string {
	sum := hex.EncodeToString(sha256Sum([]byte(raw)))
	name := sum
	if width > 0 {
		name += "-w" + strconv.Itoa(width)
	}
	return filepath.Join(p.dir, sum[:2], name)
}

// readCache returns a cached file and its content type, touching it so the
// janitor keeps it.
func (p *Proxy) readCache(path string) ([]byte, string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", false
	}
	ct, err := os.ReadFile(path + ".type")
	if err != nil {
		return nil, "", false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return data, string(ct), true
}

func (p *Proxy) writeCache(path string, data []byte, ctype string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		p.log.Warn().Err(err).Msg("Creating cache directory failed")
		return
	}
	// Write the type first: a data file without a type is ignored.
	if err := writeAtomic(path+".type", []byte(ctype)); err != nil {
		p.log.Warn().Err(err).Msg("Writing image cache failed")
		return
	}
	if err := writeAtomic(path, data); err != nil {
		p.log.Warn().Err(err).Msg("Writing image cache failed")
	}
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type result struct {
	data  []byte
	ctype string
}

// get returns the image at width (0: original), from cache or upstream.
func (p *Proxy) get(ctx context.Context, raw string, width int) ([]byte, string, error) {
	path := p.path(raw, width)
	if data, ct, ok := p.readCache(path); ok {
		return data, ct, nil
	}
	v, err, _ := p.group.Do(path, func() (any, error) {
		if data, ct, ok := p.readCache(path); ok {
			return result{data, ct}, nil
		}
		if width == 0 {
			// Detach from the request so a cancelled page load still fills the cache.
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			data, ct, err := p.fetch(fctx, raw)
			if err != nil {
				return nil, err
			}
			p.writeCache(path, data, ct)
			return result{data, ct}, nil
		}
		orig, ct, err := p.get(ctx, raw, 0)
		if err != nil {
			return nil, err
		}
		data, tct, err := thumbnail(orig, ct, width)
		if err != nil {
			// Not resizable (SVG, AVIF, ICO…): serve the original.
			return result{orig, ct}, nil
		}
		p.writeCache(path, data, tct)
		return result{data, tct}, nil
	})
	if err != nil {
		return nil, "", err
	}
	res := v.(result)
	return res.data, res.ctype, nil
}

// fetch downloads an image and checks that it is one.
func (p *Proxy) fetch(ctx context.Context, raw string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", p.ua)
	// Prefer formats that can be resized.
	req.Header.Set("Accept", "image/webp,image/png,image/jpeg,image/gif,image/svg+xml,image/*;q=0.8")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", safehttp.SimplifyError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageSize+1))
	if err != nil {
		return nil, "", safehttp.SimplifyError(err)
	}
	if len(data) > maxImageSize {
		return nil, "", errTooLarge
	}
	ct := imageType(data, resp.Header.Get("Content-Type"))
	if ct == "" {
		return nil, "", errNotImage
	}
	return data, ct, nil
}

// imageType sniffs the content; for formats Go's sniffer does not know it
// trusts an image/* header.
func imageType(data []byte, header string) string {
	sniffed := http.DetectContentType(data)
	if strings.HasPrefix(sniffed, "image/") {
		return sniffed
	}
	header = strings.ToLower(strings.TrimSpace(strings.Split(header, ";")[0]))
	switch {
	case header == "image/svg+xml" || (header == "" && looksLikeSVG(data)):
		return "image/svg+xml"
	case header == "image/avif", header == "image/x-icon", header == "image/vnd.microsoft.icon", header == "image/heic":
		return header
	case looksLikeSVG(data) && strings.HasPrefix(header, "image/"):
		return "image/svg+xml"
	}
	return ""
}

func looksLikeSVG(data []byte) bool {
	head := strings.ToLower(string(data[:min(len(data), 512)]))
	return strings.Contains(head, "<svg")
}

// thumbnail resizes JPEG, PNG, GIF and WebP images to width. Images already
// narrower are returned as they are.
func thumbnail(data []byte, ctype string, width int) ([]byte, string, error) {
	switch ctype {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return nil, "", errNotImage
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if cfg.Width*cfg.Height > maxPixels {
		return nil, "", errTooLarge
	}
	if cfg.Width <= width {
		return data, ctype, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	b := src.Bounds()
	height := max(1, b.Dy()*width/b.Dx())
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)

	var out bytes.Buffer
	if ctype == "image/png" || ctype == "image/gif" || ctype == "image/webp" {
		if hasAlpha(dst) {
			if err := png.Encode(&out, dst); err != nil {
				return nil, "", err
			}
			return out.Bytes(), "image/png", nil
		}
	}
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/jpeg", nil
}

func hasAlpha(img *image.RGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0xff {
			return true
		}
	}
	return false
}

// --- Prefetching ---

// Prefetch queues an image to be downloaded and resized to the given
// widths ahead of time, so pages (and app notifications) find it cached.
// It never blocks: when the queue is full the image is skipped and will be
// fetched on first view instead.
func (p *Proxy) Prefetch(raw string, widths ...int) {
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return
	}
	select {
	case p.queue <- prefetchJob{raw: raw, widths: widths}:
	default:
		p.log.Debug().Str("url", raw).Msg("Prefetch queue full, skipping image")
	}
}

func (p *Proxy) prefetchWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.queue:
			p.prefetch(ctx, job)
		}
	}
}

func (p *Proxy) prefetch(ctx context.Context, job prefetchJob) {
	if p.recentlyFailed(job.raw) {
		return
	}
	for _, w := range append([]int{0}, job.widths...) {
		if _, _, err := p.get(ctx, job.raw, snapWidth(w)); err != nil {
			if ctx.Err() == nil {
				p.markFailed(job.raw)
				p.log.Debug().Err(err).Str("url", job.raw).Msg("Prefetching image failed")
			}
			return
		}
	}
}

// Run starts the prefetch workers and the cache janitor; it returns when
// ctx is done.
func (p *Proxy) Run(ctx context.Context) {
	for range prefetchWorkers {
		go p.prefetchWorker(ctx)
	}
	p.Janitor(ctx)
}

// --- Janitor ---

// Janitor deletes cache files not used for maxAge, every hour.
func (p *Proxy) Janitor(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		p.sweep(time.Now().Add(-p.maxAge))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *Proxy) sweep(cutoff time.Time) {
	removed := 0
	_ = filepath.WalkDir(p.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".type") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) || (strings.HasPrefix(d.Name(), ".tmp-") && info.ModTime().Before(time.Now().Add(-time.Hour))) {
			_ = os.Remove(path)
			_ = os.Remove(path + ".type")
			removed++
		}
		return nil
	})
	if removed > 0 {
		p.log.Info().Int("files", removed).Msg("Removed unused cached images")
	}
}

// CachedURL returns the proxied URL of an image at width if that size is
// already cached in a format apps can draw without help (JPEG, PNG, GIF,
// WebP). ICO files, which are not resized, qualify at their original size.
// Push notifications only reference such images.
func (p *Proxy) CachedURL(raw string, width int) (string, bool) {
	if p.URL(raw, width) == "" {
		return "", false
	}
	cached := func(w int) string {
		path := p.path(raw, w)
		if _, err := os.Stat(path); err != nil {
			return ""
		}
		ct, err := os.ReadFile(path + ".type")
		if err != nil {
			return ""
		}
		return string(ct)
	}
	switch cached(snapWidth(width)) {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return p.URL(raw, width), true
	}
	switch cached(0) {
	case "image/x-icon", "image/vnd.microsoft.icon":
		return p.URL(raw, 0), true
	}
	return "", false
}

// Image returns an image resized to about width (0: original), fetching it
// through the proxy's cache. Non-http(s) URLs fail.
func (p *Proxy) Image(ctx context.Context, raw string, width int) ([]byte, string, error) {
	if p.URL(raw, width) == "" {
		return nil, "", errors.New("not an http(s) image URL")
	}
	if p.recentlyFailed(raw) {
		return nil, "", errors.New("image recently failed")
	}
	data, ct, err := p.get(ctx, raw, snapWidth(width))
	if err != nil {
		p.markFailed(raw)
	}
	return data, ct, err
}

// IsProxied reports whether a URL already points at the proxy.
func IsProxied(u string) bool { return strings.HasPrefix(u, PathPrefix) }

// ParseKey decodes a hex key from settings.
func ParseKey(s string) ([]byte, error) { return hex.DecodeString(s) }

func streamClient(allowPrivate bool) *http.Client {
	c := safehttp.NewClient(allowPrivate)
	c.Timeout = 0
	return c
}
