package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go.mau.fi/util/dbutil"
)

var (
	ErrNotFound   = errors.New("not found")
	ErrEmailTaken = errors.New("email already in use")
)

type User struct {
	ID            int64
	Email         string
	DisplayName   string
	PasswordHash  string // empty for SSO-only accounts
	IsAdmin       bool
	EmailVerified bool
	Disabled      bool
	CreatedAt     time.Time
}

// IsLocal reports whether the user can sign in with a password.
func (u *User) IsLocal() bool { return u.PasswordHash != "" }

// Name is the display name, falling back to the email.
func (u *User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Email
}

const userColumns = "id, email, display_name, password_hash, is_admin, email_verified, disabled, created_at"

// scanUser reads userColumns, then any extra columns into extra.
func scanUser(row dbutil.Scannable, extra ...any) (*User, error) {
	var u User
	var hash sql.NullString
	var created int64
	err := row.Scan(append([]any{&u.ID, &u.Email, &u.DisplayName, &hash, &u.IsAdmin, &u.EmailVerified, &u.Disabled, &created}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	u.PasswordHash = hash.String
	u.CreatedAt = time.UnixMilli(created)
	return &u, nil
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

// NormalizeEmail trims and lower-cases an email address.
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "duplicate key value")
}

func (s *Store) CreateUser(ctx context.Context, u *User) error {
	u.Email = NormalizeEmail(u.Email)
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now()
	}
	err := s.DB.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash, is_admin, email_verified, disabled, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		u.Email, u.DisplayName, nullString(u.PasswordHash), u.IsAdmin, u.EmailVerified, u.Disabled, u.CreatedAt.UnixMilli(),
	).Scan(&u.ID)
	if isUniqueViolation(err) {
		return ErrEmailTaken
	}
	return err
}

func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE id=$1", id))
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.DB.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE lower(email)=$1", NormalizeEmail(email)))
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.DB.Query(ctx, "SELECT "+userColumns+" FROM users ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var users []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Store) CountUsers(ctx context.Context) (n int, err error) {
	err = s.DB.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&n)
	return
}

// CountLocalAdmins counts enabled admins that can sign in with a password,
// optionally excluding one user. On Postgres the rows are locked for the
// rest of the transaction, so concurrent demotions cannot both pass the check.
func (s *Store) CountLocalAdmins(ctx context.Context, excludeID int64) (int, error) {
	q := "SELECT id FROM users WHERE is_admin AND password_hash IS NOT NULL AND NOT disabled AND id<>$1"
	if s.DB.Dialect == dbutil.Postgres {
		q += " FOR UPDATE"
	}
	rows, err := s.DB.Query(ctx, q, excludeID)
	if err != nil {
		return 0, err
	}
	defer closeRows(rows)
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

func (s *Store) exec1(ctx context.Context, q string, args ...any) error {
	res, err := s.DB.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetUserAdmin(ctx context.Context, id int64, admin bool) error {
	return s.exec1(ctx, "UPDATE users SET is_admin=$2 WHERE id=$1", id, admin)
}

func (s *Store) SetUserDisabled(ctx context.Context, id int64, disabled bool) error {
	return s.exec1(ctx, "UPDATE users SET disabled=$2 WHERE id=$1", id, disabled)
}

func (s *Store) SetUserPassword(ctx context.Context, id int64, hash string) error {
	return s.exec1(ctx, "UPDATE users SET password_hash=$2 WHERE id=$1", id, nullString(hash))
}

func (s *Store) SetUserDisplayName(ctx context.Context, id int64, name string) error {
	return s.exec1(ctx, "UPDATE users SET display_name=$2 WHERE id=$1", id, name)
}

func (s *Store) SetEmailVerified(ctx context.Context, id int64) error {
	return s.exec1(ctx, "UPDATE users SET email_verified=true WHERE id=$1", id)
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	return s.exec1(ctx, "DELETE FROM users WHERE id=$1", id)
}

// Identity links a user to an account at an OIDC provider.
type Identity struct {
	UserID    int64
	Issuer    string
	Subject   string
	CreatedAt time.Time
}

func (s *Store) AddIdentity(ctx context.Context, id *Identity) error {
	if id.CreatedAt.IsZero() {
		id.CreatedAt = time.Now()
	}
	_, err := s.DB.Exec(ctx, "INSERT INTO user_identities (user_id, issuer, subject, created_at) VALUES ($1, $2, $3, $4)",
		id.UserID, id.Issuer, id.Subject, id.CreatedAt.UnixMilli())
	if isUniqueViolation(err) {
		return errors.New("this SSO account is already linked to a Vigilum account")
	}
	return err
}

func (s *Store) GetUserByIdentity(ctx context.Context, issuer, subject string) (*User, error) {
	return scanUser(s.DB.QueryRow(ctx, "SELECT "+prefixed("u", userColumns)+
		" FROM users u JOIN user_identities i ON i.user_id=u.id WHERE i.issuer=$1 AND i.subject=$2", issuer, subject))
}

func (s *Store) ListIdentities(ctx context.Context, userID int64) ([]Identity, error) {
	rows, err := s.DB.Query(ctx, "SELECT user_id, issuer, subject, created_at FROM user_identities WHERE user_id=$1 ORDER BY created_at", userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []Identity
	for rows.Next() {
		var id Identity
		var created int64
		if err := rows.Scan(&id.UserID, &id.Issuer, &id.Subject, &created); err != nil {
			return nil, err
		}
		id.CreatedAt = time.UnixMilli(created)
		out = append(out, id)
	}
	return out, rows.Err()
}

// CountIdentitiesByUser returns how many SSO identities each user has.
func (s *Store) CountIdentitiesByUser(ctx context.Context) (map[int64]int, error) {
	rows, err := s.DB.Query(ctx, "SELECT user_id, COUNT(*) FROM user_identities GROUP BY user_id")
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (s *Store) DeleteIdentity(ctx context.Context, userID int64, issuer, subject string) error {
	return s.exec1(ctx, "DELETE FROM user_identities WHERE user_id=$1 AND issuer=$2 AND subject=$3", userID, issuer, subject)
}

func prefixed(alias, columns string) string {
	parts := strings.Split(columns, ", ")
	for i, p := range parts {
		parts[i] = alias + "." + p
	}
	return strings.Join(parts, ", ")
}
