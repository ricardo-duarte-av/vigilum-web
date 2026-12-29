package matrix

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// buttonsKey holds a message's buttons (MSC4604, unstable prefix).
const buttonsKey = "com.beeper.msc4604.buttons"

// staleBatch is how many out-of-date posts are edited per round.
const staleBatch = 50

// button is an MSC4604 button.
type button struct {
	ID          string        `json:"id"`
	Label       string        `json:"label"`
	Icon        *buttonIcon   `json:"icon,omitempty"`
	Style       string        `json:"style,omitempty"`
	Action      *buttonAction `json:"action,omitempty"`
	TargetUsers []id.UserID   `json:"target_users,omitempty"`
}

type buttonIcon struct {
	Emoji string `json:"emoji"`
}

type buttonAction struct {
	Type           string `json:"type"`
	Command        string `json:"command,omitempty"`
	HideInvocation bool   `json:"hide_invocation,omitempty"`
	URL            string `json:"url,omitempty"`
}

// articleButtons are an article's buttons, for its state, pressable only
// by the room's owner: commands run as hidden invocations.
func articleButtons(e *store.Entry, owner id.UserID, read, starred bool) []button {
	cmd := func(btnID, label, emoji, command, style string) button {
		return button{
			ID: btnID, Label: label, Icon: &buttonIcon{Emoji: emoji}, Style: style,
			Action:      &buttonAction{Type: "command", Command: command, HideInvocation: true},
			TargetUsers: []id.UserID{owner},
		}
	}
	var out []button
	if read {
		out = append(out, cmd("unread", "Mark unread", "↩️", "unread", "secondary"))
	} else {
		out = append(out, cmd("read", "Mark read", "✅", "read", "primary"))
	}
	if starred {
		out = append(out, cmd("unstar", "Unstar", "☆", "unstar", "secondary"))
	} else {
		out = append(out, cmd("star", "Star", "⭐", "star", "secondary"))
	}
	out = append(out, cmd("mute", "Mute feed", "🔕", "mute", "secondary"))
	if link := safeLink(e.URL); link != "" {
		out = append(out, button{
			ID: "open", Label: "Open", Icon: &buttonIcon{Emoji: "🔗"},
			Action: &buttonAction{Type: "link", URL: link}, TargetUsers: []id.UserID{owner},
		})
	}
	return out
}

// withButtons is a message's content with buttons added.
func withButtons(content *event.MessageEventContent, buttons []button) (map[string]any, error) {
	m, err := toMap(content)
	if err != nil {
		return nil, err
	}
	m[buttonsKey] = buttons
	return m, nil
}

func toMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(raw, &m)
}

// pressed reports whether a command came from a button.
func pressed(raw map[string]any) bool {
	_, a := raw[buttonPressKey]
	_, b := raw[unstableButtonPressKey]
	return a || b
}

// EntriesChanged is told that a user's articles changed (read, starred…);
// after Window, posts that show another state are edited to match.
func (b *Bot) EntriesChanged(userID int64) {
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	if b.changed[userID] {
		return
	}
	b.changed[userID] = true
	time.AfterFunc(b.Window, func() { b.refreshPosts(userID) })
}

func (b *Bot) refreshPosts(userID int64) {
	b.deliverMu.Lock()
	delete(b.changed, userID)
	b.deliverMu.Unlock()
	ctx := b.runCtx()
	if ctx == nil || ctx.Err() != nil || !b.Ready() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	rooms := map[string]*store.MatrixRoom{}
	edited := 0
	for {
		posts, err := b.st.StaleMatrixPosts(ctx, userID, staleBatch)
		if err != nil {
			b.log.Error().Err(err).Int64("user_id", userID).Msg("Loading Matrix posts to update failed")
			return
		}
		failed := false
		for _, p := range posts {
			room := rooms[p.RoomID]
			if room == nil {
				if room, err = b.st.MatrixRoom(ctx, p.RoomID); err != nil {
					failed = true
					continue
				}
				rooms[p.RoomID] = room
			}
			if err := b.editPost(ctx, room, p); err != nil {
				b.log.Warn().Err(err).Str("room_id", p.RoomID).Str("event_id", p.EventID).Msg("Updating a Matrix post failed")
				failed = true
				continue
			}
			edited++
			pause(ctx)
		}
		// Stop when done, or on failures (they would come back each round).
		if len(posts) < staleBatch || failed || ctx.Err() != nil {
			break
		}
	}
	if edited > 0 {
		b.log.Info().Int64("user_id", userID).Int("posts", edited).Msg("Updated Matrix posts to the articles' state")
	}
}

// editPost replaces a post with one showing the article's state now: the
// same media, the text marked read/starred, the buttons to match.
func (b *Bot) editPost(ctx context.Context, room *store.MatrixRoom, p *store.MatrixPost) error {
	var stored event.MessageEventContent
	if err := json.Unmarshal([]byte(p.Content), &stored); err != nil {
		return err
	}
	e, err := b.st.GetEntry(ctx, room.UserID, p.ItemID)
	if errors.Is(err, store.ErrNotFound) {
		// No longer the user's (unsubscribed): leave it as it is.
		return b.st.SetMatrixPostShown(ctx, p.EventID, p.Read, p.Starred)
	} else if err != nil {
		return err
	}
	content := editedContent(&stored, e, p.Read, p.Starred)
	newContent, err := withButtons(content, articleButtons(e, idOf(room.MatrixUser), p.Read, p.Starred))
	if err != nil {
		return err
	}
	fallback := *content
	fallback.SetEdit(id.EventID(p.EventID))
	msg, err := toMap(&fallback)
	if err != nil {
		return err
	}
	msg["m.new_content"] = newContent
	if _, err := b.cli.SendMessageEvent(ctx, id.RoomID(p.RoomID), event.EventMessage, msg); err != nil {
		return err
	}
	return b.st.SetMatrixPostShown(ctx, p.EventID, p.Read, p.Starred)
}

// editedContent rebuilds a post's text for the article's state, keeping
// what was posted with it: the image, or the notice type of quiet rooms.
func editedContent(stored *event.MessageEventContent, e *store.Entry, read, starred bool) *event.MessageEventContent {
	content := articleContent(e, read, starred)
	switch stored.MsgType {
	case event.MsgImage:
		content.MsgType = event.MsgImage
		content.FileName, content.Info, content.URL, content.File = stored.FileName, stored.Info, stored.URL, stored.File
	case event.MsgNotice:
		content.MsgType = event.MsgNotice
	}
	return content
}
