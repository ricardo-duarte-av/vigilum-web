package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// fakeDiscoverer returns its candidates and stores items on FetchNow.
type fakeDiscoverer struct {
	st         *store.Store
	candidates map[string][]fetcher.Candidate
	fetched    []string
}

func (d *fakeDiscoverer) Discover(_ context.Context, raw string) ([]fetcher.Candidate, error) {
	if c, ok := d.candidates[raw]; ok {
		return c, nil
	}
	return []fetcher.Candidate{{URL: raw}}, nil
}

func (d *fakeDiscoverer) FetchNow(ctx context.Context, feed *store.Feed) error {
	d.fetched = append(d.fetched, feed.URL)
	addItems(d.st, feed.ID, 3, time.Now())
	return d.st.RecordFetch(ctx, store.FetchResult{FeedID: feed.ID, FetchedAt: time.Now(), NextFetchAt: time.Now().Add(time.Hour), Success: true, Title: "Feed " + feed.URL})
}

func addItems(st *store.Store, feedID int64, n int, fetched time.Time) {
	var items []*store.Item
	for i := range n {
		guid := fmt.Sprintf("%d-%d-%d", feedID, fetched.UnixNano(), i)
		h := sha256.Sum256([]byte(guid))
		items = append(items, &store.Item{GUID: guid, Title: "Item " + guid, Enclosures: "[]",
			PublishedAt: fetched.Add(-time.Duration(i) * time.Minute), FetchedAt: fetched, ContentHash: h[:]})
	}
	if _, err := st.StoreItems(context.Background(), feedID, items); err != nil {
		panic(err)
	}
}

func newTestFeeds(t *testing.T) (*Feeds, *Accounts, *fakeDiscoverer) {
	a := newTestAccounts(t, nil)
	d := &fakeDiscoverer{st: a.store, candidates: map[string][]fetcher.Candidate{}}
	return NewFeeds(a.store, d, zerolog.Nop()), a, d
}

func TestSubscribeAndRead(t *testing.T) {
	ctx := context.Background()
	f, a, d := newTestFeeds(t)
	u := setupAdmin(t, a)

	sub, choices, err := f.Subscribe(ctx, u, "https://a.example/feed", 0)
	if err != nil || choices != nil || sub == nil || sub.Feed.Title != "Feed https://a.example/feed" {
		t.Fatalf("subscribe: %+v %v %v", sub, choices, err)
	}
	if len(d.fetched) != 1 {
		t.Fatal("new feed should be fetched at once")
	}
	if _, _, err := f.Subscribe(ctx, u, "https://a.example/feed", 0); err == nil || !strings.Contains(err.Error(), "already subscribed") {
		t.Fatalf("double subscribe: %v", err)
	}

	d.candidates["https://b.example"] = []fetcher.Candidate{{URL: "https://b.example/posts"}, {URL: "https://b.example/news"}}
	sub, choices, err = f.Subscribe(ctx, u, "https://b.example", 0)
	if err != nil || sub != nil || len(choices) != 2 {
		t.Fatalf("choices: %v %v %v", sub, choices, err)
	}

	o, err := f.Overview(ctx, u)
	if err != nil || o.Counts.Unread != 3 || len(o.Unfiled) != 1 || o.Unfiled[0].Unread != 3 {
		t.Fatalf("overview: %+v %v", o, err)
	}
	entries, _ := f.Entries(ctx, u, store.EntryFilter{UnreadOnly: true})
	e, err := f.Open(ctx, u, entries[0].ID)
	if err != nil || !e.Read() {
		t.Fatalf("open: %v", err)
	}
	if err := f.SetStarred(ctx, u, entries[1].ID, true); err != nil {
		t.Fatal(err)
	}

	// Mark all read only touches items fetched up to the given time.
	cutoff := time.Now()
	addItems(f.store, sub0(t, f, u).FeedID, 2, cutoff.Add(time.Second))
	n, err := f.MarkAllRead(ctx, u, store.EntryFilter{}, cutoff)
	if err != nil || n != 2 {
		t.Fatalf("mark all read: n=%d err=%v", n, err)
	}
	if c, _ := f.store.EntryCounts(ctx, u.ID); c.Unread != 2 || c.Starred != 1 {
		t.Fatalf("counts after mark-all: %+v", c)
	}

	// Unsubscribing keeps starred entries.
	if err := f.Unsubscribe(ctx, u, sub0(t, f, u).ID); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.store.EntryCounts(ctx, u.ID); c.Unread != 0 || c.Starred != 1 {
		t.Fatalf("counts after unsubscribe: %+v", c)
	}
}

func sub0(t *testing.T, f *Feeds, u *store.User) *store.Subscription {
	t.Helper()
	subs, err := f.store.ListSubscriptions(context.Background(), u.ID)
	if err != nil || len(subs) == 0 {
		t.Fatalf("no subscriptions: %v", err)
	}
	return subs[0]
}

func TestFoldersBelongToTheirUser(t *testing.T) {
	ctx := context.Background()
	f, a, _ := newTestFeeds(t)
	u := setupAdmin(t, a)
	other := &store.User{Email: "other@example.org"}
	if err := a.store.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	theirs, err := f.CreateFolder(ctx, other, "Theirs")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Subscribe(ctx, u, "https://a.example/feed", theirs.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("subscribing into someone else's folder: %v", err)
	}
	if err := f.RenameFolder(ctx, u, theirs.ID, "Mine now"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("renaming someone else's folder: %v", err)
	}
	if _, err := f.CreateFolder(ctx, other, "Theirs"); err == nil {
		t.Fatal("duplicate folder name accepted")
	}
}

func TestOPMLRoundTrip(t *testing.T) {
	ctx := context.Background()
	f, a, _ := newTestFeeds(t)
	u := setupAdmin(t, a)
	in := `<?xml version="1.0"?><opml version="2.0"><head><title>x</title></head><body>
		<outline text="Tech">
			<outline text="Site A" type="rss" xmlUrl="https://a.example/feed"/>
			<outline text="Nested"><outline text="Site B" xmlUrl="b.example/rss"/></outline>
		</outline>
		<outline text="Loose" xmlUrl="https://c.example/atom.xml"/>
		<outline text="Broken" xmlUrl="ftp://nope"/>
	</body></opml>`
	res, err := f.ImportOPML(ctx, u, strings.NewReader(in))
	if err != nil || res.Added != 3 || res.Failed != 1 {
		t.Fatalf("import: %+v %v", res, err)
	}
	res, _ = f.ImportOPML(ctx, u, strings.NewReader(in))
	if res.Skipped != 3 || res.Added != 0 {
		t.Fatalf("re-import: %+v", res)
	}
	o, _ := f.Overview(ctx, u)
	if len(o.Groups) != 1 || o.Groups[0].Folder.Name != "Tech" || len(o.Groups[0].Subscriptions) != 2 || len(o.Unfiled) != 1 {
		t.Fatalf("structure: %+v", o)
	}
	var out bytes.Buffer
	if err := f.ExportOPML(ctx, u, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<outline text="Tech"`, `xmlUrl="https://b.example/rss"`, `xmlUrl="https://c.example/atom.xml"`, `title="Site A"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("export lacks %s:\n%s", want, out.String())
		}
	}
	if _, err := f.ImportOPML(ctx, u, strings.NewReader("not xml")); err == nil {
		t.Fatal("garbage accepted")
	}
}
