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
			if err := s.UnlinkMatrix(ctx, "@a:x"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.MatrixRoom(ctx, "!r:x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("room after unlink: %v", err)
			}
		})
	}
}
