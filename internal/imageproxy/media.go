package imageproxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"mime"
	"net/http"
	"strings"
)

// MediaPrefix is where proxied audio and video are served:
// /media/<sig>/<base64url(original URL)>. Media is streamed, not cached,
// and Range requests pass through so players can seek.
const MediaPrefix = "/media/"

func (p *Proxy) signMedia(raw string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte("media\x00"))
	m.Write([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

// MediaURL returns the proxied path for audio or video; "" for URLs that
// are not http(s).
func (p *Proxy) MediaURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return ""
	}
	return MediaPrefix + p.signMedia(raw) + "/" + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// Headers passed from the player to the origin and back.
var (
	mediaRequestHeaders  = []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"}
	mediaResponseHeaders = []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"}
)

// mediaType reports whether a response may be passed on as media: audio,
// video, or the generic types podcasts are often served with.
func mediaType(header string) bool {
	t, _, err := mime.ParseMediaType(header)
	if err != nil {
		return header == ""
	}
	return strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/") ||
		t == "application/octet-stream" || t == "binary/octet-stream" || t == "application/ogg" ||
		t == "application/vnd.apple.mpegurl" || t == "application/x-mpegurl"
}

// ServeMedia handles GET /media/<sig>/<encoded>.
func (p *Proxy) ServeMedia(w http.ResponseWriter, r *http.Request) {
	sig, enc, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, MediaPrefix), "/")
	rawBytes, err := base64.RawURLEncoding.DecodeString(enc)
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(p.signMedia(string(rawBytes)))) {
		http.NotFound(w, r)
		return
	}
	raw := string(rawBytes)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, raw, nil)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req.Header.Set("User-Agent", p.ua)
	for _, h := range mediaRequestHeaders {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := p.stream.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			p.log.Debug().Err(err).Str("url", raw).Msg("Proxying media failed")
		}
		http.Error(w, "media unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent:
		http.Error(w, "media unavailable", http.StatusBadGateway)
		return
	case !mediaType(resp.Header.Get("Content-Type")):
		http.Error(w, "not audio or video", http.StatusBadGateway)
		return
	}
	h := w.Header()
	for _, k := range mediaResponseHeaders {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	h.Set("Cache-Control", "private, max-age=3600")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", "same-site")
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}
