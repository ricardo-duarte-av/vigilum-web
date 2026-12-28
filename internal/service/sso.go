package service

import (
	"context"
	"errors"
	"strings"

	"github.com/ricardo-duarte-av/vigilum-web/internal/auth"
	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// SSOClaims is what Vigilum uses from a verified OIDC ID token.
type SSOClaims struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

var (
	ErrSSOEmailTaken = errors.New("an account with this email already exists, but the SSO provider has not verified the address, so it cannot be linked automatically. Sign in with your password and link SSO from your account page")
	ErrSSONoEmail    = errors.New("the SSO provider did not share an email address; allow the email scope for Vigilum")
	ErrSSOCantLink   = errors.New("an account with this email already exists and has no password to confirm the link. Sign in to it and link SSO from your account page")
)

// SSOSignIn finds or creates the account for an SSO login. If an account
// with the same verified email exists but is not linked yet, it is returned
// as linkTo and the caller must confirm the link with that account's password.
func (a *Accounts) SSOSignIn(ctx context.Context, c SSOClaims) (u, linkTo *store.User, err error) {
	u, err = a.store.GetUserByIdentity(ctx, c.Issuer, c.Subject)
	if err == nil {
		if u.Disabled {
			return nil, nil, ErrAccountDisabled
		}
		return u, nil, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	email := store.NormalizeEmail(c.Email)
	if email == "" {
		return nil, nil, ErrSSONoEmail
	}
	existing, err := a.store.GetUserByEmail(ctx, email)
	if err == nil {
		switch {
		case existing.Disabled:
			return nil, nil, ErrAccountDisabled
		case !c.EmailVerified:
			return nil, nil, ErrSSOEmailTaken
		case !existing.IsLocal():
			return nil, nil, ErrSSOCantLink
		}
		return nil, existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	if !a.cfg.OIDC.AutoRegister {
		mode, err := a.RegistrationMode(ctx)
		if err != nil {
			return nil, nil, err
		}
		if mode != config.RegistrationOpen {
			return nil, nil, ErrRegistrationClosed
		}
	}
	if email, err = validateEmail(email); err != nil {
		return nil, nil, err
	}
	u = &store.User{Email: email, DisplayName: strings.TrimSpace(c.Name), EmailVerified: c.EmailVerified || !a.mail.Enabled()}
	err = a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		if err := a.store.CreateUser(ctx, u); err != nil {
			return err
		}
		return a.store.AddIdentity(ctx, &store.Identity{UserID: u.ID, Issuer: c.Issuer, Subject: c.Subject})
	})
	if err != nil {
		return nil, nil, err
	}
	a.log.Info().Int64("user_id", u.ID).Msg("User registered via SSO")
	a.alertAdmins("New Vigilum account (SSO)", "A new account was created by SSO sign-in: "+u.Email+" ("+u.Name()+").\n\nManage users: "+a.baseURL()+"/admin/users\n")
	return u, nil, nil
}

// ConfirmSSOLink links an SSO identity to an existing local account after
// checking that account's password.
func (a *Accounts) ConfirmSSOLink(ctx context.Context, userID int64, password string, c SSOClaims) (*store.User, error) {
	u, err := a.store.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !u.IsLocal() {
		return nil, ErrSSOCantLink
	}
	ok, err := auth.VerifyPassword(u.PasswordHash, password)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrWrongPassword
	}
	if u.Disabled {
		return nil, ErrAccountDisabled
	}
	if err := a.store.AddIdentity(ctx, &store.Identity{UserID: u.ID, Issuer: c.Issuer, Subject: c.Subject}); err != nil {
		return nil, err
	}
	if !u.EmailVerified && c.EmailVerified {
		_ = a.store.SetEmailVerified(ctx, u.ID)
		u.EmailVerified = true
	}
	return u, nil
}

// LinkSSO links an SSO identity to the signed-in user.
func (a *Accounts) LinkSSO(ctx context.Context, u *store.User, c SSOClaims) error {
	if other, err := a.store.GetUserByIdentity(ctx, c.Issuer, c.Subject); err == nil {
		if other.ID == u.ID {
			return nil
		}
		return ValidationError{"this SSO account is already linked to another Vigilum account"}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return a.store.AddIdentity(ctx, &store.Identity{UserID: u.ID, Issuer: c.Issuer, Subject: c.Subject})
}

// UnlinkSSO removes an SSO identity, unless it is the account's only way in.
func (a *Accounts) UnlinkSSO(ctx context.Context, u *store.User, issuer, subject string) error {
	return a.store.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		ids, err := a.store.ListIdentities(ctx, u.ID)
		if err != nil {
			return err
		}
		if !u.IsLocal() && len(ids) <= 1 {
			return ErrLastSignInMethod
		}
		return a.store.DeleteIdentity(ctx, u.ID, issuer, subject)
	})
}
