package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/util/dbutil"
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
	// DigestOver: a batch with more articles than this is sent as a digest
	// (0: always, DigestNever: never).
	DigestOver int
	// Quiet rooms get articles as notices, which clients don't notify for.
	Quiet bool
	// Reactions: the bot adds reaction shortcuts under each article.
	Reactions bool
}

const (
	DefaultDigestOver = 15
	DigestNever       = -1
)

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

const matrixRoomColumns = "room_id, user_id, matrix_user, created_at, paused, digest_over, quiet, reactions"

func scanMatrixRoom(row dbutil.Scannable) (*MatrixRoom, error) {
	var r MatrixRoom
	var created int64
	if err := row.Scan(&r.RoomID, &r.UserID, &r.MatrixUser, &created, &r.Paused, &r.DigestOver, &r.Quiet, &r.Reactions); err != nil {
		return nil, err
	}
	r.CreatedAt = msTime(created)
	return &r, nil
}

// MatrixRoom returns a room's settings.
func (s *Store) MatrixRoom(ctx context.Context, roomID string) (*MatrixRoom, error) {
	r, err := scanMatrixRoom(s.DB.QueryRow(ctx, "SELECT "+matrixRoomColumns+" FROM matrix_rooms WHERE room_id=$1", roomID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// MatrixRooms returns a user's RSS rooms.
func (s *Store) MatrixRooms(ctx context.Context, userID int64) ([]*MatrixRoom, error) {
	return s.matrixRooms(ctx, "SELECT "+matrixRoomColumns+" FROM matrix_rooms WHERE user_id=$1 ORDER BY created_at", userID)
}

// AllMatrixRooms returns every RSS room.
func (s *Store) AllMatrixRooms(ctx context.Context) ([]*MatrixRoom, error) {
	return s.matrixRooms(ctx, "SELECT "+matrixRoomColumns+" FROM matrix_rooms ORDER BY created_at")
}

func (s *Store) matrixRooms(ctx context.Context, query string, args ...any) ([]*MatrixRoom, error) {
	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*MatrixRoom
	for rows.Next() {
		r, err := scanMatrixRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateMatrixRoom saves a room's settings (paused, digest, quiet,
// reactions).
func (s *Store) UpdateMatrixRoom(ctx context.Context, r *MatrixRoom) error {
	_, err := s.DB.Exec(ctx, "UPDATE matrix_rooms SET paused=$2, digest_over=$3, quiet=$4, reactions=$5 WHERE room_id=$1",
		r.RoomID, r.Paused, r.DigestOver, r.Quiet, r.Reactions)
	return err
}

// MatrixRoomSources returns the feeds and folders a room is limited to
// (none: it gets everything).
func (s *Store) MatrixRoomSources(ctx context.Context, roomID string) (feeds, folders []int64, err error) {
	if feeds, err = s.ids(ctx, "SELECT feed_id FROM matrix_room_feeds WHERE room_id=$1 ORDER BY feed_id", roomID); err != nil {
		return nil, nil, err
	}
	folders, err = s.ids(ctx, "SELECT folder_id FROM matrix_room_folders WHERE room_id=$1 ORDER BY folder_id", roomID)
	return feeds, folders, err
}

// SetMatrixRoomSources limits a room to feeds and folders; none lifts the
// limit.
func (s *Store) SetMatrixRoomSources(ctx context.Context, roomID string, feeds, folders []int64) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.DB.Exec(ctx, "DELETE FROM matrix_room_feeds WHERE room_id=$1", roomID); err != nil {
			return err
		}
		if _, err := s.DB.Exec(ctx, "DELETE FROM matrix_room_folders WHERE room_id=$1", roomID); err != nil {
			return err
		}
		for _, id := range feeds {
			if _, err := s.DB.Exec(ctx, "INSERT INTO matrix_room_feeds (room_id, feed_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", roomID, id); err != nil {
				return err
			}
		}
		for _, id := range folders {
			if _, err := s.DB.Exec(ctx, "INSERT INTO matrix_room_folders (room_id, folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", roomID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// MatrixMutes returns the feeds muted in a room.
func (s *Store) MatrixMutes(ctx context.Context, roomID string) ([]int64, error) {
	return s.ids(ctx, "SELECT feed_id FROM matrix_mutes WHERE room_id=$1 ORDER BY feed_id", roomID)
}

// SetMatrixMute mutes or unmutes a feed in a room. It reports whether
// anything changed.
func (s *Store) SetMatrixMute(ctx context.Context, roomID string, feedID int64, muted bool) (bool, error) {
	var res sql.Result
	var err error
	if muted {
		res, err = s.DB.Exec(ctx, "INSERT INTO matrix_mutes (room_id, feed_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", roomID, feedID)
	} else {
		res, err = s.DB.Exec(ctx, "DELETE FROM matrix_mutes WHERE room_id=$1 AND feed_id=$2", roomID, feedID)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) ids(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteMatrixRoom forgets a room (the bot left it, or the owner asked).
func (s *Store) DeleteMatrixRoom(ctx context.Context, roomID string) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM matrix_rooms WHERE room_id=$1", roomID)
	return err
}

// AddMatrixPost records that a message in a room is about an item, with
// the message's content (JSON, to edit it later; may be empty).
func (s *Store) AddMatrixPost(ctx context.Context, roomID, eventID string, itemID int64, content string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO matrix_posts (event_id, room_id, item_id, created_at, content) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (event_id) DO NOTHING`, eventID, roomID, itemID, time.Now().UnixMilli(), sql.NullString{String: content, Valid: content != ""})
	return err
}

// MatrixPost is a posted article whose shown state is out of date.
type MatrixPost struct {
	EventID, RoomID string
	ItemID          int64
	Content         string
	// Read and Starred are the article's state now.
	Read, Starred bool
}

// StaleMatrixPosts returns up to limit posts in a user's rooms that show
// another read/starred state than the article has now (posts without
// stored content can't be edited and are left out).
func (s *Store) StaleMatrixPosts(ctx context.Context, userID int64, limit int) ([]*MatrixPost, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.event_id, p.room_id, p.item_id, p.content, e.read_at IS NOT NULL, e.starred_at IS NOT NULL
		FROM matrix_posts p JOIN matrix_rooms r ON r.room_id=p.room_id JOIN entries e ON e.user_id=r.user_id AND e.item_id=p.item_id
		WHERE r.user_id=$1 AND p.content IS NOT NULL
		AND ((e.read_at IS NOT NULL) <> p.shown_read OR (e.starred_at IS NOT NULL) <> p.shown_starred)
		ORDER BY p.created_at LIMIT $2`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*MatrixPost
	for rows.Next() {
		var p MatrixPost
		if err := rows.Scan(&p.EventID, &p.RoomID, &p.ItemID, &p.Content, &p.Read, &p.Starred); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// SetMatrixPostShown records the state a post shows now.
func (s *Store) SetMatrixPostShown(ctx context.Context, eventID string, read, starred bool) error {
	_, err := s.DB.Exec(ctx, "UPDATE matrix_posts SET shown_read=$2, shown_starred=$3 WHERE event_id=$1", eventID, read, starred)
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

// MatrixCounts sums up the bot's use, for admins.
type MatrixCounts struct {
	Users, Links, Rooms, Posts int
}

// CountMatrix counts linked users and accounts, rooms and posts.
func (s *Store) CountMatrix(ctx context.Context) (MatrixCounts, error) {
	var c MatrixCounts
	err := s.DB.QueryRow(ctx, `SELECT (SELECT COUNT(DISTINCT user_id) FROM matrix_links), (SELECT COUNT(*) FROM matrix_links),
		(SELECT COUNT(*) FROM matrix_rooms), (SELECT COUNT(*) FROM matrix_posts)`).Scan(&c.Users, &c.Links, &c.Rooms, &c.Posts)
	return c, err
}
