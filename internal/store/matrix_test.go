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
			if _, err := s.StoreItems(ctx, feed.ID, []*Item{{GUID: "g1", Title: "One", PublishedAt: now, FetchedAt: now, ContentHash: []byte("c")}}); err != nil {
				t.Fatal(err)
			}
			item, err := s.itemByGUID(ctx, feed.ID, "g1")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.AddMatrixPost(ctx, "!r:x", "$e1", item); err != nil {
				t.Fatal(err)
			}
			if err := s.AddMatrixPost(ctx, "!r:x", "$e1", item); err != nil {
				t.Fatalf("recording twice: %v", err)
			}
			if got, err := s.MatrixPostItem(ctx, "!r:x", "$e1"); err != nil || got != item {
				t.Fatalf("post item: %d %v", got, err)
			}
			if _, err := s.MatrixPostItem(ctx, "!other:x", "$e1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("post in another room: %v", err)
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
