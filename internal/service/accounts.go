// Package service holds Vigilum's business logic, shared by the web pages,
// the REST API and (later) the Matrix bot.
package service

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/auth"
	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	vmail "github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Errors shown to users. Their text is safe to display.
var (
	ErrInvalidCredentials = errors.New("wrong email or password")
	ErrAccountDisabled    = errors.New("this account is disabled")
	ErrEmailNotVerified   = errors.New("please verify your email address first; check your inbox")
	ErrRegistrationClosed = errors.New("registration is closed on this server")
	ErrInviteRequired     = errors.New("a valid invite is required to register")
	ErrInviteInvalid      = errors.New("this invite is invalid, expired or already used")
	ErrLastLocalAdmin     = errors.New("this is the last local admin account: make another local account admin first")
	ErrNotAdmin           = errors.New("admin access required")
	ErrSelf               = errors.New("you cannot do this to your own account here")
	ErrSetupDone          = errors.New("setup is already complete")
	ErrSetupToken         = errors.New("wrong setup token")
	ErrTokenInvalid       = errors.New("this link is invalid or has expired")
	ErrWrongPassword      = errors.New("current password is wrong")
	ErrLastSignInMethod   = errors.New("set a password before removing your only SSO link")
	ErrNoPassword         = errors.New("this account has no password; sign in with SSO")
)

// ValidationError is a user input problem; its message is safe to display.
type ValidationError struct{ Msg string }

func (e ValidationError) Error() string { return e.Msg }

const (
	SessionLifetime   = 30 * 24 * time.Hour
	verifyLifetime    = 48 * time.Hour
	resetLifetime     = time.Hour
	settingRegistMode = "registration_mode"
)

type Accounts struct {
	store *store.Store
	mail  vmail.Sender
	cfg   config.Config
	log   zerolog.Logger
	now   func() time.Time

	setupToken string
	setupDone  atomic.Bool
}

func NewAccounts(st *store.Store, sender vmail.Sender, cfg config.Config, log zerolog.Logger) *Accounts {
	a := &Accounts{store: st, mail: sender, cfg: cfg, log: log.With().Str("component", "accounts").Logger(), now: time.Now}
	a.setupToken = cfg.Server.SetupToken
	if a.setupToken == "" {
		a.setupToken = auth.RandomPassword() + auth.RandomPassword()
	}
	return a
}

func (a *Accounts) MailEnabled() bool { return a.mail.Enabled() }

// --- First-run setup ---

// NeedsSetup reports whether the server has no enabled local admin. Once
// setup is done the answer is cached: the last local admin cannot be removed.
func (a *Accounts) NeedsSetup(ctx context.Context) (bool, error) {
	if a.setupDone.Load() {
		return false, nil
	}
	n, err := a.store.CountLocalAdmins(ctx, 0)
	if err != nil {
		return false, err
	}
	if n > 0 {
		a.setupDone.Store(true)
	}
	return n == 0, nil
}

// LogSetupInstructions prints the setup link if setup is still needed.
func (a *Accounts) LogSetupInstructions(ctx context.Context) error {
	need, err := a.NeedsSetup(ctx)
	if err != nil || !need {
		return err
	}
	link := strings.TrimRight(a.cfg.Server.PublicURL, "/") + "/setup"
	ev := a.log.Warn().Str("setup_url", link)
	if a.cfg.Server.SetupToken == "" {
		ev = ev.Str("setup_token", a.setupToken)
	} else {
		ev = ev.Str("setup_token", "(from VIGILUM_SETUP_TOKEN)")
	}
	ev.Msg("No local admin account exists. Open the setup page and enter this token to create one")
	return nil
}

func (a *Accounts) CheckSetupToken(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(a.setupToken)) == 1
}

// CompleteSetup creates the first local admin.
func (a *Accounts) CompleteSetup(ctx context.Context, token, email, name, password string) (*store.User, error) {
	if !a.CheckSetupToken(token) {
		return nil, ErrSetupToken
	}
	email, err := validateEmail(email)
	if err != nil {
		return nil, err
	}
	if err := auth.CheckPasswordPolicy(password); err != nil {
		return nil, ValidationError{err.Error()}
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return nil, err
	}
	u := &store.User{Email: email, DisplayName: strings.TrimSpace(name), PasswordHash: hash, IsAdmin: true, EmailVerified: true}
	err = a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		n, err := a.store.CountLocalAdmins(ctx, 0)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrSetupDone
		}
		if existing, err := a.store.GetUserByEmail(ctx, email); err == nil {
			// An account with this email exists (e.g. from SSO): make it the
			// local admin by giving it a password.
			if err := a.store.SetUserPassword(ctx, existing.ID, hash); err != nil {
				return err
			}
			if err := a.store.SetUserAdmin(ctx, existing.ID, true); err != nil {
				return err
			}
			if err := a.store.SetUserDisabled(ctx, existing.ID, false); err != nil {
				return err
			}
			u = existing
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return a.store.CreateUser(ctx, u)
	})
	if err != nil {
		return nil, err
	}
	a.setupDone.Store(true)
	a.log.Info().Int64("user_id", u.ID).Msg("First local admin created")
	return a.store.GetUser(ctx, u.ID)
}

// --- Registration ---

func (a *Accounts) RegistrationMode(ctx context.Context) (config.RegistrationMode, error) {
	v, ok, err := a.store.GetSetting(ctx, settingRegistMode)
	if err != nil {
		return "", err
	}
	if ok {
		return config.RegistrationMode(v), nil
	}
	return a.cfg.Registration, nil
}

func (a *Accounts) SetRegistrationMode(ctx context.Context, actor *store.User, mode config.RegistrationMode) error {
	if !actor.IsAdmin {
		return ErrNotAdmin
	}
	switch mode {
	case config.RegistrationOpen, config.RegistrationInvite, config.RegistrationClosed:
	default:
		return ValidationError{"unknown registration mode"}
	}
	return a.store.SetSetting(ctx, settingRegistMode, string(mode))
}

// Register creates a local account. If email is enabled, the account must be
// verified before it can sign in; verified reports whether it already is.
func (a *Accounts) Register(ctx context.Context, email, name, password, inviteCode string) (u *store.User, verified bool, err error) {
	mode, err := a.RegistrationMode(ctx)
	if err != nil {
		return nil, false, err
	}
	email, err = validateEmail(email)
	if err != nil {
		return nil, false, err
	}
	if err := auth.CheckPasswordPolicy(password); err != nil {
		return nil, false, ValidationError{err.Error()}
	}
	var invite *store.Invite
	switch mode {
	case config.RegistrationClosed:
		return nil, false, ErrRegistrationClosed
	case config.RegistrationInvite:
		if inviteCode == "" {
			return nil, false, ErrInviteRequired
		}
		invite, err = a.CheckInvite(ctx, inviteCode)
		if err != nil {
			return nil, false, err
		}
		if invite.Email != "" && invite.Email != email {
			return nil, false, ValidationError{"this invite is for a different email address"}
		}
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return nil, false, err
	}
	u = &store.User{Email: email, DisplayName: strings.TrimSpace(name), PasswordHash: hash, EmailVerified: !a.mail.Enabled()}
	err = a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		if err := a.store.CreateUser(ctx, u); err != nil {
			return err
		}
		if invite != nil {
			if err := a.store.UseInvite(ctx, invite.CodeHash, u.ID, a.now()); errors.Is(err, store.ErrNotFound) {
				return ErrInviteInvalid
			} else if err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, store.ErrEmailTaken) {
		return nil, false, ValidationError{"an account with this email already exists"}
	} else if err != nil {
		return nil, false, err
	}
	a.log.Info().Int64("user_id", u.ID).Str("mode", string(mode)).Msg("User registered")
	a.alertAdmins("New Vigilum account", fmt.Sprintf("A new account was registered: %s (%s).\n\nManage users: %s/admin/users\n",
		u.Email, u.Name(), a.baseURL()))
	if !u.EmailVerified {
		if err := a.SendVerification(ctx, u); err != nil {
			return u, false, err
		}
	}
	return u, u.EmailVerified, nil
}

// --- Sign-in and sessions ---

func (a *Accounts) Authenticate(ctx context.Context, email, password string) (*store.User, error) {
	u, err := a.store.GetUserByEmail(ctx, email)
	if errors.Is(err, store.ErrNotFound) {
		auth.BurnPasswordCheck(password)
		return nil, ErrInvalidCredentials
	} else if err != nil {
		return nil, err
	}
	if !u.IsLocal() {
		auth.BurnPasswordCheck(password)
		return nil, ErrInvalidCredentials
	}
	ok, err := auth.VerifyPassword(u.PasswordHash, password)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrInvalidCredentials
	}
	if u.Disabled {
		return nil, ErrAccountDisabled
	}
	if !u.EmailVerified && a.mail.Enabled() {
		return u, ErrEmailNotVerified
	}
	return u, nil
}

// StartSession creates a session and returns its token (for the cookie).
func (a *Accounts) StartSession(ctx context.Context, u *store.User, userAgent string) (string, time.Time, error) {
	token, hash := auth.NewToken()
	now := a.now()
	expires := now.Add(SessionLifetime)
	if len(userAgent) > 255 {
		userAgent = userAgent[:255]
	}
	err := a.store.CreateSession(ctx, &store.Session{IDHash: hash, UserID: u.ID, UserAgent: userAgent, CreatedAt: now, ExpiresAt: expires})
	return token, expires, err
}

// SessionUser returns the user for a session token, or ErrNotFound.
func (a *Accounts) SessionUser(ctx context.Context, token string) (*store.User, error) {
	if token == "" {
		return nil, store.ErrNotFound
	}
	u, err := a.store.GetSessionUser(ctx, auth.HashToken(token), a.now())
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, store.ErrNotFound
	}
	return u, nil
}

func (a *Accounts) EndSession(ctx context.Context, token string) error {
	return a.store.DeleteSession(ctx, auth.HashToken(token))
}

// EndOtherSessions signs the user out everywhere except the current session.
func (a *Accounts) EndOtherSessions(ctx context.Context, u *store.User, currentToken string) error {
	var keep []byte
	if currentToken != "" {
		keep = auth.HashToken(currentToken)
	}
	return a.store.DeleteUserSessions(ctx, u.ID, keep)
}

// --- Email verification and password reset ---

func (a *Accounts) SendVerification(ctx context.Context, u *store.User) error {
	if !a.mail.Enabled() {
		return nil
	}
	token, hash := auth.NewToken()
	if err := a.store.CreateEmailToken(ctx, hash, u.ID, store.PurposeVerify, a.now().Add(verifyLifetime)); err != nil {
		return err
	}
	a.mail.Send(vmail.Message{
		To:      u.Email,
		Subject: "Verify your Vigilum email address",
		Body: fmt.Sprintf("Hello %s,\n\nConfirm your email address for Vigilum by opening this link:\n\n%s/verify-email?token=%s\n\n"+
			"The link is valid for 48 hours. If you did not create this account, ignore this email.\n", u.Name(), a.baseURL(), token),
	})
	return nil
}

func (a *Accounts) VerifyEmail(ctx context.Context, token string) (*store.User, error) {
	id, err := a.store.ConsumeEmailToken(ctx, auth.HashToken(token), store.PurposeVerify, a.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrTokenInvalid
	} else if err != nil {
		return nil, err
	}
	if err := a.store.SetEmailVerified(ctx, id); err != nil {
		return nil, err
	}
	return a.store.GetUser(ctx, id)
}

// RequestPasswordReset emails a reset link if the account exists. It never
// reveals whether it does.
func (a *Accounts) RequestPasswordReset(ctx context.Context, email string) error {
	if !a.mail.Enabled() {
		return nil
	}
	u, err := a.store.GetUserByEmail(ctx, email)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if u.Disabled {
		return nil
	}
	token, hash := auth.NewToken()
	if err := a.store.CreateEmailToken(ctx, hash, u.ID, store.PurposeReset, a.now().Add(resetLifetime)); err != nil {
		return err
	}
	a.mail.Send(vmail.Message{
		To:      u.Email,
		Subject: "Reset your Vigilum password",
		Body: fmt.Sprintf("Hello %s,\n\nSomeone asked to reset the password of your Vigilum account. To choose a new password, open:\n\n"+
			"%s/reset-password?token=%s\n\nThe link is valid for 1 hour. If this was not you, ignore this email.\n", u.Name(), a.baseURL(), token),
	})
	return nil
}

// ResetPassword sets a new password from a reset link and signs the user
// out everywhere. Following the link also proves the email address.
func (a *Accounts) ResetPassword(ctx context.Context, token, password string) error {
	if err := auth.CheckPasswordPolicy(password); err != nil {
		return ValidationError{err.Error()}
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		id, err := a.store.ConsumeEmailToken(ctx, auth.HashToken(token), store.PurposeReset, a.now())
		if errors.Is(err, store.ErrNotFound) {
			return ErrTokenInvalid
		} else if err != nil {
			return err
		}
		if err := a.store.SetUserPassword(ctx, id, hash); err != nil {
			return err
		}
		if err := a.store.SetEmailVerified(ctx, id); err != nil {
			return err
		}
		return a.store.DeleteUserSessions(ctx, id, nil)
	})
}

// --- Own account ---

func (a *Accounts) UpdateProfile(ctx context.Context, u *store.User, name string) error {
	name = strings.TrimSpace(name)
	if len(name) > 100 {
		return ValidationError{"display name is too long"}
	}
	return a.store.SetUserDisplayName(ctx, u.ID, name)
}

// ChangePassword sets a new password. Accounts without one (SSO-only) can set
// one without giving a current password.
func (a *Accounts) ChangePassword(ctx context.Context, u *store.User, current, newPassword, sessionToken string) error {
	if u.IsLocal() {
		ok, err := auth.VerifyPassword(u.PasswordHash, current)
		if err != nil {
			return err
		}
		if !ok {
			return ErrWrongPassword
		}
	}
	if err := auth.CheckPasswordPolicy(newPassword); err != nil {
		return ValidationError{err.Error()}
	}
	hash, err := auth.HashPassword(newPassword)
	if err != nil {
		return err
	}
	if err := a.store.SetUserPassword(ctx, u.ID, hash); err != nil {
		return err
	}
	return a.EndOtherSessions(ctx, u, sessionToken)
}

func (a *Accounts) Identities(ctx context.Context, u *store.User) ([]store.Identity, error) {
	return a.store.ListIdentities(ctx, u.ID)
}

// --- Admin ---

type UserRow struct {
	*store.User
	SSOLinks int
}

func (a *Accounts) ListUsers(ctx context.Context, actor *store.User) ([]UserRow, error) {
	if !actor.IsAdmin {
		return nil, ErrNotAdmin
	}
	users, err := a.store.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	links, err := a.store.CountIdentitiesByUser(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]UserRow, len(users))
	for i, u := range users {
		rows[i] = UserRow{User: u, SSOLinks: links[u.ID]}
	}
	return rows, nil
}

// guardLocalAdmin fails if removing target from the set of enabled local
// admins would leave none. Call inside a transaction.
func (a *Accounts) guardLocalAdmin(ctx context.Context, target *store.User) error {
	if !target.IsAdmin || !target.IsLocal() || target.Disabled {
		return nil
	}
	n, err := a.store.CountLocalAdmins(ctx, target.ID)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLastLocalAdmin
	}
	return nil
}

// adminAction loads the target and runs fn in a transaction after checking
// that the actor is an admin. removesAdmin marks actions that take the target
// out of the local-admin set.
func (a *Accounts) adminAction(ctx context.Context, actor *store.User, targetID int64, removesAdmin, notSelf bool, fn func(ctx context.Context, target *store.User) error) error {
	if !actor.IsAdmin {
		return ErrNotAdmin
	}
	if notSelf && actor.ID == targetID {
		return ErrSelf
	}
	return a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		target, err := a.store.GetUser(ctx, targetID)
		if err != nil {
			return err
		}
		if removesAdmin {
			if err := a.guardLocalAdmin(ctx, target); err != nil {
				return err
			}
		}
		return fn(ctx, target)
	})
}

func (a *Accounts) SetAdmin(ctx context.Context, actor *store.User, targetID int64, admin bool) error {
	err := a.adminAction(ctx, actor, targetID, !admin, false, func(ctx context.Context, t *store.User) error {
		return a.store.SetUserAdmin(ctx, t.ID, admin)
	})
	if err == nil {
		a.log.Info().Int64("actor", actor.ID).Int64("user_id", targetID).Bool("admin", admin).Msg("Admin flag changed")
	}
	return err
}

func (a *Accounts) SetDisabled(ctx context.Context, actor *store.User, targetID int64, disabled bool) error {
	err := a.adminAction(ctx, actor, targetID, disabled, true, func(ctx context.Context, t *store.User) error {
		if err := a.store.SetUserDisabled(ctx, t.ID, disabled); err != nil {
			return err
		}
		if disabled {
			return a.store.DeleteUserSessions(ctx, t.ID, nil)
		}
		return nil
	})
	if err == nil {
		a.log.Info().Int64("actor", actor.ID).Int64("user_id", targetID).Bool("disabled", disabled).Msg("Account disabled flag changed")
	}
	return err
}

func (a *Accounts) DeleteUser(ctx context.Context, actor *store.User, targetID int64) error {
	err := a.adminAction(ctx, actor, targetID, true, true, func(ctx context.Context, t *store.User) error {
		return a.store.DeleteUser(ctx, t.ID)
	})
	if err == nil {
		a.log.Info().Int64("actor", actor.ID).Int64("user_id", targetID).Msg("User deleted")
	}
	return err
}

// AdminResetPassword gives a user a new random password, shown once to the
// admin, and signs them out everywhere. It also works for SSO-only users,
// which makes them local accounts.
func (a *Accounts) AdminResetPassword(ctx context.Context, actor *store.User, targetID int64) (string, error) {
	pw := auth.RandomPassword()
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return "", err
	}
	err = a.adminAction(ctx, actor, targetID, false, true, func(ctx context.Context, t *store.User) error {
		if err := a.store.SetUserPassword(ctx, t.ID, hash); err != nil {
			return err
		}
		return a.store.DeleteUserSessions(ctx, t.ID, nil)
	})
	return pw, err
}

// --- Invites ---

type InviteRow struct {
	*store.Invite
	ID string // hex of the code hash, used to revoke
}

// CreateInvite returns a registration link.
func (a *Accounts) CreateInvite(ctx context.Context, actor *store.User, email string, ttl time.Duration) (string, error) {
	if !actor.IsAdmin {
		return "", ErrNotAdmin
	}
	if email = strings.TrimSpace(email); email != "" {
		var err error
		if email, err = validateEmail(email); err != nil {
			return "", err
		}
	}
	if ttl <= 0 || ttl > 90*24*time.Hour {
		ttl = 7 * 24 * time.Hour
	}
	code, hash := auth.NewToken()
	now := a.now()
	if err := a.store.CreateInvite(ctx, &store.Invite{CodeHash: hash, CreatedBy: actor.ID, Email: email, CreatedAt: now, ExpiresAt: now.Add(ttl)}); err != nil {
		return "", err
	}
	return a.baseURL() + "/register?invite=" + code, nil
}

func (a *Accounts) CheckInvite(ctx context.Context, code string) (*store.Invite, error) {
	inv, err := a.store.GetInvite(ctx, auth.HashToken(code))
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrInviteInvalid
	} else if err != nil {
		return nil, err
	}
	if inv.Used() || !a.now().Before(inv.ExpiresAt) {
		return nil, ErrInviteInvalid
	}
	return inv, nil
}

func (a *Accounts) ListInvites(ctx context.Context, actor *store.User) ([]InviteRow, error) {
	if !actor.IsAdmin {
		return nil, ErrNotAdmin
	}
	invs, err := a.store.ListInvites(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]InviteRow, len(invs))
	for i, inv := range invs {
		rows[i] = InviteRow{Invite: inv, ID: hex.EncodeToString(inv.CodeHash)}
	}
	return rows, nil
}

func (a *Accounts) RevokeInvite(ctx context.Context, actor *store.User, id string) error {
	if !actor.IsAdmin {
		return ErrNotAdmin
	}
	hash, err := hex.DecodeString(id)
	if err != nil {
		return store.ErrNotFound
	}
	return a.store.DeleteInvite(ctx, hash)
}

// --- Maintenance ---

// RunCleanup deletes expired sessions, tokens and invites every hour.
func (a *Accounts) RunCleanup(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := a.store.DeleteExpired(ctx, a.now()); err != nil && ctx.Err() == nil {
			a.log.Warn().Err(err).Msg("Cleanup failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *Accounts) alertAdmins(subject, body string) {
	if a.cfg.Admin.Email == "" || !a.mail.Enabled() {
		return
	}
	a.mail.Send(vmail.Message{To: a.cfg.Admin.Email, Subject: "[Vigilum] " + subject, Body: body})
}

func (a *Accounts) baseURL() string { return strings.TrimRight(a.cfg.Server.PublicURL, "/") }

func validateEmail(email string) (string, error) {
	email = store.NormalizeEmail(email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || !strings.Contains(email, "@") || len(email) > 254 {
		return "", ValidationError{"enter a valid email address"}
	}
	return email, nil
}
