package web

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

// --- Own account ---

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, d views.AccountData) {
	ids, err := s.accounts.Identities(r.Context(), currentUser(r))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Identities = ids
	if s.apps != nil {
		if d.Apps, err = s.apps.List(r.Context(), currentUser(r)); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	d.Now = time.Now().UnixMilli()
	d.SSOEnabled = s.oidc != nil
	d.SSOLabel = s.cfg.OIDC.ButtonLabel
	d.Matrix = s.matrix != nil
	s.render(w, r, status, views.AccountPage(s.shell(w, r, "Account"), d))
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, views.AccountData{})
}

// afterAction shows err's message on the account page, or flashes ok and
// redirects back to it.
func (s *Server) afterAction(w http.ResponseWriter, r *http.Request, err error, ok string, field func(*views.AccountData, string)) {
	if msg, isUser := userError(err); isUser {
		var d views.AccountData
		field(&d, msg)
		s.renderAccount(w, r, http.StatusBadRequest, d)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, ok, false)
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

func setProfileErr(d *views.AccountData, m string)  { d.ProfileErr = m }
func setPasswordErr(d *views.AccountData, m string) { d.PasswordErr = m }

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	err := s.accounts.UpdateProfile(r.Context(), currentUser(r), r.PostFormValue("name"))
	s.afterAction(w, r, err, "Profile saved.", setProfileErr)
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if r.PostFormValue("password") != r.PostFormValue("password2") {
		s.renderAccount(w, r, http.StatusBadRequest, views.AccountData{PasswordErr: "The new passwords do not match."})
		return
	}
	key := "password:" + strconv.FormatInt(currentUser(r).ID, 10)
	if s.authFailures.Blocked(key) {
		s.renderAccount(w, r, http.StatusTooManyRequests, views.AccountData{PasswordErr: tooManyAttempts})
		return
	}
	err := s.accounts.ChangePassword(r.Context(), currentUser(r), r.PostFormValue("current"), r.PostFormValue("password"), currentSession(r))
	if errors.Is(err, service.ErrWrongPassword) {
		s.authFailures.Add(key)
	}
	s.afterAction(w, r, err, "Password saved. Other devices were signed out.", setPasswordErr)
}

func (s *Server) handleEndSessions(w http.ResponseWriter, r *http.Request) {
	err := s.accounts.EndOtherSessions(r.Context(), currentUser(r), currentSession(r))
	s.afterAction(w, r, err, "All other devices were signed out.", setPasswordErr)
}

func (s *Server) handleUnlinkSSO(w http.ResponseWriter, r *http.Request) {
	err := s.accounts.UnlinkSSO(r.Context(), currentUser(r), r.PostFormValue("issuer"), r.PostFormValue("subject"))
	if msg, ok := userError(err); ok {
		s.flash(w, msg, true)
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	s.afterAction(w, r, err, "SSO account unlinked.", setProfileErr)
}

// --- Admin: users ---

func (s *Server) renderAdminUsers(w http.ResponseWriter, r *http.Request, d views.AdminUsersData) {
	users, err := s.accounts.ListUsers(r.Context(), currentUser(r))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Users = users
	s.render(w, r, http.StatusOK, views.AdminUsersPage(s.shell(w, r, "Users"), d))
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	s.renderAdminUsers(w, r, views.AdminUsersData{})
}

func (s *Server) handleAdminUserAction(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	actor := currentUser(r)
	ctx := r.Context()
	value := r.PostFormValue("value") == "1"
	var msg string
	switch r.PathValue("action") {
	case "admin":
		err = s.accounts.SetAdmin(ctx, actor, id, value)
		msg = "Admin rights updated."
	case "disabled":
		err = s.accounts.SetDisabled(ctx, actor, id, value)
		msg = "Account updated."
	case "delete":
		if r.PostFormValue("confirm") != "yes" {
			err = service.ValidationError{Msg: "Tick the box to confirm."}
			break
		}
		err = s.accounts.DeleteUser(ctx, actor, id)
		msg = "Account deleted."
	case "reset-password":
		if r.PostFormValue("confirm") != "yes" {
			err = service.ValidationError{Msg: "Tick the box to confirm."}
			break
		}
		var target *store.User
		var pw string
		if pw, err = s.accounts.AdminResetPassword(ctx, actor, id); err == nil {
			if users, lerr := s.accounts.ListUsers(ctx, actor); lerr == nil {
				for _, u := range users {
					if u.ID == id {
						target = u.User
					}
				}
			}
			label := "the user"
			if target != nil {
				label = target.Email
			}
			s.renderAdminUsers(w, r, views.AdminUsersData{TempUser: label, TempPass: pw})
			return
		}
	default:
		s.notFound(w, r)
		return
	}
	if m, ok := userError(err); ok {
		s.flash(w, m, true)
	} else if err != nil {
		s.serverError(w, r, err)
		return
	} else {
		s.flash(w, msg, false)
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// --- Admin: registration and invites ---

func (s *Server) renderAdminSettings(w http.ResponseWriter, r *http.Request, status int, d views.AdminSettingsData) {
	ctx := r.Context()
	mode, err := s.accounts.RegistrationMode(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	invites, err := s.accounts.ListInvites(ctx, currentUser(r))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Mode, d.Invites, d.Now = string(mode), invites, time.Now().UnixMilli()
	s.render(w, r, status, views.AdminSettingsPage(s.shell(w, r, "Registration"), d))
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	s.renderAdminSettings(w, r, http.StatusOK, views.AdminSettingsData{})
}

func (s *Server) handleRegistrationMode(w http.ResponseWriter, r *http.Request) {
	err := s.accounts.SetRegistrationMode(r.Context(), currentUser(r), config.RegistrationMode(r.PostFormValue("mode")))
	if m, ok := userError(err); ok {
		s.flash(w, m, true)
	} else if err != nil {
		s.serverError(w, r, err)
		return
	} else {
		s.flash(w, "Registration setting saved.", false)
	}
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.PostFormValue("days"))
	link, err := s.accounts.CreateInvite(r.Context(), currentUser(r), r.PostFormValue("email"), time.Duration(days)*24*time.Hour)
	if m, ok := userError(err); ok {
		s.renderAdminSettings(w, r, http.StatusBadRequest, views.AdminSettingsData{Error: m})
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderAdminSettings(w, r, http.StatusOK, views.AdminSettingsData{NewInvite: link})
}

func (s *Server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	err := s.accounts.RevokeInvite(r.Context(), currentUser(r), r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, "Invite revoked.", false)
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}
