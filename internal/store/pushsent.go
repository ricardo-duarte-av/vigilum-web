package store

import (
	"context"
	"time"
)

// pushSentKeep is how long a pushed article is remembered: notifications
// older than this are left alone.
const pushSentKeep = 7 * 24 * time.Hour

// AddPushSent records that articles were pushed to a user (their
// notifications may be on the user's devices).
func (s *Store) AddPushSent(ctx context.Context, userID int64, itemIDs []int64, now time.Time) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, id := range itemIDs {
			if _, err := s.DB.Exec(ctx, `INSERT INTO push_sent (user_id, item_id, sent_at) VALUES ($1, $2, $3)
				ON CONFLICT (user_id, item_id) DO UPDATE SET sent_at=excluded.sent_at`, userID, id, now.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}

// TakeReadPushed returns the pushed articles the user has read since, and
// forgets them (and pushes too old to matter).
func (s *Store) TakeReadPushed(ctx context.Context, userID int64, now time.Time) ([]int64, error) {
	var ids []int64
	err := s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.DB.Exec(ctx, "DELETE FROM push_sent WHERE user_id=$1 AND sent_at<$2", userID, now.Add(-pushSentKeep).UnixMilli()); err != nil {
			return err
		}
		var err error
		ids, err = s.ids(ctx, `SELECT p.item_id FROM push_sent p JOIN entries e ON e.user_id=p.user_id AND e.item_id=p.item_id
			WHERE p.user_id=$1 AND e.read_at IS NOT NULL ORDER BY p.item_id`, userID)
		if err != nil || len(ids) == 0 {
			return err
		}
		for _, id := range ids {
			if _, err := s.DB.Exec(ctx, "DELETE FROM push_sent WHERE user_id=$1 AND item_id=$2", userID, id); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}
