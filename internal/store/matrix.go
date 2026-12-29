package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// MatrixLinkCode is a one-time code the bot gave a Matrix user, to confirm
// on the web which Vigilum account to link.
type MatrixLinkCode struct {
	CodeHash   []byte
	MatrixUser string
	RoomID     string
	ExpiresAt  time.Time
}

// MatrixRoom is a room that receives a Vigilum user's new articles.
type MatrixRoom struct {
	RoomID     string
	UserID     int64
	MatrixUser string
	CreatedAt  time.Time
	Paused     bool
}

// CreateMatrixLinkCode stores a code, dropping expired ones.
func (s *Store) CreateMatrixLinkCode(ctx context.Context, c *MatrixLinkCode) error {
	if _, err := s.DB.Exec(ctx, "DELETE FROM matrix_link_codes WHERE expires_at<=$1", time.Now().UnixMilli()); err != nil {
		return err
	}
	_, err := s.DB.Exec(ctx, "INSERT INTO matrix_link_codes (code_hash, matrix_user, room_id, expires_at) VALUES ($1, $2, $3, $4)",
		c.CodeHash, c.MatrixUser, c.RoomID, c.ExpiresAt.UnixMilli())
	return err
}

// MatrixLinkCode returns an unexpired code without using it.
func (s *Store) MatrixLinkCode(ctx context.Context, codeHash []byte, now time.Time) (*MatrixLinkCode, error) {
	return s.matrixLinkCode(ctx, "SELECT matrix_user, room_id, expires_at FROM matrix_link_codes WHERE code_hash=$1", codeHash, now)
}

// TakeMatrixLinkCode returns and deletes an unexpired code (single use).
func (s *Store) TakeMatrixLinkCode(ctx context.Context, codeHash []byte, now time.Time) (*MatrixLinkCode, error) {
	return s.matrixLinkCode(ctx, "DELETE FROM matrix_link_codes WHERE code_hash=$1 RETURNING matrix_user, room_id, expires_at", codeHash, now)
}

func (s *Store) matrixLinkCode(ctx context.Context, query string, codeHash []byte, now time.Time) (*MatrixLinkCode, error) {
	c := MatrixLinkCode{CodeHash: codeHash}
	var expires int64
	err := s.DB.QueryRow(ctx, query, codeHash).Scan(&c.MatrixUser, &c.RoomID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	c.ExpiresAt = msTime(expires)
	if !c.ExpiresAt.After(now) {
		return nil, ErrNotFound
	}
	return &c, nil
}

// LinkMatrix links a Matrix account to a Vigilum user, replacing an earlier
// link of that Matrix account (and dropping its rooms, which belonged to the
// other Vigilum user).
func (s *Store) LinkMatrix(ctx context.Context, matrixUser string, userID int64) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		var current int64
		err := s.DB.QueryRow(ctx, "SELECT user_id FROM matrix_links WHERE matrix_user=$1", matrixUser).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case current == userID:
			return nil
		default:
			if _, err := s.DB.Exec(ctx, "DELETE FROM matrix_links WHERE matrix_user=$1", matrixUser); err != nil {
				return err
			}
		}
		_, err = s.DB.Exec(ctx, "INSERT INTO matrix_links (matrix_user, user_id, created_at) VALUES ($1, $2, $3)",
			matrixUser, userID, time.Now().UnixMilli())
		return err
	})
}

// MatrixLinkedUser returns the Vigilum user a Matrix account is linked to.
func (s *Store) MatrixLinkedUser(ctx context.Context, matrixUser string) (int64, error) {
	var userID int64
	err := s.DB.QueryRow(ctx, "SELECT user_id FROM matrix_links WHERE matrix_user=$1", matrixUser).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}

// UnlinkMatrix removes a Matrix account's link and its rooms.
func (s *Store) UnlinkMatrix(ctx context.Context, matrixUser string) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM matrix_links WHERE matrix_user=$1", matrixUser)
	return err
}

// MatrixLinks returns the Matrix accounts linked to a Vigilum user.
func (s *Store) MatrixLinks(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.DB.Query(ctx, "SELECT matrix_user FROM matrix_links WHERE user_id=$1 ORDER BY created_at", userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetMatrixRoom makes a room a user's RSS room (or moves it to another
// linked Matrix account of theirs).
func (s *Store) SetMatrixRoom(ctx context.Context, roomID string, userID int64, matrixUser string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO matrix_rooms (room_id, user_id, matrix_user, created_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (room_id) DO UPDATE SET user_id=excluded.user_id, matrix_user=excluded.matrix_user`,
		roomID, userID, matrixUser, time.Now().UnixMilli())
	return err
}

// MatrixRoom returns a room's settings.
func (s *Store) MatrixRoom(ctx context.Context, roomID string) (*MatrixRoom, error) {
	r := MatrixRoom{RoomID: roomID}
	var created int64
	err := s.DB.QueryRow(ctx, "SELECT user_id, matrix_user, created_at, paused FROM matrix_rooms WHERE room_id=$1", roomID).
		Scan(&r.UserID, &r.MatrixUser, &created, &r.Paused)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	r.CreatedAt = msTime(created)
	return &r, nil
}

// MatrixRooms returns a user's RSS rooms.
func (s *Store) MatrixRooms(ctx context.Context, userID int64) ([]*MatrixRoom, error) {
	rows, err := s.DB.Query(ctx, "SELECT room_id, matrix_user, created_at, paused FROM matrix_rooms WHERE user_id=$1 ORDER BY created_at", userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*MatrixRoom
	for rows.Next() {
		r := MatrixRoom{UserID: userID}
		var created int64
		if err := rows.Scan(&r.RoomID, &r.MatrixUser, &created, &r.Paused); err != nil {
			return nil, err
		}
		r.CreatedAt = msTime(created)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// DeleteMatrixRoom forgets a room (the bot left it, or the owner asked).
func (s *Store) DeleteMatrixRoom(ctx context.Context, roomID string) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM matrix_rooms WHERE room_id=$1", roomID)
	return err
}

// AddMatrixPost records that a message in a room is about an item.
func (s *Store) AddMatrixPost(ctx context.Context, roomID, eventID string, itemID int64) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO matrix_posts (event_id, room_id, item_id, created_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (event_id) DO NOTHING`, eventID, roomID, itemID, time.Now().UnixMilli())
	return err
}

// MatrixPostItem returns the item a message in a room is about (ErrNotFound
// if the message is not a post).
func (s *Store) MatrixPostItem(ctx context.Context, roomID, eventID string) (int64, error) {
	var itemID int64
	err := s.DB.QueryRow(ctx, "SELECT item_id FROM matrix_posts WHERE event_id=$1 AND room_id=$2", eventID, roomID).Scan(&itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return itemID, err
}
