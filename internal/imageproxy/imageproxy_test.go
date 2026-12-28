package imageproxy

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func testPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 100, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func newTestProxy(t *testing.T, allowPrivate bool) *Proxy {
	t.Helper()
	p, err := New([]byte("0123456789abcdef0123456789abcdef"), t.TempDir(), 24*time.Hour, allowPrivate, "Vigilum/test", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func get(t *testing.T, p *Proxy, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", path, nil))
	return rec
}

func TestProxy(t *testing.T) {
	var hits atomic.Int32
	big := testPNG(800, 400)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/big.png":
			_, _ = w.Write(big)
		case "/logo.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		case "/page.html":
			_, _ = w.Write([]byte("<html><body>not an image</body></html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	p := newTestProxy(t, true)

	u := p.URL(upstream.URL+"/big.png", 0)
	rec := get(t, p, u)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), big) {
		t.Fatalf("original: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Error("missing security or cache headers")
	}

	// Thumbnail: width 300 snaps to 320; served from the cached original.
	rec = get(t, p, p.URL(upstream.URL+"/big.png", 300))
	if rec.Code != 200 {
		t.Fatalf("thumbnail: %d", rec.Code)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || cfg.Width != 320 || cfg.Height != 160 {
		t.Fatalf("thumbnail size: %+v %v (%s)", cfg, err, rec.Header().Get("Content-Type"))
	}
	get(t, p, p.URL(upstream.URL+"/big.png", 300))
	if hits.Load() != 1 {
		t.Errorf("upstream hits: %d, want 1", hits.Load())
	}

	// Conditional request.
	req := httptest.NewRequestWithContext(t.Context(), "GET", u, nil)
	req.Header.Set("If-None-Match", get(t, p, u).Header().Get("ETag"))
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", rec.Code)
	}

	// Tampered signature, non-images and missing images are 404.
	if rec := get(t, p, strings.Replace(u, "/img/", "/img/A", 1)); rec.Code != 404 {
		t.Errorf("bad signature: %d", rec.Code)
	}
	if rec := get(t, p, p.URL(upstream.URL+"/page.html", 0)); rec.Code != 404 {
		t.Errorf("non-image: %d", rec.Code)
	}
	if rec := get(t, p, p.URL(upstream.URL+"/missing.png", 0)); rec.Code != 404 {
		t.Errorf("missing: %d", rec.Code)
	}

	// SVG is served as-is (not resized) with the sandbox CSP.
	rec = get(t, p, p.URL(upstream.URL+"/logo.svg", 64))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("svg: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}

	if p.URL("javascript:alert(1)", 0) != "" || p.URL("data:image/png;base64,xx", 0) != "" {
		t.Error("non-http URLs must not be proxied")
	}
}

func TestPrivateAddressesBlocked(t *testing.T) {
	var hit atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Store(true) }))
	defer upstream.Close()
	p := newTestProxy(t, false)
	if rec := get(t, p, p.URL(upstream.URL+"/x.png", 0)); rec.Code != 404 || hit.Load() {
		t.Fatalf("private address: %d hit=%v", rec.Code, hit.Load())
	}
}

func TestJanitor(t *testing.T) {
	p := newTestProxy(t, true)
	path := p.path("https://example.org/a.png", 0)
	p.writeCache(path, []byte("x"), "image/png")
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(path, old, old)
	fresh := p.path("https://example.org/b.png", 0)
	p.writeCache(fresh, []byte("y"), "image/png")
	p.sweep(time.Now().Add(-24 * time.Hour))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("old file kept")
	}
	if _, err := os.Stat(path + ".type"); !os.IsNotExist(err) {
		t.Error("old type file kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh file removed")
	}
}

func TestPrefetch(t *testing.T) {
	var hits atomic.Int32
	big := testPNG(800, 400)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(big)
	}))
	defer upstream.Close()
	p := newTestProxy(t, true)
	go p.Run(t.Context())

	raw := upstream.URL + "/big.png"
	p.Prefetch(raw, 320, 640)
	p.Prefetch("ftp://ignored/x.png")
	deadline := time.Now().Add(5 * time.Second)
	for _, w := range []int{0, 320, 640} {
		for {
			if _, err := os.Stat(p.path(raw, w)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("width %d not prefetched", w)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Viewing it later needs no download.
	if rec := get(t, p, p.URL(raw, 640)); rec.Code != 200 || hits.Load() != 1 {
		t.Errorf("after prefetch: %d, upstream hits %d", rec.Code, hits.Load())
	}
}
