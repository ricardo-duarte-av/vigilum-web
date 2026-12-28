// Package web serves Vigilum's HTTP endpoints: pages, health checks and
// server discovery. The REST API for Android is mounted here later.
package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/version"
)

// Pinger reports whether a dependency (the database) is reachable.
type Pinger interface {
	Ping(ctx context.Context) error
}

type Server struct {
	cfg config.Config
	db  Pinger
	log zerolog.Logger
	mux *http.ServeMux
}

func New(cfg config.Config, db Pinger, log zerolog.Logger) *Server {
	s := &Server{cfg: cfg, db: db, log: log, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /.well-known/vigilum", s.handleWellKnown)
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.log.Warn().Err(err).Msg("Readiness check failed")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// WellKnown is the server discovery document read by clients.
type WellKnown struct {
	Server       string        `json:"server"`
	Version      string        `json:"version"`
	PublicURL    string        `json:"public_url"`
	Registration string        `json:"registration"`
	SSO          *WellKnownSSO `json:"sso,omitempty"`
	Push         WellKnownPush `json:"push"`
}

type WellKnownSSO struct {
	Label string `json:"label"`
}

type WellKnownPush struct {
	// FCM is set when the server can send FCM messages. Clients compare
	// ProjectID with their own Firebase project and fall back otherwise.
	FCM         *WellKnownFCM `json:"fcm,omitempty"`
	UnifiedPush bool          `json:"unifiedpush"`
}

type WellKnownFCM struct {
	ProjectID string `json:"project_id"`
}

func (s *Server) handleWellKnown(w http.ResponseWriter, _ *http.Request) {
	doc := WellKnown{
		Server:       "vigilum",
		Version:      version.Version,
		PublicURL:    s.cfg.Server.PublicURL,
		Registration: string(s.cfg.Registration),
		// FCM and UnifiedPush are advertised once the push milestone lands.
	}
	if s.cfg.OIDC.Enabled() {
		doc.SSO = &WellKnownSSO{Label: s.cfg.OIDC.ButtonLabel}
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Vigilum</title></head>` +
		`<body><h1>Vigilum</h1><p>Coming soon.</p></body></html>`))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
