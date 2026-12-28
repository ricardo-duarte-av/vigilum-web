package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Session struct {
	IDHash    []byte
	UserID    int64
	UserAgent string
	CreatedAt time.Time
	ExpiresAt time.Time
}

func (s *Store) CreateSession(ctx context.Context, sess *Session) error {
	_, err := s.DB.Exec(ctx, "INSERT INTO sessions (id_hash, user_id, user_agent, created_at, expires_at) VALUES ($1, $2, $3, $4, $5)",
		sess.IDHash, sess.UserID, sess.UserAgent, sess.CreatedAt.UnixMilli(), sess.ExpiresAt.UnixMilli())
	return err
}

// GetSessionUser returns the user of an unexpired session. Disabled users
// are returned too; callers decide what to do with them.
func (s *Store) GetSessionUser(ctx context.Context, idHash []byte, now time.Time) (*User, error) {
	return scanUser(s.DB.QueryRow(ctx, "SELECT "+prefixed("u", userColumns)+
		" FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.id_hash=$1 AND s.expires_at>$2", idHash, now.UnixMilli()))
}

func (s *Store) DeleteSession(ctx context.Context, idHash []byte) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
	return err
}

// DeleteUserSessions signs a user out everywhere, optionally keeping one session.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, keep []byte) error {
	if keep == nil {
		keep = []byte{}
	}
	_, err := s.DB.Exec(ctx, "DELETE FROM sessions WHERE user_id=$1 AND id_hash<>$2", userID, keep)
	return err
}

func (s *Store) DeleteExpired(ctx context.Context, now time.Time) error {
	ms := now.UnixMilli()
	for _, q := range []string{
		"DELETE FROM sessions WHERE expires_at<=$1",
		"DELETE FROM email_tokens WHERE expires_at<=$1",
		"DELETE FROM invites WHERE expires_at<=$1 AND used_by IS NULL",
	} {
		if _, err := s.DB.Exec(ctx, q, ms); err != nil {
			return err
		}
	}
	return nil
}

// Settings

func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.DB.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, time.Now().UnixMilli())
	return err
}

// Invites

type Invite struct {
	CodeHash  []byte
	CreatedBy int64
	Email     string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedBy    int64
	UsedAt    time.Time
}

func (i *Invite) Used() bool { return i.UsedBy != 0 || !i.UsedAt.IsZero() }

func (s *Store) CreateInvite(ctx context.Context, inv *Invite) error {
	_, err := s.DB.Exec(ctx, "INSERT INTO invites (code_hash, created_by, email, created_at, expires_at) VALUES ($1, $2, $3, $4, $5)",
		inv.CodeHash, sql.NullInt64{Int64: inv.CreatedBy, Valid: inv.CreatedBy != 0}, NormalizeEmail(inv.Email),
		inv.CreatedAt.UnixMilli(), inv.ExpiresAt.UnixMilli())
	return err
}

func scanInvite(row interface{ Scan(...any) error }) (*Invite, error) {
	var inv Invite
	var createdBy, usedBy, usedAt sql.NullInt64
	var created, expires int64
	err := row.Scan(&inv.CodeHash, &createdBy, &inv.Email, &created, &expires, &usedBy, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	inv.CreatedBy, inv.UsedBy = createdBy.Int64, usedBy.Int64
	inv.CreatedAt, inv.ExpiresAt = time.UnixMilli(created), time.UnixMilli(expires)
	if usedAt.Valid {
		inv.UsedAt = time.UnixMilli(usedAt.Int64)
	}
	return &inv, nil
}

const inviteColumns = "code_hash, created_by, email, created_at, expires_at, used_by, used_at"

func (s *Store) GetInvite(ctx context.Context, codeHash []byte) (*Invite, error) {
	return scanInvite(s.DB.QueryRow(ctx, "SELECT "+inviteColumns+" FROM invites WHERE code_hash=$1", codeHash))
}

func (s *Store) ListInvites(ctx context.Context) ([]*Invite, error) {
	rows, err := s.DB.Query(ctx, "SELECT "+inviteColumns+" FROM invites ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Invite
	for rows.Next() {
		inv, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// UseInvite marks an unused, unexpired invite as used. It returns ErrNotFound
// if the invite is missing, expired or already used.
func (s *Store) UseInvite(ctx context.Context, codeHash []byte, userID int64, now time.Time) error {
	return s.exec1(ctx, "UPDATE invites SET used_by=$2, used_at=$3 WHERE code_hash=$1 AND used_at IS NULL AND expires_at>$3",
		codeHash, userID, now.UnixMilli())
}

func (s *Store) DeleteInvite(ctx context.Context, codeHash []byte) error {
	return s.exec1(ctx, "DELETE FROM invites WHERE code_hash=$1", codeHash)
}

// Email tokens

const (
	PurposeVerify = "verify"
	PurposeReset  = "reset"
)

func (s *Store) CreateEmailToken(ctx context.Context, tokenHash []byte, userID int64, purpose string, expires time.Time) error {
	// Only the newest token of each purpose stays valid.
	if _, err := s.DB.Exec(ctx, "DELETE FROM email_tokens WHERE user_id=$1 AND purpose=$2", userID, purpose); err != nil {
		return err
	}
	_, err := s.DB.Exec(ctx, "INSERT INTO email_tokens (token_hash, user_id, purpose, created_at, expires_at) VALUES ($1, $2, $3, $4, $5)",
		tokenHash, userID, purpose, time.Now().UnixMilli(), expires.UnixMilli())
	return err
}

// ConsumeEmailToken deletes a valid token and returns its user ID.
func (s *Store) ConsumeEmailToken(ctx context.Context, tokenHash []byte, purpose string, now time.Time) (int64, error) {
	var userID int64
	err := s.DB.QueryRow(ctx, "DELETE FROM email_tokens WHERE token_hash=$1 AND purpose=$2 AND expires_at>$3 RETURNING user_id",
		tokenHash, purpose, now.UnixMilli()).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}
