package matrix

import (
	"context"
	"errors"
	"strings"

	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// action is something done to one article from Matrix.
type action int

const (
	actionRead action = iota
	actionUnread
	actionStar
	actionUnstar
	actionMute
)

// Reactions that act on the article they're under.
const (
	reactRead = "✅"
	reactStar = "⭐"
	reactMute = "🔕"
)

var reactionActions = map[string]action{reactRead: actionRead, reactStar: actionStar, reactMute: actionMute}

// reactionKeys are added under articles in rooms with reactions on.
var reactionKeys = []string{reactRead, reactStar, reactMute}

// Button presses (MSC4604) name the message whose button was pressed.
const (
	buttonPressKey         = "m.button_press"
	unstableButtonPressKey = "com.beeper.msc4604.button_press"
)

func idOf(user string) id.UserID { return id.UserID(user) }

// targetItem finds the article a command is about: the message whose
// button was pressed, else the message replied to.
func (b *Bot) targetItem(ce *commands.Event[*Bot], room *store.MatrixRoom) (int64, bool) {
	var target id.EventID
	for _, key := range []string{buttonPressKey, unstableButtonPressKey} {
		if press, ok := ce.Content.Raw[key].(map[string]any); ok {
			if evtID, ok := press["event_id"].(string); ok {
				target = id.EventID(evtID)
				break
			}
		}
	}
	if target == "" {
		if msg, ok := ce.Content.Parsed.(*event.MessageEventContent); ok {
			target = msg.RelatesTo.GetReplyTo()
		}
	}
	if target == "" {
		return 0, false
	}
	itemID, err := b.st.MatrixPostItem(ce.Ctx, room.RoomID, target.String())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			b.log.Warn().Err(err).Msg("Looking up a Matrix post failed")
		}
		return 0, false
	}
	return itemID, true
}

// articleCmd handles read, unread, star and unstar.
func (b *Bot) articleCmd(a action) func(*commands.Event[*Bot]) {
	return func(ce *commands.Event[*Bot]) {
		room, u, ok := b.ownRoom(ce)
		if !ok {
			return
		}
		itemID, ok := b.targetItem(ce, room)
		if !ok {
			reply(ce, "Reply `!%s` to one of my article messages (or use its button).", ce.Command)
			return
		}
		if err := b.act(ce.Ctx, room, u, itemID, a); err != nil {
			b.fail(ce, err)
			return
		}
		if pressed(ce.Content.Raw) {
			// The message itself is edited to show it.
			return
		}
		// A reaction says it's done without another message.
		ce.React(map[action]string{actionRead: reactRead, actionUnread: "↩️", actionStar: reactStar, actionUnstar: "☆"}[a])
	}
}

// act does an action on an article for the room's owner.
func (b *Bot) act(ctx context.Context, room *store.MatrixRoom, u *store.User, itemID int64, a action) error {
	if b.Feeds == nil {
		return errors.New("no feeds service")
	}
	switch a {
	case actionRead, actionUnread:
		return b.Feeds.SetRead(ctx, u, []int64{itemID}, a == actionRead)
	case actionStar, actionUnstar:
		return b.Feeds.SetStarred(ctx, u, itemID, a == actionStar)
	case actionMute:
		e, err := b.st.GetEntry(ctx, u.ID, itemID)
		if err != nil {
			return err
		}
		_, err = b.st.SetMatrixMute(ctx, room.RoomID, e.FeedID, true)
		return err
	}
	return nil
}

// onReaction acts on ✅ ⭐ 🔕 under an article, from the room's owner (a
// Matrix account linked to the room's Vigilum user). Anything else is
// ignored, quietly: reactions are often just reactions.
func (b *Bot) onReaction(ctx context.Context, evt *event.Event) {
	if evt.Sender == b.UserID() || tooOld(evt) {
		return
	}
	content := evt.Content.AsReaction()
	a, ok := reactionActions[strings.TrimSuffix(content.RelatesTo.Key, "\ufe0f")]
	if !ok {
		return
	}
	room, err := b.st.MatrixRoom(ctx, evt.RoomID.String())
	if err != nil {
		return
	}
	if linked, err := b.st.MatrixLinkedUser(ctx, evt.Sender.String()); err != nil || linked != room.UserID {
		return
	}
	itemID, err := b.st.MatrixPostItem(ctx, room.RoomID, content.RelatesTo.EventID.String())
	if err != nil {
		return
	}
	u, err := b.st.GetUser(ctx, room.UserID)
	if err == nil {
		err = b.act(ctx, room, u, itemID, a)
	}
	if err != nil {
		b.log.Warn().Err(err).Stringer("room_id", evt.RoomID).Msg("Acting on a reaction failed")
		return
	}
	b.log.Debug().Stringer("room_id", evt.RoomID).Int64("item_id", itemID).Str("reaction", content.RelatesTo.Key).Msg("Reaction handled")
}

// addReactions puts the reaction shortcuts under a new article.
func (b *Bot) addReactions(ctx context.Context, room id.RoomID, evtID id.EventID) {
	for _, key := range reactionKeys {
		if _, err := b.cli.SendReaction(ctx, room, evtID, key); err != nil {
			b.log.Debug().Err(err).Msg("Adding a reaction shortcut failed")
			return
		}
	}
}
