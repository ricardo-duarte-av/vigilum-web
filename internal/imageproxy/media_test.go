package imageproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMediaProxy(t *testing.T) {
	audio := strings.Repeat("A", 1000)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ep.mp3":
			w.Header().Set("Content-Type", "audio/mpeg")
			http.ServeContent(w, r, "ep.mp3", time.Time{}, strings.NewReader(audio))
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<script>alert(1)</script>"))
		}
	}))
	defer origin.Close()
	p := newTestProxy(t, true)

	serve := func(path, rng string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), "GET", path, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		rec := httptest.NewRecorder()
		p.ServeMedia(rec, req)
		return rec
	}
	u := p.MediaURL(origin.URL + "/ep.mp3")
	if !strings.HasPrefix(u, MediaPrefix) {
		t.Fatalf("url %q", u)
	}
	if rec := serve(u, ""); rec.Code != 200 || rec.Body.Len() != 1000 || rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("full: %d %d %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Type"))
	}
	rec := serve(u, "bytes=100-199")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 || rec.Header().Get("Content-Range") != "bytes 100-199/1000" {
		t.Fatalf("range: %d %d %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Range"))
	}
	if rec := serve(p.MediaURL(origin.URL+"/page"), ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("html passed as media: %d", rec.Code)
	}
	// Image signatures do not work for media, and vice versa.
	img := p.URL(origin.URL+"/ep.mp3", 0)
	if rec := serve(MediaPrefix+strings.TrimPrefix(img, PathPrefix), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("image signature accepted: %d", rec.Code)
	}
	if p.MediaURL("javascript:alert(1)") != "" {
		t.Fatal("non-http url")
	}
}
