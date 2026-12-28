package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// reqInfo is filled in while a request is handled, for the access log.
type reqInfo struct{ userID int64 }

type reqInfoKey struct{}

func setLogUser(r *http.Request, id int64) {
	if ri, ok := r.Context().Value(reqInfoKey{}).(*reqInfo); ok {
		ri.userID = id
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// quietPath reports requests logged only at debug level: assets, images,
// live updates and health checks, which would otherwise drown the log.
func quietPath(p string) bool {
	return strings.HasPrefix(p, "/static/") || strings.HasPrefix(p, "/img/") || p == "/events" || p == "/api/v1/events" || p == "/live/state" ||
		p == "/healthz" || p == "/readyz" || p == "/favicon.ico"
}

// accessLog logs one line per request: at info level for pages, the API and
// sign-in, debug for assets; server errors at error level. The query string
// is left out (it may hold codes and state).
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ri := &reqInfo{}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, ri)))
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		level := zerolog.InfoLevel
		switch {
		case sw.status >= 500:
			level = zerolog.ErrorLevel
		case quietPath(r.URL.Path) && sw.status < 400:
			level = zerolog.DebugLevel
		}
		e := s.log.WithLevel(level).Str("method", r.Method).Str("path", r.URL.Path).Int("status", sw.status).
			Dur("duration", time.Since(start)).Int64("bytes", sw.bytes).Str("ip", s.clientIP(r))
		if ri.userID != 0 {
			e = e.Int64("user_id", ri.userID)
		}
		e.Msg("Request")
	})
}
