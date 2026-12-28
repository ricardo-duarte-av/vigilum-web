package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	// syncLag re-sends changes this recent on the next sync, covering
	// transactions that commit slightly after their timestamp. Clients
	// apply changes idempotently.
	syncLag = 30 * time.Second
	// fullSyncRecent: a first sync gets unread, starred and this recent
	// entries.
	fullSyncRecent  = 14 * 24 * time.Hour
	SyncMaxLimit    = 1000
	SyncMaxContent  = 200
	syncDefaultSize = 200
)

// SyncResult is one page of changes.
type SyncResult struct {
	// Full: the client must replace its cache (first sync, or its cursor
	// is too old). Later pages of a full sync have Full=false.
	Full          bool
	Cursor        string
	More          bool
	Folders       []*store.Folder
	Subscriptions []*store.Subscription
	Entries       []*store.Entry
	Deleted       []store.Deletion
	Counts        store.Counts
}

// syncCursor is the opaque position clients pass back. Recent is set
// while paging through a first sync, which skips old read entries.
type syncCursor struct {
	store.SyncPosition
	Recent int64 // ms; 0: no recency filter
}

func (c syncCursor) String() string {
	s := fmt.Sprintf("v1.%d.%d", c.UpdatedAt, c.ItemID)
	if c.Recent > 0 {
		s += "." + strconv.FormatInt(c.Recent, 10)
	}
	return s
}

func parseCursor(s string) (syncCursor, bool) {
	parts := strings.Split(s, ".")
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != "v1" {
		return syncCursor{}, false
	}
	var nums [3]int64
	for i, p := range parts[1:] {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			return syncCursor{}, false
		}
		nums[i] = n
	}
	return syncCursor{SyncPosition: store.SyncPosition{UpdatedAt: nums[0], ItemID: nums[1]}, Recent: nums[2]}, true
}

// Sync returns the user's changes after cursor ("" for a first sync).
func (f *Feeds) Sync(ctx context.Context, u *store.User, cursor string, limit int, withContent bool) (*SyncResult, error) {
	maxLimit := SyncMaxLimit
	if withContent {
		maxLimit = SyncMaxContent
	}
	if limit <= 0 {
		limit = syncDefaultSize
	}
	limit = min(limit, maxLimit)

	now := time.Now()
	cur, ok := parseCursor(cursor)
	res := &SyncResult{}
	if !ok || (cur.Recent == 0 && time.UnixMilli(cur.UpdatedAt).Before(now.Add(-deletionsKept))) {
		res.Full = true
		cur = syncCursor{Recent: now.Add(-fullSyncRecent).UnixMilli()}
	}
	// Folders, subscriptions and deletions: everything on the first page of
	// a full sync, changes since the cursor otherwise.
	since := time.UnixMilli(cur.UpdatedAt)
	var recent time.Time
	if cur.Recent > 0 {
		recent = time.UnixMilli(cur.Recent)
	}

	entries, err := f.store.ChangedEntries(ctx, u.ID, cur.SyncPosition, recent, withContent, limit+1)
	if err != nil {
		return nil, err
	}
	if len(entries) > limit {
		entries = entries[:limit]
		res.More = true
		last := entries[len(entries)-1]
		res.Cursor = syncCursor{SyncPosition: store.SyncPosition{UpdatedAt: last.UpdatedAt.UnixMilli(), ItemID: last.ID}, Recent: cur.Recent}.String()
	} else {
		res.Cursor = syncCursor{SyncPosition: store.SyncPosition{UpdatedAt: now.Add(-syncLag).UnixMilli()}}.String()
	}
	res.Entries = entries

	folders, err := f.store.ListFolders(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, fo := range folders {
		if res.Full || !fo.UpdatedAt.Before(since) {
			res.Folders = append(res.Folders, fo)
		}
	}
	subs, err := f.store.ListSubscriptions(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range subs {
		if res.Full || !s.UpdatedAt.Before(since) {
			res.Subscriptions = append(res.Subscriptions, s)
		}
	}
	if !res.Full {
		if res.Deleted, err = f.store.DeletionsSince(ctx, u.ID, since); err != nil {
			return nil, err
		}
	}
	if res.Counts, err = f.store.EntryCounts(ctx, u.ID); err != nil {
		return nil, err
	}
	return res, nil
}
