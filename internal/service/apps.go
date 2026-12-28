package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/auth"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Client is an OAuth client Vigilum knows. Apps are public clients: they
// prove themselves with PKCE, not a secret.
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
}

// Clients are the apps that may sign in. The Android app's redirect URI
// uses its application ID as the scheme (debug builds add ".debug").
var Clients = map[string]Client{
	"vigilum-android": {
		ID:   "vigilum-android",
		Name: "Vigilum for Android",
		RedirectURIs: []string{
			"pt.aguiarvieira.vigilum:/oauth/callback",
			"pt.aguiarvieira.vigilum.debug:/oauth/callback",
		},
	},
}

const (
	codeTTL         = 5 * time.Minute
	AccessTokenTTL  = time.Hour
	refreshTokenTTL = 90 * 24 * time.Hour
	// deletionsKept is how long deletions are remembered for sync; clients
	// that stay away longer do a full sync.
	deletionsKept = 90 * 24 * time.Hour
)

// OAuthError is an RFC 6749 error code with a description.
type OAuthError struct {
	Code        string
	Description string
}

func (e *OAuthError) Error() string { return e.Code + ": " + e.Description }

func oauthErr(code, desc string) error { return &OAuthError{Code: code, Description: desc} }

// ErrInvalidToken means an access token is unknown, expired or revoked.
var ErrInvalidToken = errors.New("invalid or expired access token")

// TokenPair is issued by the token endpoint.
type TokenPair struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    time.Duration
	GrantID      int64
}

// Apps manages app sign-in (OAuth authorization code + PKCE).
type Apps struct {
	store *store.Store
	log   zerolog.Logger
	now   func() time.Time
}

func NewApps(st *store.Store, log zerolog.Logger) *Apps {
	return &Apps{store: st, log: log.With().Str("component", "apps").Logger(), now: time.Now}
}

// AuthRequest is a validated /oauth/authorize request.
type AuthRequest struct {
	Client        Client
	RedirectURI   string
	State         string
	CodeChallenge string
	DeviceName    string
}

// CheckAuthRequest validates authorize parameters. A client or redirect
// URI problem must be shown to the user (never redirected); other
// problems are returned as *OAuthError to send back to the app.
func (a *Apps) CheckAuthRequest(clientID, redirectURI, responseType, challenge, method, state, device string) (*AuthRequest, bool, error) {
	c, ok := Clients[clientID]
	if !ok {
		return nil, false, errors.New("unknown app")
	}
	if !slices.Contains(c.RedirectURIs, redirectURI) {
		return nil, false, errors.New("this app's return address is not allowed")
	}
	req := &AuthRequest{Client: c, RedirectURI: redirectURI, State: state, CodeChallenge: challenge, DeviceName: cleanDeviceName(device)}
	if responseType != "code" {
		return req, true, oauthErr("unsupported_response_type", "only response_type=code is supported")
	}
	if method != "S256" || len(challenge) < 43 || len(challenge) > 128 {
		return req, true, oauthErr("invalid_request", "PKCE with code_challenge_method=S256 is required")
	}
	if len(state) > 512 {
		return req, true, oauthErr("invalid_request", "state too long")
	}
	return req, true, nil
}

func cleanDeviceName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 80 {
		s = string([]rune(s)[:80])
	}
	return s
}

// IssueCode creates an authorization code after the user approved.
func (a *Apps) IssueCode(ctx context.Context, u *store.User, req *AuthRequest) (string, error) {
	code, hash := auth.NewToken()
	err := a.store.CreateAuthCode(ctx, &store.AuthCode{
		CodeHash: hash, UserID: u.ID, ClientID: req.Client.ID, RedirectURI: req.RedirectURI,
		CodeChallenge: req.CodeChallenge, DeviceName: req.DeviceName, ExpiresAt: a.now().Add(codeTTL),
	})
	return code, err
}

// ExchangeCode trades a code (with its PKCE verifier) for tokens.
func (a *Apps) ExchangeCode(ctx context.Context, clientID, code, redirectURI, verifier string) (*TokenPair, error) {
	c, err := a.store.TakeAuthCode(ctx, auth.HashToken(code), a.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil, oauthErr("invalid_grant", "the code is invalid, used or expired")
	} else if err != nil {
		return nil, err
	}
	if c.ClientID != clientID || c.RedirectURI != redirectURI {
		return nil, oauthErr("invalid_grant", "the code was issued to another client or redirect URI")
	}
	sum := sha256.Sum256([]byte(verifier))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != c.CodeChallenge {
		return nil, oauthErr("invalid_grant", "PKCE verification failed")
	}
	u, err := a.store.GetUser(ctx, c.UserID)
	if err != nil || u.Disabled {
		return nil, oauthErr("invalid_grant", "the account is not available")
	}
	g := &store.Grant{UserID: c.UserID, ClientID: c.ClientID, DeviceName: c.DeviceName}
	if err := a.store.CreateGrant(ctx, g); err != nil {
		return nil, err
	}
	a.log.Info().Int64("user_id", u.ID).Int64("grant_id", g.ID).Str("device", g.DeviceName).Msg("App signed in")
	return a.issue(ctx, g.ID)
}

func (a *Apps) issue(ctx context.Context, grantID int64) (*TokenPair, error) {
	access, accessHash := auth.NewToken()
	refresh, refreshHash := auth.NewToken()
	now := a.now()
	if err := a.store.CreateToken(ctx, &store.Token{Hash: accessHash, GrantID: grantID, Kind: store.TokenAccess, ExpiresAt: now.Add(AccessTokenTTL)}); err != nil {
		return nil, err
	}
	if err := a.store.CreateToken(ctx, &store.Token{Hash: refreshHash, GrantID: grantID, Kind: store.TokenRefresh, ExpiresAt: now.Add(refreshTokenTTL)}); err != nil {
		return nil, err
	}
	return &TokenPair{AccessToken: access, RefreshToken: refresh, ExpiresIn: AccessTokenTTL, GrantID: grantID}, nil
}

// Refresh rotates a refresh token. Presenting an already used refresh token
// means it leaked (or two copies of the app raced): the whole grant is
// revoked and the app must sign in again.
func (a *Apps) Refresh(ctx context.Context, clientID, refreshToken string) (*TokenPair, error) {
	hash := auth.HashToken(refreshToken)
	t, err := a.store.GetToken(ctx, hash)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.Kind != store.TokenRefresh) {
		return nil, oauthErr("invalid_grant", "unknown refresh token")
	} else if err != nil {
		return nil, err
	}
	now := a.now()
	if !t.UsedAt.IsZero() {
		a.log.Warn().Int64("grant_id", t.GrantID).Msg("Refresh token reused; revoking the app's sign-in")
		_ = a.store.DeleteGrant(ctx, 0, t.GrantID)
		return nil, oauthErr("invalid_grant", "refresh token already used; sign in again")
	}
	if !t.ExpiresAt.After(now) {
		return nil, oauthErr("invalid_grant", "refresh token expired")
	}
	grants, err := a.store.GetGrant(ctx, t.GrantID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, oauthErr("invalid_grant", "unknown sign-in")
	} else if err != nil {
		return nil, err
	}
	if grants.ClientID != clientID {
		return nil, oauthErr("invalid_grant", "refresh token issued to another client")
	}
	if u, err := a.store.GetUser(ctx, grants.UserID); err != nil || u.Disabled {
		return nil, oauthErr("invalid_grant", "the account is not available")
	}
	ok, err := a.store.MarkRefreshUsed(ctx, hash, now)
	if err != nil {
		return nil, err
	}
	if !ok {
		_ = a.store.DeleteGrant(ctx, 0, t.GrantID)
		return nil, oauthErr("invalid_grant", "refresh token already used; sign in again")
	}
	if err := a.store.DeleteGrantAccessTokens(ctx, t.GrantID); err != nil {
		return nil, err
	}
	_ = a.store.TouchGrant(ctx, t.GrantID, now)
	return a.issue(ctx, t.GrantID)
}

// Revoke signs an app out given any of its tokens (RFC 7009: unknown
// tokens are not an error).
func (a *Apps) Revoke(ctx context.Context, token string) error {
	t, err := a.store.GetToken(ctx, auth.HashToken(token))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return a.store.DeleteGrant(ctx, 0, t.GrantID)
}

// Authenticate resolves an access token.
func (a *Apps) Authenticate(ctx context.Context, accessToken string) (*store.User, *store.Grant, error) {
	u, g, err := a.store.TokenUser(ctx, auth.HashToken(accessToken), a.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, ErrInvalidToken
	} else if err != nil {
		return nil, nil, err
	}
	if u.Disabled {
		return nil, nil, ErrInvalidToken
	}
	return u, g, nil
}

func (a *Apps) List(ctx context.Context, u *store.User) ([]*store.Grant, error) {
	return a.store.ListGrants(ctx, u.ID)
}

// SignOut revokes one of the user's apps.
func (a *Apps) SignOut(ctx context.Context, u *store.User, grantID int64) error {
	return a.store.DeleteGrant(ctx, u.ID, grantID)
}

// SetPush registers (or replaces) the push registration of an app.
func (a *Apps) SetPush(ctx context.Context, d *store.PushDevice) error {
	return a.store.SetPushDevice(ctx, d)
}

// DeletePush removes an app's push registration.
func (a *Apps) DeletePush(ctx context.Context, grantID int64) error {
	return a.store.DeletePushDevice(ctx, grantID)
}

// PushDevice returns an app's push registration.
func (a *Apps) PushDevice(ctx context.Context, u *store.User, grantID int64) (*store.PushDevice, error) {
	devices, err := a.store.UserPushDevices(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range devices {
		if d.GrantID == grantID {
			return d, nil
		}
	}
	return nil, store.ErrNotFound
}

// ClientName is the display name of a client ID.
func ClientName(id string) string {
	if c, ok := Clients[id]; ok {
		return c.Name
	}
	return id
}

// RunCleanup removes expired codes, tokens and old deletion records hourly.
func (a *Apps) RunCleanup(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		now := a.now()
		if err := a.store.DeleteExpiredOAuth(ctx, now); err != nil && ctx.Err() == nil {
			a.log.Warn().Err(err).Msg("OAuth cleanup failed")
		}
		if err := a.store.DeleteOldDeletions(ctx, now.Add(-deletionsKept)); err != nil && ctx.Err() == nil {
			a.log.Warn().Err(err).Msg("Sync cleanup failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
