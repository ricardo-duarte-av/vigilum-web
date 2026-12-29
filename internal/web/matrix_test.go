package web

import (
	"context"
	"crypto/sha256"
	"net/url"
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
