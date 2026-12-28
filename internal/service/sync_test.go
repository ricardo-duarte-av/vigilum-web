package service

import (
	"context"
	"testing"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func TestSync(t *testing.T) {
	ctx := context.Background()
	f, a, _ := newTestFeeds(t)
	u := setupAdmin(t, a)
	folder, err := f.CreateFolder(ctx, u, "Tech")
	if err != nil {
		t.Fatal(err)
	}
	subA, _, err := f.Subscribe(ctx, u, "https://a.example/feed", folder.ID) // 3 items
	if err != nil {
		t.Fatal(err)
	}
	subB, _, err := f.Subscribe(ctx, u, "https://b.example/feed", 0) // 3 items
	if err != nil {
		t.Fatal(err)
	}

	// First sync, paged two at a time.
	var all []*store.Entry
	res, err := f.Sync(ctx, u, "", 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Full || !res.More || len(res.Folders) != 1 || len(res.Subscriptions) != 2 || res.Counts.Unread != 6 {
		t.Fatalf("first page: full=%v more=%v folders=%d subs=%d counts=%+v", res.Full, res.More, len(res.Folders), len(res.Subscriptions), res.Counts)
	}
	all = append(all, res.Entries...)
	for res.More {
		if res, err = f.Sync(ctx, u, res.Cursor, 2, true); err != nil {
			t.Fatal(err)
		}
		if res.Full {
			t.Fatal("later pages are not full")
		}
		all = append(all, res.Entries...)
	}
	if len(all) != 6 || all[0].Content == "" && all[0].Summary == "" && all[0].Title == "" {
		t.Fatalf("entries: %d", len(all))
	}
	cursor := res.Cursor

	// Nothing changed: only the lag window may repeat entries.
	time.Sleep(5 * time.Millisecond)
	res, err = f.Sync(ctx, u, cursor, 100, false)
	if err != nil || res.Full {
		t.Fatalf("incremental: %v full=%v", err, res.Full)
	}

	// Changes: read one, star one, rename the folder, unsubscribe B.
	if err := f.SetRead(ctx, u, []int64{all[0].ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := f.SetStarred(ctx, u, all[1].ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameFolder(ctx, u, folder.ID, "Gadgets"); err != nil {
		t.Fatal(err)
	}
	if err := f.Unsubscribe(ctx, u, subB.ID); err != nil {
		t.Fatal(err)
	}
	res, err = f.Sync(ctx, u, cursor, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[int64]*store.Entry{}
	for _, e := range res.Entries {
		changed[e.ID] = e
		if e.Content != "" {
			t.Error("content sent although not asked for")
		}
	}
	if e := changed[all[0].ID]; e == nil || !e.Read() {
		t.Error("read change missing")
	}
	if e := changed[all[1].ID]; e == nil || !e.Starred() {
		t.Error("star change missing")
	}
	if len(res.Folders) != 1 || res.Folders[0].Name != "Gadgets" {
		t.Errorf("folders: %+v", res.Folders)
	}
	foundDeletion := false
	for _, d := range res.Deleted {
		if d.Kind == store.DeletedSubscription && d.RefID == subB.ID {
			foundDeletion = true
		}
	}
	if !foundDeletion {
		t.Errorf("deletions: %+v", res.Deleted)
	}
	for _, s := range res.Subscriptions {
		if s.ID == subB.ID {
			t.Error("deleted subscription listed")
		}
	}
	_ = subA

	// A cursor the server does not understand forces a full sync.
	if res, err = f.Sync(ctx, u, "garbage", 10, false); err != nil || !res.Full {
		t.Fatalf("bad cursor: %v full=%v", err, res.Full)
	}
}
