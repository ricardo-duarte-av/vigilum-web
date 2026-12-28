package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/util/dbutil"
)

// --- Feeds ---

type Feed struct {
	ID            int64
	URL           string
	SiteURL       string
	Title         string
	Description   string
	IconURL       string
	ETag          string
	LastModified  string
	NextFetchAt   time.Time
	LastFetchedAt time.Time
	LastSuccessAt time.Time
	ErrorCount    int
	LastError     string
	CreatedAt     time.Time
	IconCheckedAt time.Time
}

const feedColumns = "id, url, site_url, title, description, icon_url, etag, last_modified, next_fetch_at, last_fetched_at, last_success_at, error_count, last_error, created_at, icon_checked_at"

func scanFeed(row dbutil.Scannable) (*Feed, error) {
	var f Feed
	var next, fetched, success, created, iconChecked int64
	err := row.Scan(&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.Description, &f.IconURL, &f.ETag, &f.LastModified,
		&next, &fetched, &success, &f.ErrorCount, &f.LastError, &created, &iconChecked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	f.NextFetchAt, f.CreatedAt = msTime(next), msTime(created)
	f.LastFetchedAt, f.LastSuccessAt, f.IconCheckedAt = msTime(fetched), msTime(success), msTime(iconChecked)
	return &f, nil
}

// msTime converts Unix milliseconds to a time; 0 becomes the zero time.
func msTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// GetOrCreateFeed returns the feed with this URL, creating it if needed.
func (s *Store) GetOrCreateFeed(ctx context.Context, url string) (*Feed, bool, error) {
	f, err := s.GetFeedByURL(ctx, url)
	if err == nil {
		return f, false, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	_, err = s.DB.Exec(ctx, "INSERT INTO feeds (url, created_at) VALUES ($1, $2) ON CONFLICT (url) DO NOTHING", url, time.Now().UnixMilli())
	if err != nil {
		return nil, false, err
	}
	f, err = s.GetFeedByURL(ctx, url)
	return f, err == nil, err
}

func (s *Store) GetFeed(ctx context.Context, id int64) (*Feed, error) {
	return scanFeed(s.DB.QueryRow(ctx, "SELECT "+feedColumns+" FROM feeds WHERE id=$1", id))
}

func (s *Store) GetFeedByURL(ctx context.Context, url string) (*Feed, error) {
	return scanFeed(s.DB.QueryRow(ctx, "SELECT "+feedColumns+" FROM feeds WHERE url=$1", url))
}

// DueFeeds returns feeds with at least one subscriber whose next fetch is due.
func (s *Store) DueFeeds(ctx context.Context, now time.Time, limit int) ([]*Feed, error) {
	rows, err := s.DB.Query(ctx, "SELECT "+feedColumns+` FROM feeds
		WHERE next_fetch_at<=$1 AND EXISTS (SELECT 1 FROM subscriptions s WHERE s.feed_id=feeds.id)
		ORDER BY next_fetch_at LIMIT $2`, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Feed
	for rows.Next() {
		f, err := scanFeed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FetchResult records the outcome of one fetch.
type FetchResult struct {
	FeedID       int64
	FetchedAt    time.Time
	NextFetchAt  time.Time
	Success      bool
	Error        string
	ETag         string
	LastModified string
	// Metadata; empty values keep what is stored.
	Title, SiteURL, Description string
}

func (s *Store) RecordFetch(ctx context.Context, r FetchResult) error {
	if r.Success {
		_, err := s.DB.Exec(ctx, `UPDATE feeds SET
			etag=$2, last_modified=$3, next_fetch_at=$4, last_fetched_at=$5, last_success_at=$5, error_count=0, last_error='',
			title=CASE WHEN $6<>'' THEN $6 ELSE title END,
			site_url=CASE WHEN $7<>'' THEN $7 ELSE site_url END,
			description=CASE WHEN $8<>'' THEN $8 ELSE description END,
			meta_updated_at=CASE WHEN ($6<>'' AND $6<>title) OR ($7<>'' AND $7<>site_url) OR ($8<>'' AND $8<>description)
				THEN $5 ELSE meta_updated_at END
			WHERE id=$1`,
			r.FeedID, r.ETag, r.LastModified, r.NextFetchAt.UnixMilli(), r.FetchedAt.UnixMilli(),
			r.Title, r.SiteURL, r.Description)
		return err
	}
	_, err := s.DB.Exec(ctx, "UPDATE feeds SET next_fetch_at=$2, last_fetched_at=$3, error_count=error_count+1, last_error=$4 WHERE id=$1",
		r.FeedID, r.NextFetchAt.UnixMilli(), r.FetchedAt.UnixMilli(), r.Error)
	return err
}

// SetFeedIcon stores the feed's icon (empty: none found) and when it was
// looked up.
func (s *Store) SetFeedIcon(ctx context.Context, feedID int64, iconURL string, checkedAt time.Time) error {
	_, err := s.DB.Exec(ctx, `UPDATE feeds SET icon_url=$2, icon_checked_at=$3,
		meta_updated_at=CASE WHEN icon_url<>$2 THEN $3 ELSE meta_updated_at END WHERE id=$1`, feedID, iconURL, checkedAt.UnixMilli())
	return err
}

// FetchFeedSoon makes the scheduler pick up a feed at its next pass.
func (s *Store) FetchFeedSoon(ctx context.Context, feedID int64) error {
	_, err := s.DB.Exec(ctx, "UPDATE feeds SET next_fetch_at=0 WHERE id=$1", feedID)
	return err
}

// --- Items ---

type Enclosure struct {
	URL    string `json:"url"`
	Type   string `json:"type,omitempty"`
	Length int64  `json:"length,omitempty"`
}

type Item struct {
	ID          int64
	FeedID      int64
	GUID        string
	URL         string
	Title       string
	Author      string
	Content     string
	Summary     string
	ImageURL    string
	Enclosures  string // JSON
	PublishedAt time.Time
	FetchedAt   time.Time
	ContentHash []byte
	// Changed is set by StoreItems when the item was inserted or updated.
	Changed bool
}

// StoreItems inserts new items and updates changed ones, marking them
// Changed. New items get an unread entry for every subscriber. It returns
// the new item IDs of each subscriber.
func (s *Store) StoreItems(ctx context.Context, feedID int64, items []*Item) (map[int64][]int64, error) {
	newPerUser := map[int64][]int64{}
	err := s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		subscribers, err := s.feedSubscribers(ctx, feedID)
		if err != nil {
			return err
		}
		for _, it := range items {
			var id int64
			var hash []byte
			err := s.DB.QueryRow(ctx, "SELECT id, content_hash FROM items WHERE feed_id=$1 AND guid=$2", feedID, it.GUID).Scan(&id, &hash)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				err = s.DB.QueryRow(ctx, `INSERT INTO items
					(feed_id, guid, url, title, author, content, summary, image_url, enclosures, published_at, fetched_at, content_hash)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
					feedID, it.GUID, it.URL, it.Title, it.Author, it.Content, it.Summary, it.ImageURL, it.Enclosures,
					it.PublishedAt.UnixMilli(), it.FetchedAt.UnixMilli(), it.ContentHash).Scan(&it.ID)
				if err != nil {
					return fmt.Errorf("inserting item: %w", err)
				}
				it.Changed = true
				for _, uid := range subscribers {
					if _, err := s.DB.Exec(ctx, "INSERT INTO entries (user_id, item_id, updated_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
						uid, it.ID, time.Now().UnixMilli()); err != nil {
						return err
					}
					newPerUser[uid] = append(newPerUser[uid], it.ID)
				}
			case err != nil:
				return err
			case string(hash) != string(it.ContentHash):
				it.ID = id
				_, err := s.DB.Exec(ctx, `UPDATE items SET url=$2, title=$3, author=$4, content=$5, summary=$6, image_url=$7,
					enclosures=$8, content_hash=$9 WHERE id=$1`,
					id, it.URL, it.Title, it.Author, it.Content, it.Summary, it.ImageURL, it.Enclosures, it.ContentHash)
				if err != nil {
					return fmt.Errorf("updating item: %w", err)
				}
				// Clients that cached the item fetch it again on sync.
				if _, err := s.DB.Exec(ctx, "UPDATE entries SET updated_at=$2 WHERE item_id=$1", id, time.Now().UnixMilli()); err != nil {
					return err
				}
				it.Changed = true
			default:
				it.ID = id
			}
		}
		return nil
	})
	return newPerUser, err
}

func (s *Store) feedSubscribers(ctx context.Context, feedID int64) ([]int64, error) {
	rows, err := s.DB.Query(ctx, "SELECT user_id FROM subscriptions WHERE feed_id=$1", feedID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// --- Folders ---

type Folder struct {
	ID        int64
	UserID    int64
	Name      string
	Position  int
	CreatedAt time.Time
	UpdatedAt time.Time
}

var ErrFolderExists = errors.New("a folder with this name already exists")

func (s *Store) CreateFolder(ctx context.Context, userID int64, name string) (*Folder, error) {
	f := &Folder{UserID: userID, Name: name, CreatedAt: time.Now()}
	err := s.DB.QueryRow(ctx, `INSERT INTO folders (user_id, name, position, created_at, updated_at)
		VALUES ($1, $2, (SELECT COALESCE(MAX(position), 0) + 1 FROM folders WHERE user_id=$1), $3, $3) RETURNING id, position`,
		userID, name, f.CreatedAt.UnixMilli()).Scan(&f.ID, &f.Position)
	if isUniqueViolation(err) {
		return nil, ErrFolderExists
	}
	return f, err
}

func (s *Store) GetFolderByName(ctx context.Context, userID int64, name string) (*Folder, error) {
	var f Folder
	var created int64
	err := s.DB.QueryRow(ctx, "SELECT id, user_id, name, position, created_at FROM folders WHERE user_id=$1 AND name=$2", userID, name).
		Scan(&f.ID, &f.UserID, &f.Name, &f.Position, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	f.CreatedAt = msTime(created)
	return &f, err
}

func (s *Store) ListFolders(ctx context.Context, userID int64) ([]*Folder, error) {
	rows, err := s.DB.Query(ctx, "SELECT id, user_id, name, position, created_at, updated_at FROM folders WHERE user_id=$1 ORDER BY position, name", userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Folder
	for rows.Next() {
		var f Folder
		var created, updated int64
		if err := rows.Scan(&f.ID, &f.UserID, &f.Name, &f.Position, &created, &updated); err != nil {
			return nil, err
		}
		f.CreatedAt, f.UpdatedAt = msTime(created), msTime(updated)
		out = append(out, &f)
	}
	return out, rows.Err()
}

func (s *Store) RenameFolder(ctx context.Context, userID, folderID int64, name string) error {
	err := s.exec1(ctx, "UPDATE folders SET name=$3, updated_at=$4 WHERE id=$1 AND user_id=$2", folderID, userID, name, time.Now().UnixMilli())
	if isUniqueViolation(err) {
		return ErrFolderExists
	}
	return err
}

// DeleteFolder removes a folder; its subscriptions move to no folder.
func (s *Store) DeleteFolder(ctx context.Context, userID, folderID int64) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		now := time.Now().UnixMilli()
		if _, err := s.DB.Exec(ctx, "UPDATE subscriptions SET folder_id=NULL, updated_at=$3 WHERE folder_id=$1 AND user_id=$2",
			folderID, userID, now); err != nil {
			return err
		}
		if err := s.exec1(ctx, "DELETE FROM folders WHERE id=$1 AND user_id=$2", folderID, userID); err != nil {
			return err
		}
		return s.recordDeletion(ctx, userID, DeletedFolder, folderID, now)
	})
}

// --- Subscriptions ---

// Article layouts a feed can be set to.
const (
	ViewList    = "list"
	ViewCards   = "cards"
	ViewGallery = "gallery"
)

// ValidView reports whether v is a layout, or empty (no preference).
func ValidView(v string) bool {
	return v == "" || v == ViewList || v == ViewCards || v == ViewGallery
}

type Subscription struct {
	ID          int64
	UserID      int64
	FeedID      int64
	FolderID    int64 // 0: no folder
	Title       string
	PushEnabled bool
	// ViewWeb and ViewApp are the feed's article layout on the web and in
	// the apps (a View); empty follows the reader's own setting.
	ViewWeb   string
	ViewApp   string
	CreatedAt time.Time
	// UpdatedAt is when the subscription or its feed's metadata last changed.
	UpdatedAt time.Time
	Feed      *Feed
	Unread    int
}

// DisplayTitle is the user's title, else the feed's, else its URL.
func (s *Subscription) DisplayTitle() string {
	switch {
	case s.Title != "":
		return s.Title
	case s.Feed != nil && s.Feed.Title != "":
		return s.Feed.Title
	case s.Feed != nil:
		return s.Feed.URL
	}
	return ""
}

var ErrAlreadySubscribed = errors.New("you are already subscribed to this feed")

// backfillItems is how many existing items a new subscriber gets as unread.
const backfillItems = 50

// Subscribe adds a subscription and gives the user the feed's latest items.
func (s *Store) Subscribe(ctx context.Context, sub *Subscription) error {
	sub.CreatedAt = time.Now()
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		err := s.DB.QueryRow(ctx, `INSERT INTO subscriptions (user_id, feed_id, folder_id, title, push_enabled, view_web, view_app, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING id`,
			sub.UserID, sub.FeedID, nullInt(sub.FolderID), sub.Title, sub.PushEnabled, sub.ViewWeb, sub.ViewApp, sub.CreatedAt.UnixMilli()).Scan(&sub.ID)
		if isUniqueViolation(err) {
			return ErrAlreadySubscribed
		} else if err != nil {
			return err
		}
		_, err = s.DB.Exec(ctx, `INSERT INTO entries (user_id, item_id, updated_at)
			SELECT $1, id, $4 FROM items WHERE feed_id=$2 ORDER BY published_at DESC LIMIT $3
			ON CONFLICT DO NOTHING`, sub.UserID, sub.FeedID, backfillItems, sub.CreatedAt.UnixMilli())
		return err
	})
}

// Unsubscribe removes a subscription and the user's entries of that feed,
// except starred ones.
func (s *Store) Unsubscribe(ctx context.Context, userID, subID int64) error {
	return s.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		var feedID int64
		err := s.DB.QueryRow(ctx, "DELETE FROM subscriptions WHERE id=$1 AND user_id=$2 RETURNING feed_id", subID, userID).Scan(&feedID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		_, err = s.DB.Exec(ctx, `DELETE FROM entries WHERE user_id=$1 AND starred_at IS NULL
			AND item_id IN (SELECT id FROM items WHERE feed_id=$2)`, userID, feedID)
		if err != nil {
			return err
		}
		// Clients drop the subscription and its entries that are not starred.
		return s.recordDeletion(ctx, userID, DeletedSubscription, subID, time.Now().UnixMilli())
	})
}

func (s *Store) UpdateSubscription(ctx context.Context, sub *Subscription) error {
	return s.exec1(ctx, "UPDATE subscriptions SET folder_id=$3, title=$4, push_enabled=$5, view_web=$6, view_app=$7, updated_at=$8 WHERE id=$1 AND user_id=$2",
		sub.ID, sub.UserID, nullInt(sub.FolderID), sub.Title, sub.PushEnabled, sub.ViewWeb, sub.ViewApp, time.Now().UnixMilli())
}

// ListSubscriptions returns the user's subscriptions with feed details and
// unread counts.
func (s *Store) ListSubscriptions(ctx context.Context, userID int64) ([]*Subscription, error) {
	rows, err := s.DB.Query(ctx, `SELECT s.id, s.user_id, s.feed_id, s.folder_id, s.title, s.push_enabled, s.view_web, s.view_app, s.created_at,
		CASE WHEN s.updated_at > f.meta_updated_at THEN s.updated_at ELSE f.meta_updated_at END,
		(SELECT COUNT(*) FROM entries e JOIN items i ON i.id=e.item_id WHERE e.user_id=s.user_id AND i.feed_id=s.feed_id AND e.read_at IS NULL),
		`+prefixed("f", feedColumns)+`
		FROM subscriptions s JOIN feeds f ON f.id=s.feed_id WHERE s.user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*Subscription
	for rows.Next() {
		var sub Subscription
		var folder sql.NullInt64
		var created, updated int64
		var f Feed
		var next, fetched, success, fcreated, iconChecked int64
		if err := rows.Scan(&sub.ID, &sub.UserID, &sub.FeedID, &folder, &sub.Title, &sub.PushEnabled, &sub.ViewWeb, &sub.ViewApp, &created, &updated, &sub.Unread,
			&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.Description, &f.IconURL, &f.ETag, &f.LastModified,
			&next, &fetched, &success, &f.ErrorCount, &f.LastError, &fcreated, &iconChecked); err != nil {
			return nil, err
		}
		f.NextFetchAt, f.LastFetchedAt, f.LastSuccessAt, f.CreatedAt = msTime(next), msTime(fetched), msTime(success), msTime(fcreated)
		f.IconCheckedAt = msTime(iconChecked)
		sub.FolderID, sub.CreatedAt, sub.UpdatedAt, sub.Feed = folder.Int64, msTime(created), msTime(updated), &f
		out = append(out, &sub)
	}
	return out, rows.Err()
}

func nullInt(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: v != 0} }

// --- Entries ---

// Entry is an item as one user sees it.
type Entry struct {
	Item
	FeedTitle string
	SiteURL   string
	IconURL   string
	ReadAt    time.Time
	StarredAt time.Time
	// UpdatedAt is when the entry's state or its item's content last changed.
	UpdatedAt time.Time
}

func (e *Entry) Read() bool    { return !e.ReadAt.IsZero() }
func (e *Entry) Starred() bool { return !e.StarredAt.IsZero() }

// EntryFilter selects entries. Zero values mean "no restriction".
type EntryFilter struct {
	FeedID      int64
	FolderID    int64
	UnreadOnly  bool
	StarredOnly bool
	// Cursor: return entries strictly older than (BeforePublished, BeforeID).
	BeforePublished time.Time
	BeforeID        int64
	Limit           int
	// MaxFetchedAt limits to items fetched at or before this time (for
	// "mark all read" up to what the user has seen).
	MaxFetchedAt time.Time
	// MinFetchedAt limits to items fetched strictly after this time (new
	// since a page was shown).
	MinFetchedAt time.Time
}

// where builds the shared WHERE clause; args[0] is the user ID.
func (f EntryFilter) where(userID int64) (string, []any) {
	args := []any{userID}
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	var b strings.Builder
	b.WriteString("e.user_id=$1")
	if f.FeedID != 0 {
		b.WriteString(" AND i.feed_id=" + arg(f.FeedID))
	}
	if f.FolderID != 0 {
		b.WriteString(" AND i.feed_id IN (SELECT feed_id FROM subscriptions WHERE user_id=$1 AND folder_id=" + arg(f.FolderID) + ")")
	}
	if f.UnreadOnly {
		b.WriteString(" AND e.read_at IS NULL")
	}
	if f.StarredOnly {
		b.WriteString(" AND e.starred_at IS NOT NULL")
	}
	if !f.BeforePublished.IsZero() {
		p := arg(f.BeforePublished.UnixMilli())
		b.WriteString(" AND (i.published_at<" + p + " OR (i.published_at=" + p + " AND i.id<" + arg(f.BeforeID) + "))")
	}
	if !f.MaxFetchedAt.IsZero() {
		b.WriteString(" AND i.fetched_at<=" + arg(f.MaxFetchedAt.UnixMilli()))
	}
	if !f.MinFetchedAt.IsZero() {
		b.WriteString(" AND i.fetched_at>" + arg(f.MinFetchedAt.UnixMilli()))
	}
	return b.String(), args
}

const entrySelect = `SELECT i.id, i.feed_id, i.guid, i.url, i.title, i.author, %s, i.summary, i.image_url, i.enclosures,
	i.published_at, i.fetched_at, CASE WHEN s.title<>'' THEN s.title ELSE f.title END, f.site_url, f.icon_url, e.read_at, e.starred_at,
	e.updated_at
	FROM entries e JOIN items i ON i.id=e.item_id JOIN feeds f ON f.id=i.feed_id
	LEFT JOIN subscriptions s ON s.user_id=e.user_id AND s.feed_id=i.feed_id`

func scanEntry(row dbutil.Scannable) (*Entry, error) {
	var e Entry
	var published, fetched, updated int64
	var readAt, starredAt sql.NullInt64
	err := row.Scan(&e.ID, &e.FeedID, &e.GUID, &e.URL, &e.Title, &e.Author, &e.Content, &e.Summary, &e.ImageURL, &e.Enclosures,
		&published, &fetched, &e.FeedTitle, &e.SiteURL, &e.IconURL, &readAt, &starredAt, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	e.PublishedAt, e.FetchedAt, e.UpdatedAt = msTime(published), msTime(fetched), msTime(updated)
	if readAt.Valid {
		e.ReadAt = msTime(readAt.Int64)
	}
	if starredAt.Valid {
		e.StarredAt = msTime(starredAt.Int64)
	}
	return &e, nil
}

// ListEntries returns entries newest first, without their full content.
func (s *Store) ListEntries(ctx context.Context, userID int64, f EntryFilter) ([]*Entry, error) {
	where, args := f.where(userID)
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := fmt.Sprintf(entrySelect, "''") + " WHERE " + where + fmt.Sprintf(" ORDER BY i.published_at DESC, i.id DESC LIMIT %d", limit)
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

// GetEntry returns one entry with its content.
func (s *Store) GetEntry(ctx context.Context, userID, itemID int64) (*Entry, error) {
	return scanEntry(s.DB.QueryRow(ctx, fmt.Sprintf(entrySelect, "i.content")+" WHERE e.user_id=$1 AND e.item_id=$2", userID, itemID))
}

func (s *Store) SetRead(ctx context.Context, userID int64, itemIDs []int64, read bool) error {
	q := "UPDATE entries SET read_at=NULL, updated_at=$3 WHERE user_id=$1 AND item_id=$2 AND read_at IS NOT NULL"
	args := []any{userID, int64(0), time.Now().UnixMilli()}
	if read {
		q = "UPDATE entries SET read_at=$3, updated_at=$3 WHERE user_id=$1 AND item_id=$2 AND read_at IS NULL"
	}
	for _, id := range itemIDs {
		args[1] = id
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetStarred(ctx context.Context, userID, itemID int64, starred bool) error {
	var v sql.NullInt64
	if starred {
		v = sql.NullInt64{Int64: time.Now().UnixMilli(), Valid: true}
	}
	return s.exec1(ctx, "UPDATE entries SET starred_at=$3, updated_at=$4 WHERE user_id=$1 AND item_id=$2", userID, itemID, v, time.Now().UnixMilli())
}

// MarkAllRead marks every unread entry matching f as read.
func (s *Store) MarkAllRead(ctx context.Context, userID int64, f EntryFilter) (int64, error) {
	f.UnreadOnly = true
	where, args := f.where(userID)
	args = append(args, time.Now().UnixMilli())
	res, err := s.DB.Exec(ctx, fmt.Sprintf(`UPDATE entries SET read_at=$%[1]d, updated_at=$%[1]d WHERE user_id=$1 AND item_id IN (
		SELECT e.item_id FROM entries e JOIN items i ON i.id=e.item_id WHERE %[2]s)`, len(args), where), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountEntries counts the entries matching f (Limit and the cursor are
// ignored).
func (s *Store) CountEntries(ctx context.Context, userID int64, f EntryFilter) (int, error) {
	f.BeforePublished, f.BeforeID, f.Limit = time.Time{}, 0, 0
	where, args := f.where(userID)
	var n int
	err := s.DB.QueryRow(ctx, "SELECT COUNT(*) FROM entries e JOIN items i ON i.id=e.item_id WHERE "+where, args...).Scan(&n)
	return n, err
}

// EntryState is an entry's read and starred flags.
type EntryState struct {
	Read    bool
	Starred bool
}

// EntryStates returns the flags of the user's entries among itemIDs; ids
// that are not the user's are left out.
func (s *Store) EntryStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]EntryState, error) {
	out := map[int64]EntryState{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	args := []any{userID}
	ph := make([]string, len(itemIDs))
	for i, id := range itemIDs {
		args = append(args, id)
		ph[i] = fmt.Sprintf("$%d", i+2)
	}
	rows, err := s.DB.Query(ctx, "SELECT item_id, read_at IS NOT NULL, starred_at IS NOT NULL FROM entries WHERE user_id=$1 AND item_id IN ("+
		strings.Join(ph, ",")+")", args...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	for rows.Next() {
		var id int64
		var st EntryState
		if err := rows.Scan(&id, &st.Read, &st.Starred); err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, rows.Err()
}

// Counts are the user's unread totals.
type Counts struct {
	Unread  int
	Starred int
}

func (s *Store) EntryCounts(ctx context.Context, userID int64) (Counts, error) {
	var c Counts
	err := s.DB.QueryRow(ctx, `SELECT
		COALESCE(SUM(CASE WHEN read_at IS NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN starred_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		FROM entries WHERE user_id=$1`, userID).Scan(&c.Unread, &c.Starred)
	return c, err
}

// FailingFeed is a subscribed feed that has not been fetched successfully
// for a while.
type FailingFeed struct {
	Feed
	Subscribers int
}

// FailingFeeds lists subscribed feeds with at least minErrors consecutive
// errors and no success since before cutoff.
func (s *Store) FailingFeeds(ctx context.Context, cutoff time.Time, minErrors int) ([]*FailingFeed, error) {
	rows, err := s.DB.Query(ctx, "SELECT "+prefixed("f", feedColumns)+`, (SELECT COUNT(*) FROM subscriptions s WHERE s.feed_id=f.id)
		FROM feeds f WHERE f.error_count>=$1 AND f.last_success_at<$2
		AND EXISTS (SELECT 1 FROM subscriptions s WHERE s.feed_id=f.id) ORDER BY f.id`, minErrors, cutoff.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []*FailingFeed
	for rows.Next() {
		var ff FailingFeed
		f, err := scanFeed(scanWithExtra{rows, []any{&ff.Subscribers}})
		if err != nil {
			return nil, err
		}
		ff.Feed = *f
		out = append(out, &ff)
	}
	return out, rows.Err()
}

// scanWithExtra appends destinations for columns after a known set.
type scanWithExtra struct {
	row   dbutil.Scannable
	extra []any
}

func (s scanWithExtra) Scan(dest ...any) error { return s.row.Scan(append(dest, s.extra...)...) }
