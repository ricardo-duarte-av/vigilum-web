package web

import (
	"context"
	"crypto/sha256"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func TestMatrixLink(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	ctx := context.Background()
	newCode := func(code string) {
		sum := sha256.Sum256([]byte(code))
		if err := env.store.CreateMatrixLinkCode(ctx, &store.MatrixLinkCode{
			CodeHash: sum[:], MatrixUser: "@me:example.org", RoomID: "!dm:example.org", ExpiresAt: time.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	newCode("abc")

	// Signed out: the link sends you to sign in first, and back.
	r, _ := env.do(env.client(false), "GET", "/link/matrix?code=abc", nil)
	if r.StatusCode != 303 || !strings.HasPrefix(r.Header.Get("Location"), "/login?next=") {
		t.Fatalf("signed out: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	// The confirmation page names the Matrix account and the Vigilum one.
	r, body := env.do(c, "GET", "/link/matrix?code=abc", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "@me:example.org") || !strings.Contains(body, "admin@example.org") {
		t.Fatalf("confirmation page: %s", body)
	}
	// Cancel links nothing and keeps the code.
	r, _ = env.do(c, "POST", "/link/matrix", url.Values{"code": {"abc"}, "decision": {"cancel"}})
	expect(t, r, 200)
	if _, err := env.store.MatrixLinkedUser(ctx, "@me:example.org"); err == nil {
		t.Fatal("cancel linked the account")
	}
	// Link: the account is linked and the room becomes the user's.
	r, body = env.do(c, "POST", "/link/matrix", url.Values{"code": {"abc"}, "decision": {"link"}})
	expect(t, r, 200)
	if !strings.Contains(body, "is now linked") {
		t.Fatalf("link result: %s", body)
	}
	uid, err := env.store.MatrixLinkedUser(ctx, "@me:example.org")
	if err != nil {
		t.Fatal(err)
	}
	if links, _ := env.store.MatrixLinks(ctx, uid); len(links) != 1 {
		t.Fatalf("links: %v", links)
	}
	if room, err := env.store.MatrixRoom(ctx, "!dm:example.org"); err != nil || room.UserID != uid || room.MatrixUser != "@me:example.org" {
		t.Fatalf("room: %+v %v", room, err)
	}
	// The code was single use; unknown codes say so too.
	for _, code := range []string{"abc", "nope"} {
		r, body = env.do(c, "GET", "/link/matrix?code="+code, nil)
		expect(t, r, 404)
		if !strings.Contains(body, "expired") {
			t.Fatalf("used code %q: %s", code, body)
		}
	}
	r, _ = env.do(c, "POST", "/link/matrix", url.Values{"code": {"abc"}, "decision": {"link"}})
	expect(t, r, 404)
}

func TestAccountMatrix(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	ctx := context.Background()
	me, err := env.store.GetUserByEmail(ctx, "admin@example.org")
	if err != nil {
		t.Fatal(err)
	}
	feed, _, err := env.store.GetOrCreateFeed(ctx, "https://example.org/feed")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.Subscribe(ctx, &store.Subscription{UserID: me.ID, FeedID: feed.ID, Title: "Orbital Weekly"}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkMatrix(ctx, "@me:example.org", me.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetMatrixRoom(ctx, "!dm:example.org", me.ID, "@me:example.org"); err != nil {
		t.Fatal(err)
	}

	r, body := env.do(c, "GET", "/account/matrix", nil)
	expect(t, r, 200)
	for _, want := range []string{"@me:example.org", "!dm:example.org", "Orbital Weekly"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	r, _ = env.do(c, "GET", "/account", nil)
	expect(t, r, 200)

	// Settings: only the feed, muted too, quiet, digest always.
	fid := strconv.FormatInt(feed.ID, 10)
	r, _ = env.do(c, "POST", "/account/matrix/room", url.Values{
		"room": {"!dm:example.org"}, "action": {"save"}, "quiet": {"1"}, "digest_mode": {"always"},
		"sources": {"only"}, "feed": {fid, "999"}, "mute": {fid},
	})
	expect(t, r, 303)
	room, _ := env.store.MatrixRoom(ctx, "!dm:example.org")
	if !room.Quiet || room.Paused || room.Reactions || room.DigestOver != 0 {
		t.Errorf("settings: %+v", room)
	}
	if feeds, folders, _ := env.store.MatrixRoomSources(ctx, "!dm:example.org"); len(feeds) != 1 || feeds[0] != feed.ID || len(folders) != 0 {
		t.Errorf("sources (feed 999 isn't mine): %v %v", feeds, folders)
	}
	if mutes, _ := env.store.MatrixMutes(ctx, "!dm:example.org"); len(mutes) != 1 {
		t.Errorf("mutes: %v", mutes)
	}
	// Back to all, digest after 20, nothing muted.
	r, _ = env.do(c, "POST", "/account/matrix/room", url.Values{
		"room": {"!dm:example.org"}, "action": {"save"}, "digest_mode": {"over"}, "digest_over": {"20"}, "sources": {"all"}, "feed": {fid},
	})
	expect(t, r, 303)
	room, _ = env.store.MatrixRoom(ctx, "!dm:example.org")
	feeds, _, _ := env.store.MatrixRoomSources(ctx, "!dm:example.org")
	mutes, _ := env.store.MatrixMutes(ctx, "!dm:example.org")
	if room.DigestOver != 20 || room.Quiet || len(feeds) != 0 || len(mutes) != 0 {
		t.Errorf("second save: %+v %v %v", room, feeds, mutes)
	}

	// Someone else's room or account: not found.
	other := &store.User{Email: "other@example.org"}
	if err := env.store.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	_ = env.store.LinkMatrix(ctx, "@other:example.org", other.ID)
	_ = env.store.SetMatrixRoom(ctx, "!theirs:example.org", other.ID, "@other:example.org")
	r, _ = env.do(c, "POST", "/account/matrix/room", url.Values{"room": {"!theirs:example.org"}, "action": {"remove"}})
	expect(t, r, 404)
	r, _ = env.do(c, "POST", "/account/matrix/unlink", url.Values{"matrix_user": {"@other:example.org"}})
	expect(t, r, 404)
	if _, err := env.store.MatrixRoom(ctx, "!theirs:example.org"); err != nil {
		t.Fatal("their room was removed")
	}

	// Remove my room, then unlink.
	r, _ = env.do(c, "POST", "/account/matrix/room", url.Values{"room": {"!dm:example.org"}, "action": {"remove"}})
	expect(t, r, 303)
	if _, err := env.store.MatrixRoom(ctx, "!dm:example.org"); err == nil {
		t.Fatal("room not removed")
	}
	r, _ = env.do(c, "POST", "/account/matrix/unlink", url.Values{"matrix_user": {"@me:example.org"}})
	expect(t, r, 303)
	if links, _ := env.store.MatrixLinks(ctx, me.ID); len(links) != 0 {
		t.Fatalf("still linked: %v", links)
	}

	// Admin › Matrix shows the bot's state and the recovery key.
	_ = env.store.SetSetting(ctx, "matrix_recovery_key", "EsTx abcd")
	r, body = env.do(c, "GET", "/admin/matrix", nil)
	expect(t, r, 200)
	if !strings.Contains(body, "Not running") || !strings.Contains(body, "EsTx abcd") {
		t.Errorf("admin page: %s", body)
	}
}
