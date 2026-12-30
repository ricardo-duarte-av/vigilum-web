package matrix

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	linkCodeTTL = 10 * time.Minute
	// One !login answer per Matrix user per this long.
	loginEvery = 30 * time.Second
)

// ErrLinkCode means a link code is unknown, used or expired.
var ErrLinkCode = errors.New("this link has expired or was already used")

// loginLimiter spaces out the links one Matrix user can ask for.
type loginLimiter struct {
	mu   sync.Mutex
	last map[id.UserID]time.Time
}

func (l *loginLimiter) allow(user id.UserID, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[user]; ok && now.Sub(t) < loginEvery {
		return false
	}
	for u, t := range l.last {
		if now.Sub(t) >= loginEvery {
			delete(l.last, u)
		}
	}
	l.last[user] = now
	return true
}

func hashCode(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}

// cmdLogin links the sender's Matrix account (only in a room with just the
// two of us, so nobody else can grab the link) or, once linked, makes the
// room their RSS room.
func (b *Bot) cmdLogin(ce *commands.Event[*Bot]) {
	ctx, sender, room := ce.Ctx, ce.Sender, ce.RoomID
	userID, err := b.st.MatrixLinkedUser(ctx, sender.String())
	if err == nil {
		b.makeRSSRoom(ctx, room, userID, sender)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		b.fail(ce, err)
		return
	}
	members, err := b.cli.JoinedMembers(ctx, room)
	if err != nil {
		b.fail(ce, err)
		return
	}
	if len(members.Joined) != 2 {
		ce.Respond("For your safety I only send sign-in links in a direct chat with just you and me: "+
			"start one with me and send `!login` there. Once linked, `!login` in any room makes it receive your articles.",
			commands.ReplyOpts{AllowMarkdown: true, Reply: true})
		return
	}
	if !b.logins.allow(sender, time.Now()) {
		ce.Respond("I just sent you a link: use that one, or ask again in a minute.", commands.ReplyOpts{Reply: true})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		b.fail(ce, err)
		return
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	err = b.st.CreateMatrixLinkCode(ctx, &store.MatrixLinkCode{
		CodeHash: hashCode(code), MatrixUser: sender.String(), RoomID: room.String(), ExpiresAt: time.Now().Add(linkCodeTTL),
	})
	if err != nil {
		b.fail(ce, err)
		return
	}
	link := strings.TrimRight(b.publicURL, "/") + "/link/matrix?code=" + code
	ce.Respond(fmt.Sprintf("Open this link within %d minutes, sign in to Vigilum and confirm: it links **%s** to your account.\n\n%s\n\nDon't share it: whoever opens it first decides which account you're linked to.",
		int(linkCodeTTL.Minutes()), sender, link), commands.ReplyOpts{AllowMarkdown: true, Reply: true})
}

// PendingLink returns the Matrix account a link code is for, for the
// confirmation page; the code stays valid.
func (b *Bot) PendingLink(ctx context.Context, code string) (string, error) {
	c, err := b.st.MatrixLinkCode(ctx, hashCode(code), time.Now())
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrLinkCode
	} else if err != nil {
		return "", err
	}
	return c.MatrixUser, nil
}

// CompleteLink uses a link code: the Matrix account is linked to the Vigilum
// user and the room the code came from becomes their RSS room.
func (b *Bot) CompleteLink(ctx context.Context, userID int64, code string) (string, error) {
	c, err := b.st.TakeMatrixLinkCode(ctx, hashCode(code), time.Now())
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrLinkCode
	} else if err != nil {
		return "", err
	}
	if err := b.st.LinkMatrix(ctx, c.MatrixUser, userID); err != nil {
		return "", err
	}
	if err := b.st.SetMatrixRoom(ctx, c.RoomID, userID, c.MatrixUser); err != nil {
		return "", err
	}
	b.log.Info().Str("matrix_user", c.MatrixUser).Int64("user_id", userID).Msg("Matrix account linked")
	if b.Ready() {
		// The web request ends now; the room hears about it on its own time.
		go b.announceRoom(context.WithoutCancel(ctx), id.RoomID(c.RoomID), id.UserID(c.MatrixUser))
	}
	return c.MatrixUser, nil
}

// makeRSSRoom makes a room receive a user's new articles, says so, warns
// when others will see them, and checks the bot may publish its commands.
func (b *Bot) makeRSSRoom(ctx context.Context, room id.RoomID, userID int64, owner id.UserID) {
	if err := b.st.SetMatrixRoom(ctx, room.String(), userID, owner.String()); err != nil {
		b.log.Error().Err(err).Stringer("room_id", room).Msg("Saving a Matrix room failed")
		b.notice(ctx, room, "Something went wrong on my side; please try again later.")
		return
	}
	b.announceRoom(ctx, room, owner)
}

// announceRoom tells a new RSS room it is one, warns when others will see
// the articles, and checks the bot may publish its commands.
func (b *Bot) announceRoom(ctx context.Context, room id.RoomID, owner id.UserID) {
	msg := "✅ **Linked.** This room now gets your new Vigilum articles: one message each, or a digest when many arrive at once. `!feeds`, `!only` and `!mute` choose which; `!help` shows the rest."
	if members, err := b.cli.JoinedMembers(ctx, room); err == nil && len(members.Joined) > 2 {
		msg += fmt.Sprintf("\n\n👀 Heads-up: everyone in this room (%d people besides me) will see your articles.", len(members.Joined)-1)
	}
	b.notice(ctx, room, msg)
	if b.checkPowerLevel(ctx, room, owner) {
		b.roomReady(ctx, room)
	}
}

func (b *Bot) cmdLogout(ce *commands.Event[*Bot]) {
	ctx, sender := ce.Ctx, ce.Sender
	if _, err := b.st.MatrixLinkedUser(ctx, sender.String()); errors.Is(err, store.ErrNotFound) {
		ce.Respond("You aren't linked to a Vigilum account.", commands.ReplyOpts{Reply: true})
		return
	} else if err != nil {
		b.fail(ce, err)
		return
	}
	if err := b.st.UnlinkMatrix(ctx, sender.String()); err != nil {
		b.fail(ce, err)
		return
	}
	b.log.Info().Stringer("matrix_user", sender).Msg("Matrix account unlinked")
	ce.Respond("Unlinked: I won't post your articles anywhere any more. Send `!login` to link again.",
		commands.ReplyOpts{AllowMarkdown: true, Reply: true})
}

func (b *Bot) cmdStatus(ce *commands.Event[*Bot]) {
	ctx, sender, roomID := ce.Ctx, ce.Sender, ce.RoomID
	var lines []string
	if _, err := b.st.MatrixLinkedUser(ctx, sender.String()); err == nil {
		lines = append(lines, fmt.Sprintf("- **%s** is linked to a Vigilum account.", sender))
	} else if errors.Is(err, store.ErrNotFound) {
		lines = append(lines, fmt.Sprintf("- **%s** isn't linked: send `!login` in a direct chat with me.", sender))
	} else {
		b.fail(ce, err)
		return
	}
	room, err := b.st.MatrixRoom(ctx, roomID.String())
	switch {
	case errors.Is(err, store.ErrNotFound):
		lines = append(lines, "- This room doesn't get anyone's articles.")
	case err != nil:
		b.fail(ce, err)
		return
	default:
		state := "gets"
		if room.Paused {
			state = "is paused for"
		}
		lines = append(lines, fmt.Sprintf("- This room %s the articles of %s's Vigilum account.", state, room.MatrixUser))
		feeds, folders, err := b.st.MatrixRoomSources(ctx, room.RoomID)
		if err != nil {
			b.fail(ce, err)
			return
		}
		mutes, err := b.st.MatrixMutes(ctx, room.RoomID)
		if err != nil {
			b.fail(ce, err)
			return
		}
		if len(feeds)+len(folders) == 0 {
			lines = append(lines, fmt.Sprintf("- Feeds: all of them, %d muted (`!feeds`).", len(mutes)))
		} else {
			lines = append(lines, fmt.Sprintf("- Feeds: only %d feeds and %d folders, %d muted (`!feeds`).", len(feeds), len(folders), len(mutes)))
		}
		lines = append(lines, "- "+digestText(room.DigestOver))
		if room.Quiet {
			lines = append(lines, "- Quiet: articles arrive as text-only notices.")
		}
		if room.Reactions {
			lines = append(lines, "- I add ✅ ⭐ 🔕 under each article.")
		}
		if have, need, err := b.powerLevels(ctx, roomID); err == nil && have < need {
			lines = append(lines, fmt.Sprintf("- ⚠️ My power level here is %d; I need %d to show my commands in your client.", have, need))
		}
	}
	ce.Respond(strings.Join(lines, "\n"), commands.ReplyOpts{AllowMarkdown: true, Reply: true})
}

func (b *Bot) fail(ce *commands.Event[*Bot], err error) {
	b.log.Error().Err(err).Str("command", ce.Command).Stringer("room_id", ce.RoomID).Msg("Matrix command failed")
	ce.Respond("Something went wrong on my side; please try again later.", commands.ReplyOpts{Reply: true})
}

// forgetRoom forgets a room the bot left or was removed from.
func (b *Bot) forgetRoom(ctx context.Context, room id.RoomID) {
	if err := b.st.DeleteMatrixRoom(ctx, room.String()); err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Msg("Forgetting a Matrix room failed")
	}
}

// mention is a Markdown pill for a user.
func mention(user id.UserID) string {
	return fmt.Sprintf("[%s](https://matrix.to/#/%s)", user, user)
}

// alert sends a loud message (m.text, mentioning the user, so it notifies).
func (b *Bot) alert(ctx context.Context, room id.RoomID, user id.UserID, markdown string) {
	content := formatNotice(markdown)
	content.MsgType = event.MsgText
	content.Mentions = &event.Mentions{UserIDs: []id.UserID{user}}
	if _, err := b.cli.SendMessageEvent(ctx, room, event.EventMessage, content); err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Msg("Sending a Matrix message failed")
	}
}
