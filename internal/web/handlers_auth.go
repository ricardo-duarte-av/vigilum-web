package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

const tooManyAttempts = "Too many attempts. Wait a few minutes and try again."

// signIn starts a session for u and redirects to next.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, u *store.User, next string) {
	token, expires, err := s.accounts.StartSession(r.Context(), u, r.UserAgent())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token, expires)
	setLogUser(r, u.ID)
	s.log.Info().Int64("user_id", u.ID).Str("ip", s.clientIP(r)).Msg("User signed in")
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}

// --- Setup ---

func (s *Server) handleSetupForm(w http.ResponseWriter, r *http.Request) {
	need, err := s.accounts.NeedsSetup(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !need {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, views.SetupPage(s.shell(w, r, "Setup"), views.SetupForm{Token: r.URL.Query().Get("token")}))
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	f := views.SetupForm{Token: r.PostFormValue("token"), Email: r.PostFormValue("email"), Name: r.PostFormValue("name")}
	ipKey := "setup:" + s.clientIP(r)
	fail := func(status int, msg string) {
		f.Error = msg
		s.render(w, r, status, views.SetupPage(s.shell(w, r, "Setup"), f))
	}
	if s.authFailures.Blocked(ipKey) {
		fail(http.StatusTooManyRequests, tooManyAttempts)
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("password2") {
		fail(http.StatusBadRequest, "The passwords do not match.")
		return
	}
	u, err := s.accounts.CompleteSetup(r.Context(), f.Token, f.Email, f.Name, r.PostFormValue("password"))
	if errors.Is(err, service.ErrSetupDone) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	} else if errors.Is(err, service.ErrSetupToken) {
		s.authFailures.Add(ipKey)
		s.log.Warn().Str("ip", s.clientIP(r)).Msg("Wrong setup token")
		fail(http.StatusForbidden, err.Error())
		return
	} else if msg, ok := userError(err); ok {
		fail(http.StatusBadRequest, msg)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, "Your admin account is ready.", false)
	s.signIn(w, r, u, "/admin/users")
}

// --- Sign in / out ---

func (s *Server) loginForm(r *http.Request) (views.LoginForm, error) {
	mode, err := s.accounts.RegistrationMode(r.Context())
	if err != nil {
		return views.LoginForm{}, err
	}
	next := safeNext(r.FormValue("next"))
	f := views.LoginForm{Next: next, CanRegister: mode != config.RegistrationClosed, CanResetPass: s.accounts.MailEnabled()}
	if s.oidc != nil {
		f.SSOLabel = s.cfg.OIDC.ButtonLabel
		f.SSOHref = "/auth/oidc/login?next=" + url.QueryEscape(next)
	}
	return f, nil
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
		return
	}
	f, err := s.loginForm(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, views.LoginPage(s.shell(w, r, "Sign in"), f))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	f, err := s.loginForm(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	email := strings.TrimSpace(r.PostFormValue("email"))
	f.Email = email
	keys := []string{"login-ip:" + s.clientIP(r), "login-email:" + store.NormalizeEmail(email)}
	fail := func(status int, msg string) {
		f.Error = msg
		s.render(w, r, status, views.LoginPage(s.shell(w, r, "Sign in"), f))
	}
	if s.authFailures.Blocked(keys...) {
		fail(http.StatusTooManyRequests, tooManyAttempts)
		return
	}
	u, err := s.accounts.Authenticate(r.Context(), email, r.PostFormValue("password"))
	switch {
	case errors.Is(err, service.ErrEmailNotVerified):
		if !s.mailRequests.Blocked("verify:" + email) {
			s.mailRequests.Add("verify:" + email)
			if err := s.accounts.SendVerification(r.Context(), u); err != nil {
				s.log.Warn().Err(err).Msg("Resending verification failed")
			}
		}
		fail(http.StatusForbidden, "Please verify your email address first. We sent you a new link.")
	case errors.Is(err, service.ErrInvalidCredentials), errors.Is(err, service.ErrAccountDisabled):
		s.authFailures.Add(keys...)
		s.log.Warn().Str("ip", s.clientIP(r)).Bool("disabled", errors.Is(err, service.ErrAccountDisabled)).Msg("Sign-in failed")
		msg, _ := userError(err)
		fail(http.StatusUnauthorized, msg)
	case err != nil:
		s.serverError(w, r, err)
	default:
		s.signIn(w, r, u, f.Next)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if token := currentSession(r); token != "" {
		if err := s.accounts.EndSession(r.Context(), token); err != nil {
			s.log.Warn().Err(err).Msg("Ending session failed")
		}
	}
	s.clearCookie(w, sessionCookie, "/")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- Registration ---

func (s *Server) registerForm(w http.ResponseWriter, r *http.Request) (views.RegisterForm, bool) {
	mode, err := s.accounts.RegistrationMode(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return views.RegisterForm{}, false
	}
	if mode == config.RegistrationClosed {
		s.render(w, r, http.StatusForbidden, views.Message(s.shell(w, r, "Registration closed"),
			"Registration is closed", "New accounts cannot be created on this server. Ask an admin for an invite.", "/login", "Sign in"))
		return views.RegisterForm{}, false
	}
	return views.RegisterForm{InviteMode: mode == config.RegistrationInvite, Invite: r.FormValue("invite")}, true
}

func (s *Server) handleRegisterForm(w http.ResponseWriter, r *http.Request) {
	f, ok := s.registerForm(w, r)
	if !ok {
		return
	}
	if f.Invite != "" {
		if inv, err := s.accounts.CheckInvite(r.Context(), f.Invite); err == nil {
			f.Email = inv.Email
		} else {
			f.Error = service.ErrInviteInvalid.Error()
		}
	}
	s.render(w, r, http.StatusOK, views.RegisterPage(s.shell(w, r, "Register"), f))
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	f, ok := s.registerForm(w, r)
	if !ok {
		return
	}
	f.Email, f.Name = r.PostFormValue("email"), r.PostFormValue("name")
	ipKey := "register:" + s.clientIP(r)
	fail := func(status int, msg string) {
		f.Error = msg
		s.render(w, r, status, views.RegisterPage(s.shell(w, r, "Register"), f))
	}
	if s.mailRequests.Blocked(ipKey) {
		fail(http.StatusTooManyRequests, tooManyAttempts)
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("password2") {
		fail(http.StatusBadRequest, "The passwords do not match.")
		return
	}
	u, verified, err := s.accounts.Register(r.Context(), f.Email, f.Name, r.PostFormValue("password"), f.Invite)
	if msg, ok := userError(err); ok {
		if errors.Is(err, service.ErrInviteInvalid) {
			s.authFailures.Add(ipKey)
		}
		fail(http.StatusBadRequest, msg)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.mailRequests.Add(ipKey)
	if !verified {
		s.render(w, r, http.StatusOK, views.Message(s.shell(w, r, "Check your email"), "Check your email",
			"We sent a link to "+u.Email+". Open it to activate your account, then sign in.", "/login", "Sign in"))
		return
	}
	s.signIn(w, r, u, "/")
}

func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	_, err := s.accounts.VerifyEmail(r.Context(), r.URL.Query().Get("token"))
	if msg, ok := userError(err); ok {
		s.render(w, r, http.StatusBadRequest, views.Message(s.shell(w, r, "Verification failed"), "Verification failed",
			msg+" Sign in to get a new link.", "/login", "Sign in"))
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, "Your email address is verified.", false)
	if currentUser(r) != nil {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- Password reset ---

func (s *Server) mailUnavailable(w http.ResponseWriter, r *http.Request) bool {
	if s.accounts.MailEnabled() {
		return false
	}
	s.render(w, r, http.StatusNotFound, views.Message(s.shell(w, r, "Password reset"), "Password reset is not available",
		"This server cannot send email. Ask an admin to give you a new password.", "/login", "Sign in"))
	return true
}

func (s *Server) handleForgotForm(w http.ResponseWriter, r *http.Request) {
	if s.mailUnavailable(w, r) {
		return
	}
	s.render(w, r, http.StatusOK, views.ForgotPage(s.shell(w, r, "Reset password"), ""))
}

func (s *Server) handleForgot(w http.ResponseWriter, r *http.Request) {
	if s.mailUnavailable(w, r) {
		return
	}
	email := store.NormalizeEmail(r.PostFormValue("email"))
	keys := []string{"reset-ip:" + s.clientIP(r), "reset-email:" + email}
	if s.mailRequests.Blocked(keys...) {
		s.render(w, r, http.StatusTooManyRequests, views.ForgotPage(s.shell(w, r, "Reset password"), tooManyAttempts))
		return
	}
	s.mailRequests.Add(keys...)
	if err := s.accounts.RequestPasswordReset(r.Context(), email); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, views.Message(s.shell(w, r, "Check your email"), "Check your email",
		"If an account exists for "+email+", we sent it a link to reset the password. The link is valid for one hour.", "/login", "Sign in"))
}

func (s *Server) handleResetForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, views.ResetPage(s.shell(w, r, "New password"), r.URL.Query().Get("token"), ""))
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	token := r.PostFormValue("token")
	if r.PostFormValue("password") != r.PostFormValue("password2") {
		s.render(w, r, http.StatusBadRequest, views.ResetPage(s.shell(w, r, "New password"), token, "The passwords do not match."))
		return
	}
	err := s.accounts.ResetPassword(r.Context(), token, r.PostFormValue("password"))
	if msg, ok := userError(err); ok {
		s.render(w, r, http.StatusBadRequest, views.ResetPage(s.shell(w, r, "New password"), token, msg))
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.clearCookie(w, sessionCookie, "/")
	s.flash(w, "Your password was changed. Sign in with the new one.", false)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
