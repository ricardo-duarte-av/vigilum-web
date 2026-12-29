package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Kinds of deleted objects reported to sync clients.
const (
	DeletedFolder       = "folder"
	DeletedSubscription = "subscription"
	DeletedEntry        = "entry"
)

func (s *Store) recordDeletion(ctx context.Context, userID int64, kind string, refID, at int64) error {
	_, err := s.DB.Exec(ctx, "INSERT INTO deletions (user_id, kind, ref_id, deleted_at) VALUES ($1, $2, $3, $4)", userID, kind, refID, at)
	return err
}

type Deletion struct {
	Kind  string
	RefID int64
}

// DeletionsSince lists what the user deleted at or after since.
func (s *Store) DeletionsSince(ctx context.Context, userID int64, since time.Time) ([]Deletion, error) {
	rows, err := s.DB.Query(ctx, "SELECT kind, ref_id FROM deletions WHERE user_id=$1 AND deleted_at>=$2 ORDER BY deleted_at",
		userID, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []Deletion
	for rows.Next() {
		var d Deletion
		if err := rows.Scan(&d.Kind, &d.RefID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SyncPosition is a keyset position in a user's entries ordered by
// (updated_at, item_id).
type SyncPosition struct {
	UpdatedAt int64 // ms
	ItemID    int64
}

// ChangedEntries returns entries changed after pos, oldest change first.
// If recentOnly is set (a client's first sync), only unread, starred and
// recently published entries are returned. withContent includes the HTML.
func (s *Store) ChangedEntries(ctx context.Context, userID int64, pos SyncPosition, recentSince time.Time, withContent bool, limit int) ([]*Entry, error) {
	content := "''"
	if withContent {
		content = "i.content"
	}
	q := fmt.Sprintf(entrySelect, content) + ` WHERE e.user_id=$1 AND (e.updated_at > $2 OR (e.updated_at = $2 AND e.item_id > $3))`
	args := []any{userID, pos.UpdatedAt, pos.ItemID}
	if !recentSince.IsZero() {
		args = append(args, recentSince.UnixMilli())
		q += fmt.Sprintf(" AND (e.read_at IS NULL OR e.starred_at IS NOT NULL OR i.published_at >= $%d)", len(args))
	}
	q += fmt.Sprintf(" ORDER BY e.updated_at, e.item_id LIMIT %d", limit)
	rows, err := s.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteOldDeletions forgets deletions older than cutoff; clients that
// have not synced since then do a full sync.
func (s *Store) DeleteOldDeletions(ctx context.Context, cutoff time.Time) error {
	_, err := s.DB.Exec(ctx, "DELETE FROM deletions WHERE deleted_at<$1", cutoff.UnixMilli())
	return err
}

// PushableEntries returns which of itemIDs are still unread for the user in
// subscriptions with notifications on, newest first.
func (s *Store) PushableEntries(ctx context.Context, userID int64, itemIDs []int64) ([]*Entry, error) {
	return s.newEntries(ctx, "''", " AND s.push_enabled", userID, itemIDs)
}

// MatrixEntries returns the given items' entries that are still unread and
// still subscribed to, newest first, with their content (for the Matrix
// bot, which picks images from it and filters feeds itself).
func (s *Store) MatrixEntries(ctx context.Context, userID int64, itemIDs []int64) ([]*Entry, error) {
	return s.newEntries(ctx, "i.content", " AND s.id IS NOT NULL", userID, itemIDs)
}

func (s *Store) newEntries(ctx context.Context, content, extra string, userID int64, itemIDs []int64) ([]*Entry, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	args := []any{userID}
	ph := make([]string, len(itemIDs))
	for i, id := range itemIDs {
		args = append(args, id)
		ph[i] = fmt.Sprintf("$%d", i+2)
	}
	q := fmt.Sprintf(entrySelect, content) + " WHERE e.user_id=$1 AND e.read_at IS NULL" + extra + " AND e.item_id IN (" +
		strings.Join(ph, ",") + ") ORDER BY i.published_at DESC, i.id DESC"
	rows, err := s.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
