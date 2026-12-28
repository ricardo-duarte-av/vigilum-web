// Package web serves Vigilum's HTTP endpoints: pages, health checks and
// server discovery. The REST API for Android is mounted here later.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/version"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

//go:embed static
var staticFiles embed.FS

// Pinger reports whether a dependency (the database) is reachable.
type Pinger interface {
	Ping(ctx context.Context) error
}

type Server struct {
	cfg      config.Config
	db       Pinger
	accounts *service.Accounts
	feeds    *service.Feeds
	images   ImageProxy
	oidc     *oidcClient
	log      zerolog.Logger
	handler  http.Handler
	secure   bool // cookies get the Secure flag (public URL is https)

	authFailures *limiter // failed sign-in / setup attempts
	mailRequests *limiter // password-reset and similar email requests
	// subscribeLimit caps subscribe attempts, which make the server fetch URLs.
	subscribeLimit *limiter
	links          *pendingLinks
}

// ImageProxy serves third-party images (see package imageproxy).
type ImageProxy interface {
	http.Handler
	URL(raw string, width int) string
}

func New(cfg config.Config, db Pinger, accounts *service.Accounts, feeds *service.Feeds, images ImageProxy, log zerolog.Logger) *Server {
	s := &Server{
		images:         images,
		cfg:            cfg,
		db:             db,
		accounts:       accounts,
		feeds:          feeds,
		subscribeLimit: newLimiter(30, 10*time.Minute),
		log:            log.With().Str("component", "web").Logger(),
		secure:         strings.HasPrefix(cfg.Server.PublicURL, "https://"),
		authFailures:   newLimiter(10, 15*time.Minute),
		mailRequests:   newLimiter(5, time.Hour),
		links:          newPendingLinks(),
	}
	if cfg.OIDC.Enabled() {
		s.oidc = newOIDCClient(cfg)
	}
	mux := http.NewServeMux()
	s.routes(mux)

	cop := http.NewCrossOriginProtection()
	if u, err := url.Parse(cfg.Server.PublicURL); err == nil {
		// Allow form posts from the public origin even if a proxy rewrites Host.
		_ = cop.AddTrustedOrigin(u.Scheme + "://" + u.Host)
	}
	s.handler = s.securityHeaders(cop.Handler(s.withSession(s.setupGate(mux))))
	return s
}

func (s *Server) routes(mux *http.ServeMux) {
	static, _ := fs.Sub(staticFiles, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(time.Hour, http.FileServerFS(static))))
	if s.images != nil {
		// Signed URLs, so no session is needed (the Android app and
		// notifications can load them as well).
		mux.Handle("GET /img/", s.images)
	}

	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /.well-known/vigilum", s.handleWellKnown)

	mux.HandleFunc("GET /setup", s.handleSetupForm)
	mux.HandleFunc("POST /setup", s.handleSetup)
	mux.HandleFunc("GET /login", s.handleLoginForm)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("GET /register", s.handleRegisterForm)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("GET /verify-email", s.handleVerifyEmail)
	mux.HandleFunc("GET /forgot-password", s.handleForgotForm)
	mux.HandleFunc("POST /forgot-password", s.handleForgot)
	mux.HandleFunc("GET /reset-password", s.handleResetForm)
	mux.HandleFunc("POST /reset-password", s.handleReset)

	mux.HandleFunc("GET /auth/oidc/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /auth/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("GET /auth/oidc/confirm-link", s.handleConfirmLinkForm)
	mux.HandleFunc("POST /auth/oidc/confirm-link", s.handleConfirmLink)

	mux.HandleFunc("GET /{$}", s.requireUser(s.handleReader))
	mux.HandleFunc("GET /items/{id}", s.requireUser(s.handleItem))
	mux.HandleFunc("POST /items/{id}/{action}", s.requireUser(s.handleItemToggle))
	mux.HandleFunc("POST /entries/mark-all-read", s.requireUser(s.handleMarkAllRead))
	mux.HandleFunc("GET /feeds", s.requireUser(s.handleFeeds))
	mux.HandleFunc("POST /feeds/subscribe", s.requireUser(s.handleSubscribe))
	mux.HandleFunc("POST /feeds/import", s.requireUser(s.handleImportOPML))
	mux.HandleFunc("GET /feeds/export.opml", s.requireUser(s.handleExportOPML))
	mux.HandleFunc("POST /subscriptions/{id}", s.requireUser(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("action", "update")
		s.handleSubscriptionAction(w, r)
	}))
	mux.HandleFunc("POST /subscriptions/{id}/{action}", s.requireUser(s.handleSubscriptionAction))
	mux.HandleFunc("POST /folders", s.requireUser(s.handleCreateFolder))
	mux.HandleFunc("POST /folders/{id}/{action}", s.requireUser(s.handleFolderAction))
	mux.HandleFunc("GET /account", s.requireUser(s.handleAccount))
	mux.HandleFunc("POST /account/profile", s.requireUser(s.handleProfile))
	mux.HandleFunc("POST /account/password", s.requireUser(s.handlePassword))
	mux.HandleFunc("POST /account/sessions/end", s.requireUser(s.handleEndSessions))
	mux.HandleFunc("POST /account/sso/unlink", s.requireUser(s.handleUnlinkSSO))

	mux.HandleFunc("GET /admin", s.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
	}))
	mux.HandleFunc("GET /admin/users", s.requireAdmin(s.handleAdminUsers))
	mux.HandleFunc("POST /admin/users/{id}/{action}", s.requireAdmin(s.handleAdminUserAction))
	mux.HandleFunc("GET /admin/settings", s.requireAdmin(s.handleAdminSettings))
	mux.HandleFunc("POST /admin/settings/registration", s.requireAdmin(s.handleRegistrationMode))
	mux.HandleFunc("POST /admin/invites", s.requireAdmin(s.handleCreateInvite))
	mux.HandleFunc("POST /admin/invites/{id}/revoke", s.requireAdmin(s.handleRevokeInvite))
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// --- Health and discovery ---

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

func (s *Server) handleWellKnown(w http.ResponseWriter, r *http.Request) {
	mode, err := s.accounts.RegistrationMode(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	doc := WellKnown{
		Server:       "vigilum",
		Version:      version.Version,
		PublicURL:    s.cfg.Server.PublicURL,
		Registration: string(mode),
		// FCM and UnifiedPush are advertised once the push milestone lands.
	}
	if s.cfg.OIDC.Enabled() {
		doc.SSO = &WellKnownSSO{Label: s.cfg.OIDC.ButtonLabel}
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, doc)
}

// --- Rendering helpers ---

func (s *Server) shell(w http.ResponseWriter, r *http.Request, title string) views.Shell {
	sh := views.Shell{Title: title, User: currentUser(r)}
	sh.Flash, sh.FlashErr = s.takeFlash(w, r)
	return sh
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	ctx := r.Context()
	if s.images != nil {
		ctx = views.WithImages(ctx, s.images)
	}
	if err := c.Render(ctx, w); err != nil {
		s.log.Error().Err(err).Str("path", r.URL.Path).Msg("Rendering page failed")
	}
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error().Err(err).Str("method", r.Method).Str("path", r.URL.Path).Msg("Request failed")
	s.render(w, r, http.StatusInternalServerError, views.Message(views.Shell{Title: "Error", User: currentUser(r)},
		"Something went wrong", "The server could not complete this request. Try again; if it keeps happening, check the server log.", "/", "Home"))
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusNotFound, views.Message(views.Shell{Title: "Not found", User: currentUser(r)},
		"Not found", "This page does not exist.", "/", "Home"))
}

// userError returns the message to show for err, if it is a user-facing one.
func userError(err error) (string, bool) {
	var ve service.ValidationError
	if errors.As(err, &ve) {
		return ve.Msg, true
	}
	for _, known := range []error{
		service.ErrInvalidCredentials, service.ErrAccountDisabled, service.ErrEmailNotVerified,
		service.ErrRegistrationClosed, service.ErrInviteRequired, service.ErrInviteInvalid,
		service.ErrLastLocalAdmin, service.ErrNotAdmin, service.ErrSelf, service.ErrSetupDone,
		service.ErrSetupToken, service.ErrTokenInvalid, service.ErrWrongPassword, service.ErrLastSignInMethod,
		service.ErrNoPassword, service.ErrSSOEmailTaken, service.ErrSSONoEmail, service.ErrSSOCantLink,
		store.ErrNotFound,
	} {
		if errors.Is(err, known) {
			return known.Error(), true
		}
	}
	return "", false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func cacheFor(d time.Duration, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age="+itoa(int(d.Seconds())))
		h.ServeHTTP(w, r)
	})
}
