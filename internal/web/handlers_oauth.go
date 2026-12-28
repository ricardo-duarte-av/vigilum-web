package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

// authRequest reads and validates /oauth/authorize parameters (query or
// form). On a client or redirect URI problem it shows an error page and
// returns nil; on other problems it redirects the error back to the app.
func (s *Server) authRequest(w http.ResponseWriter, r *http.Request) *service.AuthRequest {
	get := r.FormValue
	req, redirectable, err := s.apps.CheckAuthRequest(get("client_id"), get("redirect_uri"), get("response_type"),
		get("code_challenge"), get("code_challenge_method"), get("state"), get("device_name"))
	if err == nil {
		return req
	}
	if !redirectable {
		s.render(w, r, http.StatusBadRequest, views.Message(s.shell(w, r, "Sign-in failed"),
			"Sign-in failed", "The app's sign-in request is not valid: "+err.Error()+".", "/", "Home"))
		return nil
	}
	var oe *service.OAuthError
	if errors.As(err, &oe) {
		redirectToApp(w, r, req, url.Values{"error": {oe.Code}, "error_description": {oe.Description}})
	}
	return nil
}

func redirectToApp(w http.ResponseWriter, r *http.Request, req *service.AuthRequest, v url.Values) {
	if req.State != "" {
		v.Set("state", req.State)
	}
	sep := "?"
	if strings.Contains(req.RedirectURI, "?") {
		sep = "&"
	}
	http.Redirect(w, r, req.RedirectURI+sep+v.Encode(), http.StatusSeeOther)
}

// GET /oauth/authorize: the signed-in user approves the app.
func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	req := s.authRequest(w, r)
	if req == nil {
		return
	}
	u := currentUser(r)
	// Allow and Deny post here and are answered with a redirect to the app's
	// own scheme (pt.aguiarvieira.vigilum:/…): without it in form-action,
	// browsers silently refuse to follow that redirect. The URI was checked
	// against the client's registered ones.
	if ru, err := url.Parse(req.RedirectURI); err == nil && ru.Scheme != "" && ru.Scheme != "http" && ru.Scheme != "https" {
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy("'self' "+ru.Scheme+":"))
	}
	s.render(w, r, http.StatusOK, views.ConsentPage(s.shell(w, r, "Sign in to "+req.Client.Name), views.ConsentData{
		AppName: req.Client.Name, DeviceName: req.DeviceName, Email: u.Email, ClientID: req.Client.ID,
		RedirectURI: req.RedirectURI, State: req.State, Challenge: req.CodeChallenge,
	}))
}

// POST /oauth/authorize: allow or deny.
func (s *Server) handleAuthorizeDecision(w http.ResponseWriter, r *http.Request) {
	req := s.authRequest(w, r)
	if req == nil {
		return
	}
	if r.PostFormValue("decision") != "allow" {
		redirectToApp(w, r, req, url.Values{"error": {"access_denied"}, "error_description": {"the user cancelled"}})
		return
	}
	code, err := s.apps.IssueCode(r.Context(), currentUser(r), req)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	redirectToApp(w, r, req, url.Values{"code": {code}})
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// POST /oauth/token (RFC 6749 §4.1.3 and §6).
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if s.tokenFailures.Blocked(ip) {
		oauthError(w, http.StatusTooManyRequests, "slow_down", "too many failed requests; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	clientID := r.PostFormValue("client_id")
	if _, ok := service.Clients[clientID]; !ok {
		s.tokenFailures.Add(ip)
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return
	}
	var pair *service.TokenPair
	var err error
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		pair, err = s.apps.ExchangeCode(r.Context(), clientID, r.PostFormValue("code"), r.PostFormValue("redirect_uri"), r.PostFormValue("code_verifier"))
	case "refresh_token":
		pair, err = s.apps.Refresh(r.Context(), clientID, r.PostFormValue("refresh_token"))
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	var oe *service.OAuthError
	if errors.As(err, &oe) {
		s.tokenFailures.Add(ip)
		oauthError(w, http.StatusBadRequest, oe.Code, oe.Description)
		return
	} else if err != nil {
		s.log.Error().Err(err).Msg("Token request failed")
		oauthError(w, http.StatusInternalServerError, "server_error", "the server could not issue tokens")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, tokenResponse{AccessToken: pair.AccessToken, TokenType: "Bearer",
		ExpiresIn: int(pair.ExpiresIn.Seconds()), RefreshToken: pair.RefreshToken})
}

// POST /oauth/revoke (RFC 7009): signs the app out.
func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	if err := s.apps.Revoke(r.Context(), r.PostFormValue("token")); err != nil {
		s.log.Error().Err(err).Msg("Token revocation failed")
		oauthError(w, http.StatusInternalServerError, "server_error", "revocation failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// POST /account/apps/{id}/signout
func (s *Server) handleAppSignOut(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.apps.SignOut(r.Context(), currentUser(r), id); err != nil {
		if msg, ok := userError(err); ok {
			s.flash(w, msg, true)
		} else {
			s.serverError(w, r, err)
			return
		}
	} else {
		s.flash(w, "The app was signed out.", false)
	}
	http.Redirect(w, r, "/account#apps", http.StatusSeeOther)
}
