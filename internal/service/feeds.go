package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/live"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Discoverer finds and fetches feeds (the fetcher; faked in tests).
type Discoverer interface {
	Discover(ctx context.Context, raw string) ([]fetcher.Candidate, error)
	FetchNow(ctx context.Context, feed *store.Feed) error
}

type Feeds struct {
	store *store.Store
	fetch Discoverer
	live  *live.Hub
	log   zerolog.Logger
	// OnRead, when set, is told when a user reads articles (to dismiss
	// their notifications on other devices).
	OnRead func(userID int64)
}

// SetLive makes changes known to the user's open pages and apps.
func (f *Feeds) SetLive(h *live.Hub) { f.live = h }

// changed tells the user's listeners about a change, if err is nil.
// read tells OnRead that the user read articles.
func (f *Feeds) read(u *store.User) {
	if f.OnRead != nil {
		f.OnRead(u.ID)
	}
}

func (f *Feeds) changed(u *store.User, err error) error {
	if err == nil {
		f.live.Publish(u.ID, live.Changed)
	}
	return err
}

func NewFeeds(st *store.Store, d Discoverer, log zerolog.Logger) *Feeds {
	return &Feeds{store: st, fetch: d, log: log.With().Str("component", "feeds").Logger()}
}

// --- Subscriptions ---

// Subscribe finds the feed at rawURL and subscribes the user. If the page
// offers several feeds, nothing is subscribed and the choices are returned.
func (f *Feeds) Subscribe(ctx context.Context, u *store.User, rawURL string, folderID int64) (*store.Subscription, []fetcher.Candidate, error) {
	if err := f.checkFolder(ctx, u, folderID); err != nil {
		return nil, nil, err
	}
	candidates, err := f.fetch.Discover(ctx, rawURL)
	if err != nil {
		return nil, nil, ValidationError{"Could not find a feed: " + err.Error()}
	}
	if len(candidates) > 1 {
		return nil, candidates, nil
	}
	feed, _, err := f.store.GetOrCreateFeed(ctx, candidates[0].URL)
	if err != nil {
		return nil, nil, err
	}
	sub := &store.Subscription{UserID: u.ID, FeedID: feed.ID, FolderID: folderID, PushEnabled: true}
	if err := f.store.Subscribe(ctx, sub); errors.Is(err, store.ErrAlreadySubscribed) {
		return nil, nil, ValidationError{err.Error()}
	} else if err != nil {
		return nil, nil, err
	}
	if feed.LastSuccessAt.IsZero() {
		// First subscriber: fetch now so the reader is not empty.
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := f.fetch.FetchNow(fctx, feed); err != nil {
			f.log.Info().Err(err).Str("url", feed.URL).Msg("First fetch of new feed failed")
		}
	}
	sub.Feed, _ = f.store.GetFeed(ctx, feed.ID)
	_ = f.changed(u, nil)
	return sub, nil, nil
}

func (f *Feeds) Unsubscribe(ctx context.Context, u *store.User, subID int64) error {
	return f.changed(u, f.store.Unsubscribe(ctx, u.ID, subID))
}

// SubscriptionSettings are what a user can change about a subscription.
type SubscriptionSettings struct {
	FolderID int64
	Title    string
	Push     bool
	// ViewWeb and ViewApp: a store.View* layout, or "" for none.
	ViewWeb, ViewApp string
}

// SubscriptionSettingsOf returns a subscription's current settings.
func SubscriptionSettingsOf(sub *store.Subscription) SubscriptionSettings {
	return SubscriptionSettings{FolderID: sub.FolderID, Title: sub.Title, Push: sub.PushEnabled, ViewWeb: sub.ViewWeb, ViewApp: sub.ViewApp}
}

// UpdateSubscription changes a subscription's settings.
func (f *Feeds) UpdateSubscription(ctx context.Context, u *store.User, subID int64, c SubscriptionSettings) error {
	if err := f.checkFolder(ctx, u, c.FolderID); err != nil {
		return err
	}
	title := strings.TrimSpace(c.Title)
	if len(title) > 200 {
		return ValidationError{"title is too long"}
	}
	if !store.ValidView(c.ViewWeb) || !store.ValidView(c.ViewApp) {
		return ValidationError{"unknown layout"}
	}
	return f.changed(u, f.store.UpdateSubscription(ctx, &store.Subscription{
		ID: subID, UserID: u.ID, FolderID: c.FolderID, Title: title, PushEnabled: c.Push, ViewWeb: c.ViewWeb, ViewApp: c.ViewApp,
	}))
}

// RefreshFeed asks the fetcher to fetch a subscribed feed at its next pass.
func (f *Feeds) RefreshFeed(ctx context.Context, u *store.User, subID int64) error {
	sub, err := f.subscription(ctx, u, subID)
	if err != nil {
		return err
	}
	return f.store.FetchFeedSoon(ctx, sub.FeedID)
}

func (f *Feeds) subscription(ctx context.Context, u *store.User, subID int64) (*store.Subscription, error) {
	subs, err := f.store.ListSubscriptions(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range subs {
		if s.ID == subID {
			return s, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *Feeds) checkFolder(ctx context.Context, u *store.User, folderID int64) error {
	if folderID == 0 {
		return nil
	}
	folders, err := f.store.ListFolders(ctx, u.ID)
	if err != nil {
		return err
	}
	for _, fo := range folders {
		if fo.ID == folderID {
			return nil
		}
	}
	return store.ErrNotFound
}

// --- Folders ---

func cleanFolderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return "", ValidationError{"folder names must be 1 to 100 characters"}
	}
	return name, nil
}

func (f *Feeds) CreateFolder(ctx context.Context, u *store.User, name string) (*store.Folder, error) {
	name, err := cleanFolderName(name)
	if err != nil {
		return nil, err
	}
	fo, err := f.store.CreateFolder(ctx, u.ID, name)
	if errors.Is(err, store.ErrFolderExists) {
		return nil, ValidationError{err.Error()}
	}
	return fo, f.changed(u, err)
}

func (f *Feeds) RenameFolder(ctx context.Context, u *store.User, folderID int64, name string) error {
	name, err := cleanFolderName(name)
	if err != nil {
		return err
	}
	err = f.store.RenameFolder(ctx, u.ID, folderID, name)
	if errors.Is(err, store.ErrFolderExists) {
		return ValidationError{err.Error()}
	}
	return f.changed(u, err)
}

func (f *Feeds) DeleteFolder(ctx context.Context, u *store.User, folderID int64) error {
	return f.changed(u, f.store.DeleteFolder(ctx, u.ID, folderID))
}

// --- Sidebar ---

// FolderGroup is a folder with its subscriptions; ID 0 holds the
// subscriptions without a folder.
type FolderGroup struct {
	Folder        *store.Folder
	Subscriptions []*store.Subscription
	Unread        int
}

type Overview struct {
	Groups  []FolderGroup // folders first (by position), then unfiled
	Unfiled []*store.Subscription
	Counts  store.Counts
	Total   int // number of subscriptions
}

// Overview returns the user's folders, subscriptions and unread counts.
func (f *Feeds) Overview(ctx context.Context, u *store.User) (*Overview, error) {
	folders, err := f.store.ListFolders(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	subs, err := f.store.ListSubscriptions(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	counts, err := f.store.EntryCounts(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	sort.Slice(subs, func(i, j int) bool {
		return strings.ToLower(subs[i].DisplayTitle()) < strings.ToLower(subs[j].DisplayTitle())
	})
	byFolder := map[int64]*FolderGroup{}
	o := &Overview{Counts: counts, Total: len(subs)}
	for _, fo := range folders {
		o.Groups = append(o.Groups, FolderGroup{Folder: fo})
	}
	for i := range o.Groups {
		byFolder[o.Groups[i].Folder.ID] = &o.Groups[i]
	}
	for _, s := range subs {
		if g, ok := byFolder[s.FolderID]; ok {
			g.Subscriptions = append(g.Subscriptions, s)
			g.Unread += s.Unread
		} else {
			o.Unfiled = append(o.Unfiled, s)
		}
	}
	return o, nil
}

// --- Entries ---

func (f *Feeds) Entries(ctx context.Context, u *store.User, filter store.EntryFilter) ([]*store.Entry, error) {
	return f.store.ListEntries(ctx, u.ID, filter)
}

// Open returns an entry with its content and marks it read.
// Entry returns one entry with its content, leaving its read state alone.
// EntryStates returns the read/starred flags of the user's entries among itemIDs.
func (f *Feeds) EntryStates(ctx context.Context, u *store.User, itemIDs []int64) (map[int64]store.EntryState, error) {
	return f.store.EntryStates(ctx, u.ID, itemIDs)
}

// CountEntries counts the user's entries matching filter.
func (f *Feeds) CountEntries(ctx context.Context, u *store.User, filter store.EntryFilter) (int, error) {
	return f.store.CountEntries(ctx, u.ID, filter)
}

func (f *Feeds) Entry(ctx context.Context, u *store.User, itemID int64) (*store.Entry, error) {
	return f.store.GetEntry(ctx, u.ID, itemID)
}

func (f *Feeds) Open(ctx context.Context, u *store.User, itemID int64) (*store.Entry, error) {
	e, err := f.store.GetEntry(ctx, u.ID, itemID)
	if err != nil {
		return nil, err
	}
	if !e.Read() {
		if err := f.store.SetRead(ctx, u.ID, []int64{itemID}, true); err != nil {
			return nil, err
		}
		e.ReadAt = time.Now()
		_ = f.changed(u, nil)
		f.read(u)
	}
	return e, nil
}

func (f *Feeds) SetRead(ctx context.Context, u *store.User, itemIDs []int64, read bool) error {
	err := f.changed(u, f.store.SetRead(ctx, u.ID, itemIDs, read))
	if err == nil && read {
		f.read(u)
	}
	return err
}

func (f *Feeds) SetStarred(ctx context.Context, u *store.User, itemID int64, starred bool) error {
	return f.changed(u, f.store.SetStarred(ctx, u.ID, itemID, starred))
}

// MarkAllRead marks entries matching filter, fetched up to upTo, as read.
func (f *Feeds) MarkAllRead(ctx context.Context, u *store.User, filter store.EntryFilter, upTo time.Time) (int64, error) {
	filter.MaxFetchedAt = upTo
	filter.BeforePublished, filter.BeforeID = time.Time{}, 0
	n, err := f.store.MarkAllRead(ctx, u.ID, filter)
	if n > 0 {
		_ = f.changed(u, err)
		if err == nil {
			f.read(u)
		}
	}
	return n, err
}

// --- OPML ---

type opmlDoc struct {
	XMLName xml.Name      `xml:"opml"`
	Version string        `xml:"version,attr"`
	Title   string        `xml:"head>title"`
	Body    []opmlOutline `xml:"body>outline"`
}

type opmlOutline struct {
	Text     string        `xml:"text,attr"`
	Title    string        `xml:"title,attr,omitempty"`
	Type     string        `xml:"type,attr,omitempty"`
	XMLURL   string        `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string        `xml:"htmlUrl,attr,omitempty"`
	Outlines []opmlOutline `xml:"outline"`
}

func (o opmlOutline) name() string {
	if strings.TrimSpace(o.Title) != "" {
		return strings.TrimSpace(o.Title)
	}
	return strings.TrimSpace(o.Text)
}

type ImportResult struct {
	Added, Skipped, Failed int
}

const maxImportFeeds = 2000

// ImportOPML subscribes the user to the feeds in an OPML file. Top-level
// outlines without a feed URL become folders; deeper nesting is flattened
// into them. New feeds are fetched by the scheduler shortly after.
func (f *Feeds) ImportOPML(ctx context.Context, u *store.User, r io.Reader) (ImportResult, error) {
	defer func() { _ = f.changed(u, nil) }()
	var doc opmlDoc
	dec := xml.NewDecoder(io.LimitReader(r, 5<<20))
	dec.Strict = false
	if err := dec.Decode(&doc); err != nil {
		return ImportResult{}, ValidationError{"this is not a valid OPML file"}
	}
	type pending struct{ url, title, folder string }
	var feeds []pending
	var collect func(outlines []opmlOutline, folder string)
	collect = func(outlines []opmlOutline, folder string) {
		for _, o := range outlines {
			switch {
			case o.XMLURL != "":
				feeds = append(feeds, pending{url: o.XMLURL, title: o.name(), folder: folder})
			case folder == "":
				collect(o.Outlines, o.name())
			default:
				collect(o.Outlines, folder)
			}
		}
	}
	collect(doc.Body, "")
	if len(feeds) > maxImportFeeds {
		return ImportResult{}, ValidationError{fmt.Sprintf("the file has more than %d feeds", maxImportFeeds)}
	}

	var res ImportResult
	folderIDs := map[string]int64{}
	for _, p := range feeds {
		feedURL, err := fetcher.NormalizeURL(p.url)
		if err != nil {
			res.Failed++
			continue
		}
		var folderID int64
		if p.folder != "" {
			id, ok := folderIDs[p.folder]
			if !ok {
				name, err := cleanFolderName(p.folder)
				if err != nil {
					name = "Imported"
				}
				fo, err := f.store.CreateFolder(ctx, u.ID, name)
				if errors.Is(err, store.ErrFolderExists) {
					fo, err = f.store.GetFolderByName(ctx, u.ID, name)
				}
				if err != nil {
					return res, err
				}
				id = fo.ID
				folderIDs[p.folder] = id
			}
			folderID = id
		}
		feed, _, err := f.store.GetOrCreateFeed(ctx, feedURL)
		if err != nil {
			return res, err
		}
		title := ""
		if p.title != "" && p.title != feed.Title {
			title = p.title
		}
		err = f.store.Subscribe(ctx, &store.Subscription{UserID: u.ID, FeedID: feed.ID, FolderID: folderID, Title: title, PushEnabled: true})
		switch {
		case errors.Is(err, store.ErrAlreadySubscribed):
			res.Skipped++
		case err != nil:
			return res, err
		default:
			res.Added++
		}
	}
	f.log.Info().Int64("user_id", u.ID).Int("added", res.Added).Int("skipped", res.Skipped).Int("failed", res.Failed).Msg("OPML imported")
	return res, nil
}

// ExportOPML writes the user's subscriptions as OPML 2.0.
func (f *Feeds) ExportOPML(ctx context.Context, u *store.User, w io.Writer) error {
	o, err := f.Overview(ctx, u)
	if err != nil {
		return err
	}
	outline := func(s *store.Subscription) opmlOutline {
		return opmlOutline{Text: s.DisplayTitle(), Title: s.DisplayTitle(), Type: "rss", XMLURL: s.Feed.URL, HTMLURL: s.Feed.SiteURL}
	}
	doc := opmlDoc{Version: "2.0", Title: "Vigilum subscriptions of " + u.Name()}
	for _, g := range o.Groups {
		fo := opmlOutline{Text: g.Folder.Name, Title: g.Folder.Name}
		for _, s := range g.Subscriptions {
			fo.Outlines = append(fo.Outlines, outline(s))
		}
		doc.Body = append(doc.Body, fo)
	}
	for _, s := range o.Unfiled {
		doc.Body = append(doc.Body, outline(s))
	}
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	return enc.Encode(doc)
}
