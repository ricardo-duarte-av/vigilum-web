package matrix

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
)

func TestArticleButtons(t *testing.T) {
	e := entry(1, "Orbital Weekly", "Launch", "https://example.org/launch")
	ids := func(bs []button) (out []string) {
		for _, b := range bs {
			out = append(out, b.ID)
			if len(b.TargetUsers) != 1 || b.TargetUsers[0] != "@owner:x" {
				t.Errorf("%s: target users %v", b.ID, b.TargetUsers)
			}
			if b.Action.Type == "command" && (!b.Action.HideInvocation || b.Action.Command != b.ID) {
				t.Errorf("%s: action %+v", b.ID, b.Action)
			}
		}
		return out
	}
	if got := strings.Join(ids(articleButtons(e, "@owner:x", false, false)), ","); got != "read,star,mute,open" {
		t.Errorf("unread: %s", got)
	}
	// Each state has its own icon: undoing reads as the undone form.
	icons := map[string]string{}
	for _, bt := range append(articleButtons(e, "@owner:x", false, false), articleButtons(e, "@owner:x", true, true)...) {
		icons[bt.ID] = bt.Icon.Emoji
	}
	if icons["star"] != "⭐" || icons["unstar"] != "☆" || icons["read"] != "✅" || icons["unread"] != "↩️" {
		t.Errorf("icons: %v", icons)
	}
	if got := strings.Join(ids(articleButtons(e, "@owner:x", true, true)), ","); got != "unread,unstar,mute,open" {
		t.Errorf("read and starred: %s", got)
	}
	// No link button without a safe link.
	if got := strings.Join(ids(articleButtons(entry(2, "f", "t", "javascript:x"), "@owner:x", false, false)), ","); got != "read,star,mute" {
		t.Errorf("no link: %s", got)
	}
}

func TestEditedContentKeepsMediaAndMarksState(t *testing.T) {
	e := entry(1, "Lens & Light", "Dunes", "https://example.org/dunes")
	posted := articleContent(e, false, false)
	posted.MsgType = event.MsgImage
	posted.FileName = "image.jpg"
	posted.Info = &event.FileInfo{MimeType: "image/jpeg", Width: 3840, Height: 2160}
	posted.File = &event.EncryptedFileInfo{URL: "mxc://example.org/abc"}
	raw, _ := json.Marshal(posted)
	var stored event.MessageEventContent
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	c := editedContent(&stored, e, true, true)
	if c.MsgType != event.MsgImage || c.File == nil || c.File.URL != "mxc://example.org/abc" || c.Info.Width != 3840 || c.FileName != "image.jpg" {
		t.Errorf("media not kept: %+v", c)
	}
	if !strings.Contains(c.FormattedBody, "✓ Read") || !strings.Contains(c.FormattedBody, "⭐ Starred") || !strings.Contains(c.Body, "✓ Read") {
		t.Errorf("state not shown: %s", c.FormattedBody)
	}
	if c := editedContent(&event.MessageEventContent{MsgType: event.MsgNotice}, e, false, false); c.MsgType != event.MsgNotice || strings.Contains(c.Body, "Read") {
		t.Errorf("quiet room post: %+v", c)
	}

	msg, err := withButtons(c, articleButtons(e, id.UserID("@owner:x"), true, true))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(msg)
	for _, want := range []string{`"com.beeper.msc4604.buttons"`, `"hide_invocation":true`, `"m.mentions":{}`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("message lacks %s: %s", want, out)
		}
	}
}

func TestPressed(t *testing.T) {
	if pressed(map[string]any{"body": "!read"}) {
		t.Error("typed command taken for a button press")
	}
	if !pressed(map[string]any{unstableButtonPressKey: map[string]any{"event_id": "$x"}}) {
		t.Error("button press not recognised")
	}
}

// A button press for a command without parameters reaches its handler.
func TestParameterlessInvocationIsProcessed(t *testing.T) {
	b := New(config.MatrixConfig{UserID: "@vigilum:x"}, "https://vigilum.example.org", nil, nil, zerolog.Nop())
	b.proc = commands.NewProcessor[*Bot](&mautrix.Client{UserID: "@vigilum:x"})
	ran := ""
	b.proc.Register(&commands.Handler[*Bot]{Name: "read", Parameters: noParams, Func: func(ce *commands.Event[*Bot]) { ran = ce.Command }})
	raw := []byte(`{"m.mentions":{"user_ids":["@vigilum:x"]},"org.matrix.msc4391.command":{"command":"read"},` +
		`"com.beeper.msc4604.button_press":{"event_id":"$post","button_id":"read"}}`)
	evt := &event.Event{Type: invocationType, Sender: "@owner:x", RoomID: "!r:x", Timestamp: time.Now().UnixMilli()}
	if err := json.Unmarshal(raw, &evt.Content); err != nil {
		t.Fatal(err)
	}
	b.onInvocation(context.Background(), evt)
	if ran != "read" {
		t.Fatalf("handler ran: %q", ran)
	}
}

// Decrypting parses the content by type; an unknown type only warns.
func TestInvocationTypeParses(t *testing.T) {
	c := event.Content{VeryRaw: []byte(`{"msgtype":"m.text","body":"/read","org.matrix.msc4391.command":{"command":"read","arguments":{}}}`)}
	if err := c.ParseRaw(invocationType); err != nil {
		t.Fatal(err)
	}
	if m := c.AsMessage(); m.MSC4391BotCommand == nil || m.MSC4391BotCommand.Command != "read" {
		t.Fatalf("parsed: %+v", c.Parsed)
	}
}
