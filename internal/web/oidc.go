package web

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/ricardo-duarte-av/vigilum-web/internal/auth"
	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

const (
	oidcStateCookie = "vigilum_oidc"
	linkCookie      = "vigilum_link"
	oidcCookiePath  = "/auth/oidc/"
	oidcFlowTTL     = 10 * time.Minute
)

// oidcClient discovers the provider lazily, so Vigilum still starts when the
// provider is down, and retries on the next sign-in.
type oidcClient struct {
	cfg config.Config

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
	issuer   string
}

func newOIDCClient(cfg config.Config) *oidcClient { return &oidcClient{cfg: cfg} }

func (o *oidcClient) get(ctx context.Context) (*oauth2.Config, *oidc.IDTokenVerifier, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.oauth != nil {
		return o.oauth, o.verifier, o.issuer, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(ctx, o.cfg.OIDC.Issuer)
	if err != nil {
		return nil, nil, "", fmt.Errorf("discovering OIDC provider: %w", err)
	}
	o.provider = p
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.OIDC.ClientID})
	o.oauth = &oauth2.Config{
		ClientID:     o.cfg.OIDC.ClientID,
		ClientSecret: o.cfg.OIDC.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  strings.TrimRight(o.cfg.Server.PublicURL, "/") + "/auth/oidc/callback",
		Scopes:       []string{oidc.ScopeOpenID, "email", "profile"},
	}
	// The issuer as the provider reports it, used to key linked identities.
	var meta struct {
		Issuer string `json:"issuer"`
	}
	if err := p.Claims(&meta); err != nil || meta.Issuer == "" {
		meta.Issuer = o.cfg.OIDC.Issuer
	}
	o.issuer = meta.Issuer
	return o.oauth, o.verifier, o.issuer, nil
}

// oidcFlow is kept in a short-lived cookie between login and callback.
type oidcFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Link     bool   `json:"l"`
}

func (s *Server) ssoUnavailable(w http.ResponseWriter, r *http.Request) bool {
	if s.oidc != nil {
		return false
	}
	s.notFound(w, r)
	return true
}

func (s *Server) ssoError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, r, status, views.Message(s.shell(w, r, "Sign-in failed"), "SSO sign-in failed", msg, "/login", "Back to sign in"))
}

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.ssoUnavailable(w, r) {
		return
	}
	link := r.URL.Query().Get("link") == "1"
	if link && currentUser(r) == nil {
		http.Redirect(w, r, "/login?next=/account", http.StatusSeeOther)
		return
	}
	oauth, _, _, err := s.oidc.get(r.Context())
	if err != nil {
		s.log.Error().Err(err).Msg("OIDC provider unavailable")
		s.ssoError(w, r, http.StatusBadGateway, "The SSO provider is not reachable right now. Try again later, or sign in with your password.")
		return
	}
	state, _ := auth.NewToken()
	nonce, _ := auth.NewToken()
	flow := oidcFlow{State: state, Nonce: nonce, Verifier: oauth2.GenerateVerifier(), Next: safeNext(r.URL.Query().Get("next")), Link: link}
	raw, _ := json.Marshal(flow)
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: base64.RawURLEncoding.EncodeToString(raw), Path: oidcCookiePath,
		MaxAge: int(oidcFlowTTL.Seconds()), HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(flow.Verifier)), http.StatusFound)
}

func (s *Server) readFlow(r *http.Request) (*oidcFlow, error) {
	c, err := r.Cookie(oidcStateCookie)
	if err != nil {
		return nil, errors.New("missing sign-in state")
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil, err
	}
	var f oidcFlow
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.ssoUnavailable(w, r) {
		return
	}
	flow, err := s.readFlow(r)
	s.clearCookie(w, oidcStateCookie, oidcCookiePath)
	q := r.URL.Query()
	if err != nil || q.Get("state") == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(flow.State)) != 1 {
		s.ssoError(w, r, http.StatusBadRequest, "The sign-in attempt expired or was started in another browser. Please try again.")
		return
	}
	if e := q.Get("error"); e != "" {
		s.log.Info().Str("error", e).Str("description", q.Get("error_description")).Msg("OIDC provider returned an error")
		s.ssoError(w, r, http.StatusUnauthorized, "The SSO provider did not sign you in ("+e+").")
		return
	}
	claims, err := s.exchange(r.Context(), q.Get("code"), flow)
	if err != nil {
		s.log.Warn().Err(err).Msg("OIDC callback failed")
		s.ssoError(w, r, http.StatusBadGateway, "Vigilum could not confirm your sign-in with the SSO provider. Please try again.")
		return
	}

	if flow.Link {
		u := currentUser(r)
		if u == nil {
			http.Redirect(w, r, "/login?next=/account", http.StatusSeeOther)
			return
		}
		if err := s.accounts.LinkSSO(r.Context(), u, claims); err != nil {
			if msg, ok := userError(err); ok {
				s.flash(w, msg, true)
			} else {
				s.serverError(w, r, err)
				return
			}
		} else {
			s.flash(w, "Your SSO account is linked.", false)
		}
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}

	u, linkTo, err := s.accounts.SSOSignIn(r.Context(), claims)
	if msg, ok := userError(err); ok {
		s.ssoError(w, r, http.StatusForbidden, msg)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	if linkTo != nil {
		token := s.links.put(pendingLink{userID: linkTo.ID, email: linkTo.Email, claims: claims, next: flow.Next})
		http.SetCookie(w, &http.Cookie{Name: linkCookie, Value: token, Path: oidcCookiePath, MaxAge: int(oidcFlowTTL.Seconds()),
			HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/auth/oidc/confirm-link", http.StatusSeeOther)
		return
	}
	s.signIn(w, r, u, flow.Next)
}

func (s *Server) exchange(ctx context.Context, code string, flow *oidcFlow) (service.SSOClaims, error) {
	oauth, verifier, issuer, err := s.oidc.get(ctx)
	if err != nil {
		return service.SSOClaims{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tok, err := oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return service.SSOClaims{}, fmt.Errorf("exchanging code: %w", err)
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok {
		return service.SSOClaims{}, errors.New("no id_token in token response")
	}
	if hint := idTokenHint(rawID); hint != "" {
		return service.SSOClaims{}, errors.New(hint)
	}
	idt, err := verifier.Verify(ctx, rawID)
	if err != nil {
		return service.SSOClaims{}, fmt.Errorf("verifying id_token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(flow.Nonce)) != 1 {
		return service.SSOClaims{}, errors.New("nonce mismatch")
	}
	var c struct {
		Email             string `json:"email"`
		EmailVerified     *bool  `json:"email_verified"`
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
	}
	if err := idt.Claims(&c); err != nil {
		return service.SSOClaims{}, err
	}
	// Some providers only put email in the userinfo endpoint.
	if c.Email == "" {
		if ui, err := s.oidc.provider.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == idt.Subject {
			c.Email = ui.Email
			v := ui.EmailVerified
			c.EmailVerified = &v
		}
	}
	name := c.Name
	if name == "" {
		name = c.PreferredUsername
	}
	return service.SSOClaims{
		Issuer:        issuer,
		Subject:       idt.Subject,
		Email:         c.Email,
		EmailVerified: c.EmailVerified != nil && *c.EmailVerified,
		Name:          name,
	}, nil
}

// idTokenHint explains ID tokens Vigilum cannot use because of how the
// provider is configured. It returns "" for a normal signed token.
func idTokenHint(raw string) string {
	switch strings.Count(raw, ".") {
	case 2:
	case 4:
		return "the provider sent an encrypted id_token (JWE), which Vigilum does not support: " +
			"remove the encryption key from the OIDC provider (in Authentik: provider → Advanced protocol settings → Encryption Key)"
	default:
		return "the provider sent an id_token that is not a JWT"
	}
	header, err := base64.RawURLEncoding.DecodeString(raw[:strings.Index(raw, ".")])
	if err != nil {
		return ""
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(header, &h) == nil && strings.HasPrefix(h.Alg, "HS") {
		return "the provider signed the id_token with " + h.Alg + " (a shared secret); configure an asymmetric signing key " +
			"(in Authentik: provider → Signing Key, e.g. the self-signed certificate) so it uses RS256 or ES256"
	}
	return ""
}

// --- Confirming a link to an existing account ---

type pendingLink struct {
	userID  int64
	email   string
	claims  service.SSOClaims
	next    string
	expires time.Time
}

type pendingLinks struct {
	mu sync.Mutex
	m  map[string]pendingLink
}

func newPendingLinks() *pendingLinks { return &pendingLinks{m: map[string]pendingLink{}} }

func (p *pendingLinks) put(l pendingLink) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, v := range p.m {
		if now.After(v.expires) {
			delete(p.m, k)
		}
	}
	token, _ := auth.NewToken()
	l.expires = now.Add(oidcFlowTTL)
	p.m[token] = l
	return token
}

func (p *pendingLinks) get(token string) (pendingLink, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.m[token]
	if !ok || time.Now().After(l.expires) {
		delete(p.m, token)
		return pendingLink{}, false
	}
	return l, true
}

func (p *pendingLinks) drop(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, token)
}

func (s *Server) pendingLink(w http.ResponseWriter, r *http.Request) (string, pendingLink, bool) {
	c, err := r.Cookie(linkCookie)
	if err == nil {
		if l, ok := s.links.get(c.Value); ok {
			return c.Value, l, true
		}
	}
	s.ssoError(w, r, http.StatusBadRequest, "This link request expired. Sign in with SSO again.")
	return "", pendingLink{}, false
}

func (s *Server) handleConfirmLinkForm(w http.ResponseWriter, r *http.Request) {
	if s.ssoUnavailable(w, r) {
		return
	}
	if _, l, ok := s.pendingLink(w, r); ok {
		s.render(w, r, http.StatusOK, views.ConfirmLinkPage(s.shell(w, r, "Link account"), l.email, ""))
	}
}

func (s *Server) handleConfirmLink(w http.ResponseWriter, r *http.Request) {
	if s.ssoUnavailable(w, r) {
		return
	}
	token, l, ok := s.pendingLink(w, r)
	if !ok {
		return
	}
	key := "link:" + s.clientIP(r)
	if s.authFailures.Blocked(key) {
		s.render(w, r, http.StatusTooManyRequests, views.ConfirmLinkPage(s.shell(w, r, "Link account"), l.email, tooManyAttempts))
		return
	}
	u, err := s.accounts.ConfirmSSOLink(r.Context(), l.userID, r.PostFormValue("password"), l.claims)
	if msg, ok := userError(err); ok {
		s.authFailures.Add(key)
		s.render(w, r, http.StatusUnauthorized, views.ConfirmLinkPage(s.shell(w, r, "Link account"), l.email, msg))
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.links.drop(token)
	s.clearCookie(w, linkCookie, oidcCookiePath)
	s.flash(w, "Your SSO account is linked. You can now sign in either way.", false)
	s.signIn(w, r, u, l.next)
}
