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
- ` + "`!login`" + `: link your Matrix account to Vigilum (in a direct chat with me), or make this room get your articles
- ` + "`!status`" + `: what this room gets, and whether you're linked
- ` + "`!logout`" + `: unlink your Matrix account; I stop posting your articles`

func (b *Bot) registerCommands() {
	b.proc.Register(&commands.Handler[*Bot]{
		Name:        "help",
		Description: event.MakeExtensibleText("Show what the Vigilum bot can do"),
		Func: func(ce *commands.Event[*Bot]) {
			ce.Respond(helpText, commands.ReplyOpts{AllowMarkdown: true})
		},
	}, &commands.Handler[*Bot]{
		Name:        "login",
		Description: event.MakeExtensibleText("Link your Matrix account to Vigilum, or make this room get your articles"),
		Func:        b.cmdLogin,
	}, &commands.Handler[*Bot]{
		Name:        "logout",
		Description: event.MakeExtensibleText("Unlink your Matrix account from Vigilum"),
		Func:        b.cmdLogout,
	}, &commands.Handler[*Bot]{
		Name:        "status",
		Description: event.MakeExtensibleText("Show whether you're linked and what this room gets"),
		Func:        b.cmdStatus,
	})
}

// formatNotice renders Markdown as an m.notice with HTML and a plain-text body.
func formatNotice(markdown string) *event.MessageEventContent {
	content := format.RenderMarkdown(markdown, true, false)
	content.MsgType = event.MsgNotice
	return &content
}
