package matrix

import (
	"context"
	"errors"
	"fmt"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// powerLevels returns the bot's power level in a room and the level needed
// to publish its command descriptions (MSC4391 state events).
func (b *Bot) powerLevels(ctx context.Context, room id.RoomID) (have, need int, err error) {
	var pl event.PowerLevelsEventContent
	if err := b.cli.StateEvent(ctx, room, event.StatePowerLevels, "", &pl); err != nil {
		return 0, 0, err
	}
	return levels(&pl, b.UserID())
}

func levels(pl *event.PowerLevelsEventContent, bot id.UserID) (have, need int, err error) {
	return pl.GetUserLevel(bot), pl.GetEventLevel(event.StateMSC4391BotCommand), nil
}

// checkPowerLevel complains, loudly, when the bot cannot publish its
// commands in an RSS room. It reports whether the level is enough.
func (b *Bot) checkPowerLevel(ctx context.Context, room id.RoomID, owner id.UserID) bool {
	have, need, err := b.powerLevels(ctx, room)
	if err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Msg("Reading power levels failed")
		return false
	}
	if have >= need {
		return true
	}
	b.alert(ctx, room, owner, lowPowerText(owner, have, need))
	return false
}

func lowPowerText(owner id.UserID, have, need int) string {
	return fmt.Sprintf("⚠️ **I can't show my commands in your client.** %s: I need power level **%d** in this room to publish them (state events), and I have **%d**.\n\n"+
		"Please give me that level (Moderator is 50): *Room settings › Roles & permissions*. Typed commands such as `!help` keep working meanwhile.",
		mention(owner), need, have)
}

// onPowerLevels re-checks an RSS room when its power levels change: thanks
// when the bot gets enough, complains when it loses it.
func (b *Bot) onPowerLevels(ctx context.Context, evt *event.Event) {
	if evt.Sender == b.UserID() || tooOld(evt) {
		return
	}
	room, err := b.st.MatrixRoom(ctx, evt.RoomID.String())
	if errors.Is(err, store.ErrNotFound) {
		return
	} else if err != nil {
		b.log.Warn().Err(err).Msg("Looking up a Matrix room failed")
		return
	}
	pl := evt.Content.AsPowerLevels()
	have, need, _ := levels(pl, b.UserID())
	hadEnough := false
	if prev := evt.Unsigned.PrevContent; prev != nil {
		if err := prev.ParseRaw(evt.Type); err == nil || errors.Is(err, event.ErrContentAlreadyParsed) {
			if old, ok := prev.Parsed.(*event.PowerLevelsEventContent); ok {
				oldHave, oldNeed, _ := levels(old, b.UserID())
				hadEnough = oldHave >= oldNeed
			}
		}
	}
	owner := id.UserID(room.MatrixUser)
	switch {
	case have >= need && !hadEnough:
		b.notice(ctx, evt.RoomID, "Thanks! I have the power level I need now.")
		b.roomReady(ctx, evt.RoomID)
	case have < need && hadEnough:
		b.alert(ctx, evt.RoomID, owner, lowPowerText(owner, have, need))
	}
}

// roomReady runs when the bot may publish state in an RSS room: it
// publishes its command descriptions (MSC4391).
func (b *Bot) roomReady(ctx context.Context, room id.RoomID) {
	if err := b.publishCommands(ctx, room); err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Msg("Publishing bot commands failed")
	}
}
