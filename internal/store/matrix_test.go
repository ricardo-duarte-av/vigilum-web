package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestMatrixLinksAndRooms(t *testing.T) {
	for name, cfg := range testConfigs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(cfg, zerolog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if name == "postgres" {
				resetPostgres(t, s)
			}
			if err := s.Upgrade(ctx); err != nil {
				t.Fatal(err)
			}
			alice, bob := &User{Email: "alice@example.org"}, &User{Email: "bob@example.org"}
			for _, u := range []*User{alice, bob} {
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()

			// Codes: peek keeps them, take uses them once, expired ones are gone.
			code := &MatrixLinkCode{CodeHash: []byte("h1"), MatrixUser: "@a:x", RoomID: "!r:x", ExpiresAt: now.Add(time.Minute)}
			if err := s.CreateMatrixLinkCode(ctx, code); err != nil {
				t.Fatal(err)
			}
			if c, err := s.MatrixLinkCode(ctx, []byte("h1"), now); err != nil || c.MatrixUser != "@a:x" || c.RoomID != "!r:x" {
				t.Fatalf("peek: %+v %v", c, err)
			}
			if _, err := s.TakeMatrixLinkCode(ctx, []byte("h1"), now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.TakeMatrixLinkCode(ctx, []byte("h1"), now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second take: %v", err)
			}
			old := &MatrixLinkCode{CodeHash: []byte("h2"), MatrixUser: "@a:x", RoomID: "!r:x", ExpiresAt: now.Add(-time.Second)}
			if err := s.CreateMatrixLinkCode(ctx, old); err != nil {
				t.Fatal(err)
			}
			if _, err := s.TakeMatrixLinkCode(ctx, []byte("h2"), now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expired: %v", err)
			}

			// Links and rooms.
			if _, err := s.MatrixLinkedUser(ctx, "@a:x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unlinked: %v", err)
			}
			if err := s.LinkMatrix(ctx, "@a:x", alice.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.LinkMatrix(ctx, "@a:x", alice.ID); err != nil {
				t.Fatalf("linking again: %v", err)
			}
			if err := s.SetMatrixRoom(ctx, "!r:x", alice.ID, "@a:x"); err != nil {
				t.Fatal(err)
			}
			if r, err := s.MatrixRoom(ctx, "!r:x"); err != nil || r.UserID != alice.ID || r.MatrixUser != "@a:x" || r.Paused {
				t.Fatalf("room: %+v %v", r, err)
			}
			if rooms, err := s.MatrixRooms(ctx, alice.ID); err != nil || len(rooms) != 1 {
				t.Fatalf("rooms: %v %v", rooms, err)
			}
			// Linking the Matrix account to another Vigilum user drops the
			// rooms it had for the first one.
			if err := s.LinkMatrix(ctx, "@a:x", bob.ID); err != nil {
				t.Fatal(err)
			}
			if id, _ := s.MatrixLinkedUser(ctx, "@a:x"); id != bob.ID {
				t.Fatalf("relinked to %d", id)
			}
			if _, err := s.MatrixRoom(ctx, "!r:x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("room after relink: %v", err)
			}
			if err := s.SetMatrixRoom(ctx, "!r:x", bob.ID, "@a:x"); err != nil {
				t.Fatal(err)
			}
			if links, _ := s.MatrixLinks(ctx, bob.ID); len(links) != 1 || links[0] != "@a:x" {
				t.Fatalf("links: %v", links)
			}

			// Posts: a message maps to its item, only in its own room.
			feed, _, err := s.GetOrCreateFeed(ctx, "https://example.org/feed")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.StoreItems(ctx, feed.ID, []*Item{{GUID: "g1", Title: "One", Content: "<p>Body</p>", PublishedAt: now, FetchedAt: now, ContentHash: []byte("c")}}); err != nil {
				t.Fatal(err)
			}
			item, err := s.itemByGUID(ctx, feed.ID, "g1")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.AddMatrixPost(ctx, "!r:x", "$e1", item, `{"body":"One"}`); err != nil {
				t.Fatal(err)
			}
			if err := s.AddMatrixPost(ctx, "!r:x", "$e1", item, `{"body":"One"}`); err != nil {
				t.Fatalf("recording twice: %v", err)
			}
			if got, err := s.MatrixPostItem(ctx, "!r:x", "$e1"); err != nil || got != item {
				t.Fatalf("post item: %d %v", got, err)
			}
			if _, err := s.MatrixPostItem(ctx, "!other:x", "$e1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("post in another room: %v", err)
			}

			// Room settings, sources and mutes.
			r, _ := s.MatrixRoom(ctx, "!r:x")
			if r.DigestOver != DefaultDigestOver || r.Quiet || r.Reactions {
				t.Fatalf("defaults: %+v", r)
			}
			r.Paused, r.DigestOver, r.Quiet, r.Reactions = true, DigestNever, true, true
			if err := s.UpdateMatrixRoom(ctx, r); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.MatrixRoom(ctx, "!r:x"); !got.Paused || got.DigestOver != DigestNever || !got.Quiet || !got.Reactions {
				t.Fatalf("updated: %+v", got)
			}
			folder, err := s.CreateFolder(ctx, bob.ID, "Tech")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetMatrixRoomSources(ctx, "!r:x", []int64{feed.ID}, []int64{folder.ID}); err != nil {
				t.Fatal(err)
			}
			if feeds, folders, err := s.MatrixRoomSources(ctx, "!r:x"); err != nil || len(feeds) != 1 || len(folders) != 1 {
				t.Fatalf("sources: %v %v %v", feeds, folders, err)
			}
			if err := s.SetMatrixRoomSources(ctx, "!r:x", nil, nil); err != nil {
				t.Fatal(err)
			}
			if feeds, folders, _ := s.MatrixRoomSources(ctx, "!r:x"); len(feeds)+len(folders) != 0 {
				t.Fatalf("sources after all: %v %v", feeds, folders)
			}
			if changed, err := s.SetMatrixMute(ctx, "!r:x", feed.ID, true); err != nil || !changed {
				t.Fatalf("mute: %v %v", changed, err)
			}
			if changed, _ := s.SetMatrixMute(ctx, "!r:x", feed.ID, true); changed {
				t.Fatal("muting twice changed something")
			}
			if mutes, _ := s.MatrixMutes(ctx, "!r:x"); len(mutes) != 1 || mutes[0] != feed.ID {
				t.Fatalf("mutes: %v", mutes)
			}
			if changed, _ := s.SetMatrixMute(ctx, "!r:x", feed.ID, false); !changed {
				t.Fatal("unmute changed nothing")
			}

			// Matrix gets new unread entries with content, whatever Notify says.
			sub := &Subscription{UserID: bob.ID, FeedID: feed.ID, PushEnabled: false}
			if err := s.Subscribe(ctx, sub); err != nil {
				t.Fatal(err)
			}
			if got, err := s.MatrixEntries(ctx, bob.ID, []int64{item}); err != nil || len(got) != 1 || got[0].Content != "<p>Body</p>" {
				t.Fatalf("matrix entries: %v %v", got, err)
			}
			if got, _ := s.PushableEntries(ctx, bob.ID, []int64{item}); len(got) != 0 {
				t.Fatalf("push entries with Notify off: %v", got)
			}

			// Read it: the post shows "unread", so it's stale until recorded.
			if stale, err := s.StaleMatrixPosts(ctx, bob.ID, 10); err != nil || len(stale) != 0 {
				t.Fatalf("stale before reading: %v %v", stale, err)
			}
			if err := s.SetRead(ctx, bob.ID, []int64{item}, true); err != nil {
				t.Fatal(err)
			}
			stale, err := s.StaleMatrixPosts(ctx, bob.ID, 10)
			if err != nil || len(stale) != 1 || !stale[0].Read || stale[0].Starred || stale[0].Content != `{"body":"One"}` {
				t.Fatalf("stale after reading: %+v %v", stale, err)
			}
			if err := s.SetMatrixPostShown(ctx, "$e1", true, false); err != nil {
				t.Fatal(err)
			}
			if stale, _ := s.StaleMatrixPosts(ctx, bob.ID, 10); len(stale) != 0 {
				t.Fatalf("stale after recording: %v", stale)
			}
			if err := s.UnlinkMatrix(ctx, "@a:x"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.MatrixRoom(ctx, "!r:x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("room after unlink: %v", err)
			}
			if _, err := s.MatrixPostItem(ctx, "!r:x", "$e1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("post after unlink: %v", err)
			}
		})
	}
}

func (s *Store) itemByGUID(ctx context.Context, feedID int64, guid string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, "SELECT id FROM items WHERE feed_id=$1 AND guid=$2", feedID, guid).Scan(&id)
	return id, err
}
