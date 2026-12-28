package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Grant is one signed-in app installation.
type Grant struct {
	ID         int64
	UserID     int64
	ClientID   string
	DeviceName string
	CreatedAt  time.Time
	LastUsedAt time.Time
	// Push is the device's push registration kind ("" if none).
	Push string
}

type AuthCode struct {
	CodeHash      []byte
	UserID        int64
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	DeviceName    string
	ExpiresAt     time.Time
}

func (s *Store) CreateAuthCode(ctx context.Context, c *AuthCode) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO oauth_codes (code_hash, user_id, client_id, redirect_uri, code_challenge, device_name, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		c.CodeHash, c.UserID, c.ClientID, c.RedirectURI, c.CodeChallenge, c.DeviceName, c.ExpiresAt.UnixMilli())
	return err
}

// TakeAuthCode returns and deletes an unexpired code (codes are single use).
func (s *Store) TakeAuthCode(ctx context.Context, codeHash []byte, now time.Time) (*AuthCode, error) {
	var c AuthCode
	var expires int64
	err := s.DB.QueryRow(ctx, `DELETE FROM oauth_codes WHERE code_hash=$1
		RETURNING user_id, client_id, redirect_uri, code_challenge, device_name, expires_at`, codeHash).
		Scan(&c.UserID, &c.ClientID, &c.RedirectURI, &c.CodeChallenge, &c.DeviceName, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	c.CodeHash, c.ExpiresAt = codeHash, msTime(expires)
	if !c.ExpiresAt.After(now) {
		return nil, ErrNotFound
	}
	return &c, nil
}

func (s *Store) CreateGrant(ctx context.Context, g *Grant) error {
	now := time.Now()
	g.CreatedAt, g.LastUsedAt = now, now
	return s.DB.QueryRow(ctx, `INSERT INTO oauth_grants (user_id, client_id, device_name, created_at, last_used_at)
		VALUES ($1, $2, $3, $4, $4) RETURNING id`, g.UserID, g.ClientID, g.DeviceName, now.UnixMilli()).Scan(&g.ID)
}

func (s *Store) ListGrants(ctx context.Context, userID int64) ([]*Grant, error) {
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.user_id, g.client_id, g.device_name, g.created_at, g.last_used_at, COALESCE(p.kind, '')
		FROM oauth_grants g LEFT JOIN push_devices p ON p.grant_id=g.id WHERE g.user_id=$1 ORDER BY g.last_used_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Grant
	for rows.Next() {
		var g Grant
		var created, used int64
		if err := rows.Scan(&g.ID, &g.UserID, &g.ClientID, &g.DeviceName, &created, &used, &g.Push); err != nil {
			return nil, err
		}
		g.CreatedAt, g.LastUsedAt = msTime(created), msTime(used)
		out = append(out, &g)
	}
	return out, rows.Err()
}

// DeleteGrant signs an app installation out (tokens and push registration
// go with it). userID 0 skips the ownership check.
func (s *Store) DeleteGrant(ctx context.Context, userID, grantID int64) error {
	if userID == 0 {
		return s.exec1(ctx, "DELETE FROM oauth_grants WHERE id=$1", grantID)
	}
	return s.exec1(ctx, "DELETE FROM oauth_grants WHERE id=$1 AND user_id=$2", grantID, userID)
}

// DeleteUserGrants signs all of a user's apps out.
func (s *Store) DeleteUserGrants(ctx context.Context, userID int64) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM oauth_grants WHERE user_id=$1", userID)
	return err
}

const (
	TokenAccess  = "access"
	TokenRefresh = "refresh"
)

type Token struct {
	Hash      []byte
	GrantID   int64
	Kind      string
	ExpiresAt time.Time
	UsedAt    time.Time
}

func (s *Store) CreateToken(ctx context.Context, t *Token) error {
	_, err := s.DB.Exec(ctx, "INSERT INTO oauth_tokens (token_hash, grant_id, kind, created_at, expires_at) VALUES ($1, $2, $3, $4, $5)",
		t.Hash, t.GrantID, t.Kind, time.Now().UnixMilli(), t.ExpiresAt.UnixMilli())
	return err
}

func (s *Store) GetToken(ctx context.Context, hash []byte) (*Token, error) {
	var t Token
	var expires int64
	var used sql.NullInt64
	err := s.DB.QueryRow(ctx, "SELECT grant_id, kind, expires_at, used_at FROM oauth_tokens WHERE token_hash=$1", hash).
		Scan(&t.GrantID, &t.Kind, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	t.Hash, t.ExpiresAt = hash, msTime(expires)
	if used.Valid {
		t.UsedAt = msTime(used.Int64)
	}
	return &t, nil
}

// MarkRefreshUsed marks a refresh token used; false if it already was
// (a concurrent or replayed exchange).
func (s *Store) MarkRefreshUsed(ctx context.Context, hash []byte, now time.Time) (bool, error) {
	res, err := s.DB.Exec(ctx, "UPDATE oauth_tokens SET used_at=$2 WHERE token_hash=$1 AND used_at IS NULL", hash, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteGrantAccessTokens removes a grant's access tokens (after refresh,
// older access tokens stop working).
func (s *Store) DeleteGrantAccessTokens(ctx context.Context, grantID int64) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM oauth_tokens WHERE grant_id=$1 AND kind=$2", grantID, TokenAccess)
	return err
}

// TokenUser returns the user and grant of an unexpired access token and
// records the grant as used (at most once a minute).
func (s *Store) TokenUser(ctx context.Context, hash []byte, now time.Time) (*User, *Grant, error) {
	var g Grant
	var used int64
	u, err := scanUser(s.DB.QueryRow(ctx, "SELECT "+prefixed("u", userColumns)+`, g.id, g.client_id, g.device_name, g.last_used_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id=t.grant_id JOIN users u ON u.id=g.user_id
		WHERE t.token_hash=$1 AND t.kind=$2 AND t.expires_at>$3`, hash, TokenAccess, now.UnixMilli()),
		&g.ID, &g.ClientID, &g.DeviceName, &used)
	if err != nil {
		return nil, nil, err
	}
	g.UserID, g.LastUsedAt = u.ID, msTime(used)
	if now.Sub(g.LastUsedAt) > time.Minute {
		_, _ = s.DB.Exec(ctx, "UPDATE oauth_grants SET last_used_at=$2 WHERE id=$1", g.ID, now.UnixMilli())
	}
	return u, &g, nil
}

func (s *Store) TouchGrant(ctx context.Context, grantID int64, now time.Time) error {
	_, err := s.DB.Exec(ctx, "UPDATE oauth_grants SET last_used_at=$2 WHERE id=$1", grantID, now.UnixMilli())
	return err
}

// DeleteExpiredOAuth removes expired codes and tokens, and grants whose
// refresh tokens have all expired.
func (s *Store) DeleteExpiredOAuth(ctx context.Context, now time.Time) error {
	ms := now.UnixMilli()
	for _, q := range []string{
		"DELETE FROM oauth_codes WHERE expires_at<=$1",
		"DELETE FROM oauth_tokens WHERE expires_at<=$1",
		"DELETE FROM oauth_grants WHERE NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.grant_id=oauth_grants.id) AND last_used_at<=$1-86400000",
	} {
		if _, err := s.DB.Exec(ctx, q, ms); err != nil {
			return err
		}
	}
	return nil
}

// --- Push devices ---

const (
	PushFCM         = "fcm"
	PushUnifiedPush = "unifiedpush"
)

type PushDevice struct {
	ID       int64
	GrantID  int64
	UserID   int64
	Kind     string
	Endpoint string
	P256dh   []byte
	Auth     []byte
}

// SetPushDevice registers (or replaces) the push registration of a grant.
func (s *Store) SetPushDevice(ctx context.Context, d *PushDevice) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.DB.Exec(ctx, "DELETE FROM push_devices WHERE grant_id=$1", d.GrantID); err != nil {
			return err
		}
		return s.DB.QueryRow(ctx, `INSERT INTO push_devices (grant_id, user_id, kind, endpoint, p256dh, auth, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
			d.GrantID, d.UserID, d.Kind, d.Endpoint, d.P256dh, d.Auth, time.Now().UnixMilli()).Scan(&d.ID)
	})
}

func (s *Store) DeletePushDevice(ctx context.Context, grantID int64) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM push_devices WHERE grant_id=$1", grantID)
	return err
}

func (s *Store) DeletePushDeviceByID(ctx context.Context, id int64) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM push_devices WHERE id=$1", id)
	return err
}

func (s *Store) UserPushDevices(ctx context.Context, userID int64) ([]*PushDevice, error) {
	rows, err := s.DB.Query(ctx, "SELECT id, grant_id, user_id, kind, endpoint, p256dh, auth FROM push_devices WHERE user_id=$1", userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*PushDevice
	for rows.Next() {
		var d PushDevice
		if err := rows.Scan(&d.ID, &d.GrantID, &d.UserID, &d.Kind, &d.Endpoint, &d.P256dh, &d.Auth); err != nil {
			return nil, err
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

// RecordPushResult resets or counts failures; it returns the failure count.
func (s *Store) RecordPushResult(ctx context.Context, id int64, ok bool) (int, error) {
	if ok {
		_, err := s.DB.Exec(ctx, "UPDATE push_devices SET failures=0, last_success_at=$2 WHERE id=$1", id, time.Now().UnixMilli())
		return 0, err
	}
	var n int
	err := s.DB.QueryRow(ctx, "UPDATE push_devices SET failures=failures+1 WHERE id=$1 RETURNING failures", id).Scan(&n)
	return n, err
}

// SignOutEverywhere ends all of a user's web sessions and app grants.
func (s *Store) SignOutEverywhere(ctx context.Context, userID int64) error {
	if err := s.DeleteUserSessions(ctx, userID, nil); err != nil {
		return err
	}
	return s.DeleteUserGrants(ctx, userID)
}

func (s *Store) GetGrant(ctx context.Context, id int64) (*Grant, error) {
	var g Grant
	var created, used int64
	err := s.DB.QueryRow(ctx, "SELECT id, user_id, client_id, device_name, created_at, last_used_at FROM oauth_grants WHERE id=$1", id).
		Scan(&g.ID, &g.UserID, &g.ClientID, &g.DeviceName, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	g.CreatedAt, g.LastUsedAt = msTime(created), msTime(used)
	return &g, nil
}
