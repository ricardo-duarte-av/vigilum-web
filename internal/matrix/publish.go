package matrix

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"reflect"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/event/cmdschema"
	"maunium.net/go/mautrix/id"
)

// invocationType is a hidden MSC4391 command invocation: a command sent
// without a visible message (as buttons do).
var invocationType = event.Type{Type: "org.matrix.msc4391.command_invocation", Class: event.MessageEventType}

// An invocation's content is a message's (the command, its arguments and
// a fallback body). Registering it lets mautrix parse it, which it tries
// after decrypting: unknown types there are logged as warnings.
func init() {
	event.TypeMap[invocationType] = reflect.TypeOf(event.MessageEventContent{})
}

// publishCommands makes a room's command descriptions (MSC4391 state, one
// event per command) match the bot's commands: new and changed ones are
// sent, ones the bot no longer has are emptied, unchanged ones are left.
func (b *Bot) publishCommands(ctx context.Context, room id.RoomID) error {
	state, err := b.cli.State(ctx, room)
	if err != nil {
		return err
	}
	existing := state[event.StateMSC4391BotCommand]
	wanted := map[string]bool{}
	sent := 0
	for _, spec := range b.proc.AllSpecs() {
		key := spec.StateKey(b.UserID())
		wanted[key] = true
		if old := existing[key]; old != nil && old.Sender == b.UserID() && sameSpec(old, spec) {
			continue
		}
		if _, err := b.cli.SendStateEvent(ctx, room, event.StateMSC4391BotCommand, key, spec); err != nil {
			return err
		}
		sent++
	}
	removed := 0
	for key, old := range existing {
		if wanted[key] || old.Sender != b.UserID() || len(old.Content.VeryRaw) <= 2 {
			continue
		}
		if _, err := b.cli.SendStateEvent(ctx, room, event.StateMSC4391BotCommand, key, struct{}{}); err != nil {
			return err
		}
		removed++
	}
	if sent+removed > 0 {
		b.log.Info().Stringer("room_id", room).Int("published", sent).Int("removed", removed).Msg("Published bot commands")
	}
	return nil
}

func sameSpec(evt *event.Event, spec *cmdschema.EventContent) bool {
	if evt.Content.Parsed == nil {
		if err := evt.Content.ParseRaw(evt.Type); err != nil && !errors.Is(err, event.ErrContentAlreadyParsed) {
			return false
		}
	}
	old, ok := evt.Content.Parsed.(*cmdschema.EventContent)
	return ok && old.Equals(spec)
}

// publishAll brings the commands up to date in every RSS room where the
// bot may, at start (a new version may have new commands).
func (b *Bot) publishAll(ctx context.Context) {
	rooms, err := b.st.AllMatrixRooms(ctx)
	if err != nil {
		b.log.Warn().Err(err).Msg("Listing Matrix rooms failed")
		return
	}
	for _, r := range rooms {
		room := id.RoomID(r.RoomID)
		if have, need, err := b.powerLevels(ctx, room); err != nil || have < need {
			continue
		}
		if err := b.publishCommands(ctx, room); err != nil {
			b.log.Warn().Err(err).Stringer("room_id", room).Msg("Publishing bot commands failed")
		}
	}
}

// onInvocation runs a hidden command invocation like a message carrying
// the same structured command.
func (b *Bot) onInvocation(ctx context.Context, evt *event.Event) {
	if evt.Sender == b.UserID() || tooOld(evt) {
		return
	}
	msg := *evt
	msg.Type = event.EventMessage
	msg.Content = event.Content{VeryRaw: evt.Content.VeryRaw, Raw: evt.Content.Raw}
	if err := msg.Content.ParseRaw(event.EventMessage); err != nil {
		b.log.Debug().Err(err).Msg("Unreadable command invocation")
		return
	}
	content := msg.Content.AsMessage()
	if content.MSC4391BotCommand == nil {
		return
	}
	withArguments(content)
	b.proc.Process(ctx, &msg)
}

// withArguments gives a structured command without arguments an empty
// set: mautrix takes a missing one for "not structured" and then drops
// the command, as it has no "!" prefix (buttons send none for commands
// without parameters).
func withArguments(content *event.MessageEventContent) {
	if cmd := content.MSC4391BotCommand; cmd != nil && len(cmd.Arguments) == 0 {
		cmd.Arguments = jsontext.Value("{}")
	}
}
