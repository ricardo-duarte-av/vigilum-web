package matrix

import (
	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
)

const welcomeText = `Hi! I'm **Vigilum**: I post the new articles of your Vigilum account here.

To start, send ` + "`!login`" + ` and I'll give you a link to sign in to Vigilum. Your password never goes into this chat.

Send ` + "`!help`" + ` to see everything I can do.`

const helpText = `**Vigilum bot**

- ` + "`!help`" + `: this list
- ` + "`!login`" + `: link this room to your Vigilum account (coming next)`

func (b *Bot) registerCommands() {
	b.proc.Register(&commands.Handler[*Bot]{
		Name:        "help",
		Description: event.MakeExtensibleText("Show what the Vigilum bot can do"),
		Func: func(ce *commands.Event[*Bot]) {
			ce.Respond(helpText, commands.ReplyOpts{AllowMarkdown: true})
		},
	})
}

// formatNotice renders Markdown as an m.notice with HTML and a plain-text body.
func formatNotice(markdown string) *event.MessageEventContent {
	content := format.RenderMarkdown(markdown, true, false)
	content.MsgType = event.MsgNotice
	return &content
}
