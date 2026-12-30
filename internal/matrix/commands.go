package matrix

import (
	"fmt"
	"strings"

	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/event/cmdschema"
	"maunium.net/go/mautrix/format"
)

const welcomeText = `Hi! I'm **Vigilum**: I post the new articles of your Vigilum account here.

To start, send ` + "`!login`" + ` and I'll give you a link to sign in to Vigilum. Your password never goes into this chat.

Send ` + "`!help`" + ` to see everything I can do.`

// command is a bot command with its place in the help.
type command struct {
	group   string
	usage   string // arguments, as shown in the help
	handler *commands.Handler[*Bot]
}

// noParams marks a command without parameters: still published (MSC4391),
// which mautrix only does for handlers with Parameters set.
var noParams = []*cmdschema.Parameter{}

func param(key, description string, schema *cmdschema.ParameterSchema, optional bool) *cmdschema.Parameter {
	return &cmdschema.Parameter{Key: key, Schema: schema, Optional: optional, Description: event.MakeExtensibleText(description)}
}

var (
	str    = cmdschema.PrimitiveTypeString.Schema()
	onOff  = cmdschema.Enum("on", "off")
	digest = cmdschema.Union(cmdschema.PrimitiveTypeInteger.Schema(), cmdschema.Enum("always", "never", "default"))
)

const (
	groupGeneral  = "General"
	groupRoom     = "What this room gets"
	groupSettings = "How this room gets it"
	groupArticles = "Articles (reply to one of my article messages)"
)

func (b *Bot) commandList() []command {
	h := func(name, description string, fn func(*commands.Event[*Bot]), params ...*cmdschema.Parameter) *commands.Handler[*Bot] {
		if params == nil {
			params = noParams
		}
		handler := &commands.Handler[*Bot]{Name: name, Description: event.MakeExtensibleText(description), Func: fn, Parameters: params}
		// An optional parameter is only read from typed text when it is
		// the tail one.
		for _, p := range params {
			if p.Optional {
				handler.TailParam = p.Key
			}
		}
		return handler
	}
	return []command{
		{groupGeneral, "", h("help", "Show what the Vigilum bot can do", b.cmdHelp)},
		{groupGeneral, "", h("login", "Link your Matrix account to Vigilum, or make this room get your articles", b.cmdLogin)},
		{groupGeneral, "", h("status", "Show whether you're linked and what this room gets", b.cmdStatus)},
		{groupGeneral, "", h("logout", "Unlink your Matrix account from Vigilum", b.cmdLogout)},

		{groupRoom, "", h("feeds", "List your feeds and folders, and what this room gets", b.cmdFeeds)},
		{groupRoom, "<feeds or folders…>", h("only", "Make this room get only some feeds and folders", b.cmdOnly,
			param("sources", "Feed numbers (from !feeds) or feed and folder names", cmdschema.Array(str), false))},
		{groupRoom, "", h("all", "Make this room get all your feeds again", b.cmdAll)},
		{groupRoom, "[feed]", h("mute", "Stop posting a feed here (or the feed of the article you reply to)", b.cmdMute,
			param("feed", "Feed number (from !feeds) or name", str, true))},
		{groupRoom, "<feed>", h("unmute", "Post a muted feed here again", b.cmdUnmute,
			param("feed", "Feed number (from !feeds) or name", str, false))},
		{groupRoom, "", h("mutes", "List the feeds muted in this room", b.cmdMutes)},
		{groupRoom, "<url>", h("add", "Subscribe your Vigilum account to a feed", b.cmdAdd,
			param("url", "The feed's or site's address", str, false))},

		{groupSettings, "", h("pause", "Stop posting articles here for now", b.cmdPause)},
		{groupSettings, "", h("resume", "Post articles here again", b.cmdResume)},
		{groupSettings, "[number|always|never|default]", h("digest", "Send a digest when more than this many articles arrive at once", b.cmdDigest,
			param("limit", "A number of articles, always, never or default", digest, true))},
		{groupSettings, "[on|off]", h("quiet", "Post articles as text-only notices, which don't notify", b.cmdQuiet,
			param("mode", "on or off", onOff, true))},
		{groupSettings, "[on|off]", h("reactions", "Add ✅ ⭐ 🔕 under each article, to tap", b.cmdReactions,
			param("mode", "on or off", onOff, true))},

		{groupArticles, "", h("read", "Mark an article read", b.articleCmd(actionRead))},
		{groupArticles, "", h("unread", "Mark an article unread", b.articleCmd(actionUnread))},
		{groupArticles, "", h("star", "Star an article", b.articleCmd(actionStar))},
		{groupArticles, "", h("unstar", "Unstar an article", b.articleCmd(actionUnstar))},
	}
}

func (b *Bot) registerCommands() {
	b.cmds = b.commandList()
	for _, c := range b.cmds {
		b.proc.Register(c.handler)
	}
}

// helpText lists the commands by group.
func (b *Bot) helpText() string {
	var s strings.Builder
	s.WriteString("**Vigilum bot**\n\nType these with `!`; in clients that support bot commands, `/` offers them too.\n")
	group := ""
	for _, c := range b.cmds {
		if c.group != group {
			group = c.group
			fmt.Fprintf(&s, "\n**%s**\n\n", group)
		}
		usage := "!" + c.handler.Name
		if c.usage != "" {
			usage += " " + c.usage
		}
		fmt.Fprintf(&s, "- `%s`: %s\n", usage, c.handler.Description.Text[0].Body)
	}
	s.WriteString("\nYou can also react to an article: ✅ marks it read, ⭐ stars it, 🔕 mutes its feed here.")
	return s.String()
}

func (b *Bot) cmdHelp(ce *commands.Event[*Bot]) {
	ce.Respond(b.helpText(), commands.ReplyOpts{AllowMarkdown: true})
}

// formatNotice renders Markdown as an m.notice with HTML and a plain-text body.
func formatNotice(markdown string) *event.MessageEventContent {
	content := format.RenderMarkdown(markdown, true, false)
	content.MsgType = event.MsgNotice
	return &content
}
