package service

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	vmail "github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const pw = "a long enough password"

func newTestAccounts(t *testing.T, sender vmail.Sender, mutate ...func(*config.Config)) *Accounts {
	t.Helper()
	st, err := store.Open(dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + filepath.Join(t.TempDir(), "t.db") + "?_txlock=immediate", MaxOpenConns: 1,
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PublicURL = "https://vigilum.test"
	cfg.Server.SetupToken = "setup-token-0123456789"
	for _, m := range mutate {
		m(&cfg)
	}
	if sender == nil {
		sender = vmail.Disabled{}
	}
	return NewAccounts(st, sender, cfg, zerolog.Nop())
}

func setupAdmin(t *testing.T, a *Accounts) *store.User {
	t.Helper()
	u, err := a.CompleteSetup(context.Background(), "setup-token-0123456789", "admin@example.org", "Admin", pw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestSetup(t *testing.T) {
	ctx := context.Background()
	a := newTestAccounts(t, nil)
	if need, _ := a.NeedsSetup(ctx); !need {
		t.Fatal("fresh server should need setup")
	}
	if _, err := a.CompleteSetup(ctx, "wrong-token", "admin@example.org", "", pw); !errors.Is(err, ErrSetupToken) {
		t.Fatalf("wrong token: %v", err)
	}
	admin := setupAdmin(t, a)
	if !admin.IsAdmin || !admin.IsLocal() || !admin.EmailVerified {
		t.Fatalf("setup admin wrong: %+v", admin)
	}
	if need, _ := a.NeedsSetup(ctx); need {
		t.Fatal("setup should be done")
	}
	if _, err := a.CompleteSetup(ctx, "setup-token-0123456789", "other@example.org", "", pw); !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second setup: %v", err)
	}
}

func TestLastLocalAdminIsProtected(t *testing.T) {
	ctx := context.Background()
	a := newTestAccounts(t, nil, func(c *config.Config) { c.Registration = config.RegistrationOpen })
	admin := setupAdmin(t, a)

	// An SSO user made admin does not count as a local admin.
	sso, _, err := a.SSOSignIn(ctx, SSOClaims{Issuer: "https://idp", Subject: "1", Email: "sso@example.org", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetAdmin(ctx, admin, sso.ID, true); err != nil {
		t.Fatal(err)
	}
	sso, _ = a.store.GetUser(ctx, sso.ID)
	if err := a.SetAdmin(ctx, sso, admin.ID, false); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("demoting last local admin: %v", err)
	}
	if err := a.SetDisabled(ctx, sso, admin.ID, true); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disabling last local admin: %v", err)
	}
	if err := a.DeleteUser(ctx, sso, admin.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("deleting last local admin: %v", err)
	}
	if err := a.SetAdmin(ctx, admin, admin.ID, false); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("self-demotion of last local admin: %v", err)
	}

	// With a second local admin, the first can be demoted.
	local, _, err := a.Register(ctx, "local@example.org", "", pw, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetAdmin(ctx, admin, local.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := a.SetAdmin(ctx, admin, admin.ID, false); err != nil {
		t.Fatalf("demotion with another local admin: %v", err)
	}
	if n, _ := a.store.CountLocalAdmins(ctx, 0); n != 1 {
		t.Fatalf("local admins = %d", n)
	}

	// Non-admins cannot do admin things.
	admin, _ = a.store.GetUser(ctx, admin.ID)
	if err := a.SetAdmin(ctx, admin, admin.ID, true); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("non-admin action: %v", err)
	}
}

func TestRegistrationModes(t *testing.T) {
	ctx := context.Background()
	a := newTestAccounts(t, nil)
	admin := setupAdmin(t, a)

	if _, _, err := a.Register(ctx, "x@example.org", "", pw, ""); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("closed: %v", err)
	}
	if err := a.SetRegistrationMode(ctx, admin, config.RegistrationInvite); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Register(ctx, "x@example.org", "", pw, ""); !errors.Is(err, ErrInviteRequired) {
		t.Fatalf("invite required: %v", err)
	}
	link, err := a.CreateInvite(ctx, admin, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	code := u.Query().Get("invite")
	if _, verified, err := a.Register(ctx, "x@example.org", "X", pw, code); err != nil || !verified {
		t.Fatalf("register with invite: verified=%v err=%v", verified, err)
	}
	if _, _, err := a.Register(ctx, "y@example.org", "", pw, code); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("reused invite: %v", err)
	}
	if _, _, err := a.Register(ctx, "X@Example.org", "", pw, ""); err == nil {
		t.Fatal("duplicate email accepted")
	}
	if _, err := a.Authenticate(ctx, "X@example.org", pw); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := a.Authenticate(ctx, "x@example.org", "wrong password!"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
}

var linkRe = regexp.MustCompile(`token=([A-Za-z0-9_-]+)`)

func TestEmailVerificationAndReset(t *testing.T) {
	ctx := context.Background()
	rec := &vmail.Recorder{}
	a := newTestAccounts(t, rec, func(c *config.Config) { c.Registration = config.RegistrationOpen })
	setupAdmin(t, a)

	u, verified, err := a.Register(ctx, "v@example.org", "", pw, "")
	if err != nil || verified {
		t.Fatalf("register: verified=%v err=%v", verified, err)
	}
	if _, err := a.Authenticate(ctx, "v@example.org", pw); !errors.Is(err, ErrEmailNotVerified) {
		t.Fatalf("unverified login: %v", err)
	}
	msg, _ := rec.Last()
	token := linkRe.FindStringSubmatch(msg.Body)[1]
	if _, err := a.VerifyEmail(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyEmail(ctx, token); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("token reuse: %v", err)
	}
	if _, err := a.Authenticate(ctx, "v@example.org", pw); err != nil {
		t.Fatalf("verified login: %v", err)
	}

	sess, _, _ := a.StartSession(ctx, u, "test")
	if err := a.RequestPasswordReset(ctx, "v@example.org"); err != nil {
		t.Fatal(err)
	}
	msg, _ = rec.Last()
	if !strings.Contains(msg.Subject, "Reset") {
		t.Fatalf("expected reset mail, got %q", msg.Subject)
	}
	token = linkRe.FindStringSubmatch(msg.Body)[1]
	if err := a.ResetPassword(ctx, token, "another long password"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SessionUser(ctx, sess); err == nil {
		t.Fatal("sessions should end after a password reset")
	}
	if _, err := a.Authenticate(ctx, "v@example.org", "another long password"); err != nil {
		t.Fatalf("login with new password: %v", err)
	}
	// Unknown emails are silently ignored.
	n := len(rec.Sent)
	if err := a.RequestPasswordReset(ctx, "nobody@example.org"); err != nil || len(rec.Sent) != n {
		t.Fatal("reset for unknown email should do nothing")
	}
}

func TestSSOLinking(t *testing.T) {
	ctx := context.Background()
	a := newTestAccounts(t, nil)
	admin := setupAdmin(t, a)
	claims := SSOClaims{Issuer: "https://idp", Subject: "abc", Email: "ADMIN@example.org", EmailVerified: true, Name: "Admin"}

	u, linkTo, err := a.SSOSignIn(ctx, claims)
	if err != nil || u != nil || linkTo == nil || linkTo.ID != admin.ID {
		t.Fatalf("expected link prompt: u=%v linkTo=%v err=%v", u, linkTo, err)
	}
	if _, err := a.ConfirmSSOLink(ctx, admin.ID, "wrong password!", claims); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password link: %v", err)
	}
	if _, err := a.ConfirmSSOLink(ctx, admin.ID, pw, claims); err != nil {
		t.Fatal(err)
	}
	if u, _, err := a.SSOSignIn(ctx, claims); err != nil || u.ID != admin.ID {
		t.Fatalf("linked sign-in: %v", err)
	}

	// Unverified email at the provider never offers a link.
	if _, _, err := a.SSOSignIn(ctx, SSOClaims{Issuer: "https://idp", Subject: "zzz", Email: "admin@example.org"}); !errors.Is(err, ErrSSOEmailTaken) {
		t.Fatalf("unverified email: %v", err)
	}

	// Auto-register off and registration closed: no new SSO accounts.
	b := newTestAccounts(t, nil, func(c *config.Config) { c.OIDC.AutoRegister = false })
	setupAdmin(t, b)
	if _, _, err := b.SSOSignIn(ctx, SSOClaims{Issuer: "https://idp", Subject: "new", Email: "new@example.org", EmailVerified: true}); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("closed SSO registration: %v", err)
	}

	// An SSO-only user cannot remove their only sign-in method.
	sso, _, err := a.SSOSignIn(ctx, SSOClaims{Issuer: "https://idp", Subject: "only", Email: "only@example.org", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.UnlinkSSO(ctx, sso, "https://idp", "only"); !errors.Is(err, ErrLastSignInMethod) {
		t.Fatalf("unlink only method: %v", err)
	}
}
