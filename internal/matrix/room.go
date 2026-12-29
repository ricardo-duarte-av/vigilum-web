package matrix

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/commands"

	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Feeds is the part of service.Feeds the bot uses: changes made from
// Matrix reach the web and apps like any other.
type Feeds interface {
	Subscribe(ctx context.Context, u *store.User, rawURL string, folderID int64) (*store.Subscription, []fetcher.Candidate, error)
	SetRead(ctx context.Context, u *store.User, itemIDs []int64, read bool) error
	SetStarred(ctx context.Context, u *store.User, itemID int64, starred bool) error
}

var _ Feeds = (*service.Feeds)(nil)

func reply(ce *commands.Event[*Bot], markdown string, args ...any) {
	if len(args) > 0 {
		markdown = fmt.Sprintf(markdown, args...)
	}
	ce.Respond(markdown, commands.ReplyOpts{AllowMarkdown: true, Reply: true})
}

// ownRoom returns the RSS room a command was sent in and its Vigilum user,
// when the sender may change it: a Matrix account linked to that user.
func (b *Bot) ownRoom(ce *commands.Event[*Bot]) (*store.MatrixRoom, *store.User, bool) {
	ctx := ce.Ctx
	room, err := b.st.MatrixRoom(ctx, ce.RoomID.String())
	if errors.Is(err, store.ErrNotFound) {
		reply(ce, "This room doesn't get anyone's articles. Send `!login` here first.")
		return nil, nil, false
	} else if err != nil {
		b.fail(ce, err)
		return nil, nil, false
	}
	linked, err := b.st.MatrixLinkedUser(ctx, ce.Sender.String())
	if errors.Is(err, store.ErrNotFound) || (err == nil && linked != room.UserID) {
		reply(ce, "Only %s can change what this room gets.", mention(idOf(room.MatrixUser)))
		return nil, nil, false
	} else if err != nil {
		b.fail(ce, err)
		return nil, nil, false
	}
	u, err := b.st.GetUser(ctx, room.UserID)
	if err != nil {
		b.fail(ce, err)
		return nil, nil, false
	}
	return room, u, true
}

// sources is a user's feeds and folders, to show and to match names.
type sources struct {
	subs    []*store.Subscription
	folders []*store.Folder
}

func (b *Bot) loadSources(ctx context.Context, userID int64) (*sources, error) {
	subs, err := b.st.ListSubscriptions(ctx, userID)
	if err != nil {
		return nil, err
	}
	folders, err := b.st.ListFolders(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &sources{subs: subs, folders: folders}, nil
}

func (s *sources) feed(feedID int64) *store.Subscription {
	for _, sub := range s.subs {
		if sub.FeedID == feedID {
			return sub
		}
	}
	return nil
}

func (s *sources) folderName(id int64) string {
	for _, f := range s.folders {
		if f.ID == id {
			return f.Name
		}
	}
	return ""
}

// match finds a feed (by its number or name) or, when folders is set, a
// folder (by name). Exact names win over parts of names.
func (s *sources) match(token string, folders bool) (feed *store.Subscription, folder *store.Folder, err error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, nil, errors.New("name a feed")
	}
	if n, err := strconv.ParseInt(strings.TrimPrefix(token, "#"), 10, 64); err == nil {
		if sub := s.feed(n); sub != nil {
			return sub, nil, nil
		}
		return nil, nil, fmt.Errorf("you have no feed number %d (see `!feeds`)", n)
	}
	lower := strings.ToLower(token)
	var partFeeds []*store.Subscription
	var partFolders []*store.Folder
	if folders {
		for _, f := range s.folders {
			name := strings.ToLower(f.Name)
			if name == lower {
				return nil, f, nil
			}
			if strings.Contains(name, lower) {
				partFolders = append(partFolders, f)
			}
		}
	}
	for _, sub := range s.subs {
		name := strings.ToLower(sub.DisplayTitle())
		if name == lower {
			return sub, nil, nil
		}
		if strings.Contains(name, lower) {
			partFeeds = append(partFeeds, sub)
		}
	}
	switch n := len(partFeeds) + len(partFolders); {
	case n == 1 && len(partFeeds) == 1:
		return partFeeds[0], nil, nil
	case n == 1:
		return nil, partFolders[0], nil
	case n == 0:
		return nil, nil, fmt.Errorf("nothing is called %q (see `!feeds`)", token)
	}
	var names []string
	for _, f := range partFolders {
		names = append(names, "folder **"+f.Name+"**")
	}
	for _, sub := range partFeeds {
		names = append(names, fmt.Sprintf("`%d` %s", sub.FeedID, sub.DisplayTitle()))
	}
	if len(names) > 8 {
		names = append(names[:8], "…")
	}
	return nil, nil, fmt.Errorf("%q matches several: %s. Use a number or the full name", token, strings.Join(names, ", "))
}

func (b *Bot) cmdFeeds(ce *commands.Event[*Bot]) {
	room, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	ctx := ce.Ctx
	src, err := b.loadSources(ctx, u.ID)
	if err != nil {
		b.fail(ce, err)
		return
	}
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
	if len(src.subs) == 0 {
		reply(ce, "You have no feeds yet. Add one with `!add <url>`.")
		return
	}
	limited := len(feeds)+len(folders) > 0
	var s strings.Builder
	if limited {
		s.WriteString("**Your feeds.** This room gets only the ones marked ✓; 🔕 is muted here.\n")
	} else {
		s.WriteString("**Your feeds.** This room gets all of them, except 🔕 muted ones.\n")
	}
	byFolder := map[int64][]*store.Subscription{}
	for _, sub := range src.subs {
		byFolder[sub.FolderID] = append(byFolder[sub.FolderID], sub)
	}
	section := func(title string, folderID int64) {
		subs := byFolder[folderID]
		if len(subs) == 0 {
			return
		}
		mark := ""
		if folderID != 0 && slices.Contains(folders, folderID) {
			mark = " ✓"
		}
		fmt.Fprintf(&s, "\n**%s**%s\n\n", title, mark)
		for _, sub := range subs {
			marks := ""
			if limited && slices.Contains(feeds, sub.FeedID) {
				marks += " ✓"
			}
			if slices.Contains(mutes, sub.FeedID) {
				marks += " 🔕"
			}
			fmt.Fprintf(&s, "- `%d` %s%s\n", sub.FeedID, markdownText(sub.DisplayTitle()), marks)
		}
	}
	for _, f := range src.folders {
		section(f.Name, f.ID)
	}
	section("Not in a folder", 0)
	s.WriteString("\nUse the numbers or names with `!only`, `!mute` and `!unmute`.")
	reply(ce, s.String())
}

func (b *Bot) cmdOnly(ce *commands.Event[*Bot]) {
	room, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, err := commands.ParseArgs[struct {
		Sources []string `json:"sources"`
	}](ce)
	if err != nil || len(args.Sources) == 0 {
		reply(ce, "Name the feeds or folders this room should get, for example `!only 12 \"Tech news\"`. `!feeds` lists them.")
		return
	}
	src, err := b.loadSources(ce.Ctx, u.ID)
	if err != nil {
		b.fail(ce, err)
		return
	}
	var feeds, folders []int64
	var names []string
	for _, token := range args.Sources {
		feed, folder, err := src.match(token, true)
		if err != nil {
			reply(ce, "Nothing changed: %s.", err)
			return
		}
		if folder != nil {
			folders = append(folders, folder.ID)
			names = append(names, "folder **"+markdownText(folder.Name)+"**")
		} else {
			feeds = append(feeds, feed.FeedID)
			names = append(names, "**"+markdownText(feed.DisplayTitle())+"**")
		}
	}
	if err := b.st.SetMatrixRoomSources(ce.Ctx, room.RoomID, feeds, folders); err != nil {
		b.fail(ce, err)
		return
	}
	reply(ce, "This room now gets only %s. `!all` undoes it.", strings.Join(names, ", "))
}

func (b *Bot) cmdAll(ce *commands.Event[*Bot]) {
	room, _, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	if err := b.st.SetMatrixRoomSources(ce.Ctx, room.RoomID, nil, nil); err != nil {
		b.fail(ce, err)
		return
	}
	reply(ce, "This room gets all your feeds again (except muted ones: `!mutes`).")
}

func (b *Bot) cmdMute(ce *commands.Event[*Bot]) {
	room, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, _ := commands.ParseArgs[struct {
		Feed string `json:"feed"`
	}](ce)
	var feedID int64
	var name string
	if strings.TrimSpace(args.Feed) == "" {
		// The feed of the article replied to (or whose button was pressed).
		itemID, ok := b.targetItem(ce, room)
		if !ok {
			reply(ce, "Name the feed to mute (`!mute 12` or `!mute Orbital`), or reply `!mute` to one of its articles.")
			return
		}
		e, err := b.st.GetEntry(ce.Ctx, u.ID, itemID)
		if err != nil {
			b.fail(ce, err)
			return
		}
		feedID, name = e.FeedID, feedName(e)
	} else {
		src, err := b.loadSources(ce.Ctx, u.ID)
		if err != nil {
			b.fail(ce, err)
			return
		}
		sub, _, err := src.match(args.Feed, false)
		if err != nil {
			reply(ce, "Nothing muted: %s.", err)
			return
		}
		feedID, name = sub.FeedID, sub.DisplayTitle()
	}
	if _, err := b.st.SetMatrixMute(ce.Ctx, room.RoomID, feedID, true); err != nil {
		b.fail(ce, err)
		return
	}
	reply(ce, "🔕 Muted **%s** in this room. `!unmute %d` undoes it.", markdownText(name), feedID)
}

func (b *Bot) cmdUnmute(ce *commands.Event[*Bot]) {
	room, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, _ := commands.ParseArgs[struct {
		Feed string `json:"feed"`
	}](ce)
	src, err := b.loadSources(ce.Ctx, u.ID)
	if err != nil {
		b.fail(ce, err)
		return
	}
	sub, _, err := src.match(args.Feed, false)
	if err != nil {
		reply(ce, "Nothing unmuted: %s.", err)
		return
	}
	changed, err := b.st.SetMatrixMute(ce.Ctx, room.RoomID, sub.FeedID, false)
	if err != nil {
		b.fail(ce, err)
		return
	}
	if !changed {
		reply(ce, "**%s** wasn't muted here.", markdownText(sub.DisplayTitle()))
		return
	}
	reply(ce, "🔔 **%s** is posted here again.", markdownText(sub.DisplayTitle()))
}

func (b *Bot) cmdMutes(ce *commands.Event[*Bot]) {
	room, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	mutes, err := b.st.MatrixMutes(ce.Ctx, room.RoomID)
	if err != nil {
		b.fail(ce, err)
		return
	}
	if len(mutes) == 0 {
		reply(ce, "No feeds are muted in this room.")
		return
	}
	src, err := b.loadSources(ce.Ctx, u.ID)
	if err != nil {
		b.fail(ce, err)
		return
	}
	var s strings.Builder
	s.WriteString("**Muted in this room**\n\n")
	for _, id := range mutes {
		name := "(a feed you're no longer subscribed to)"
		if sub := src.feed(id); sub != nil {
			name = markdownText(sub.DisplayTitle())
		}
		fmt.Fprintf(&s, "- `%d` %s\n", id, name)
	}
	s.WriteString("\n`!unmute <number>` posts one here again.")
	reply(ce, s.String())
}

// cmdAdd subscribes in the background: finding and first fetching a feed
// can take a while, and must not hold up the bot's sync.
func (b *Bot) cmdAdd(ce *commands.Event[*Bot]) {
	_, u, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, _ := commands.ParseArgs[struct {
		URL string `json:"url"`
	}](ce)
	raw := strings.Trim(strings.TrimSpace(args.URL), "<>")
	if raw == "" {
		reply(ce, "Give me the feed's or site's address: `!add https://example.org`.")
		return
	}
	if b.Feeds == nil {
		reply(ce, "Adding feeds from Matrix isn't available on this server.")
		return
	}
	ce.React("⏳")
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ce.Ctx), 2*time.Minute)
		defer cancel()
		ce.Ctx = ctx
		sub, candidates, err := b.Feeds.Subscribe(ctx, u, raw, 0)
		var verr service.ValidationError
		switch {
		case errors.As(err, &verr):
			reply(ce, "%s", verr.Error())
		case err != nil:
			b.fail(ce, err)
		case len(candidates) > 0:
			var s strings.Builder
			s.WriteString("That page offers several feeds. Send `!add` with the one you want:\n\n")
			for _, c := range candidates {
				title := c.Title
				if title == "" {
					title = c.URL
				}
				fmt.Fprintf(&s, "- %s: `%s`\n", markdownText(title), c.URL)
			}
			reply(ce, s.String())
		default:
			reply(ce, "✅ Subscribed to **%s** (`%d`). Its new articles will be posted where you get your feeds.", markdownText(sub.DisplayTitle()), sub.FeedID)
		}
	}()
}

func (b *Bot) cmdPause(ce *commands.Event[*Bot])  { b.setPaused(ce, true) }
func (b *Bot) cmdResume(ce *commands.Event[*Bot]) { b.setPaused(ce, false) }

func (b *Bot) setPaused(ce *commands.Event[*Bot], paused bool) {
	room, _, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	room.Paused = paused
	if err := b.st.UpdateMatrixRoom(ce.Ctx, room); err != nil {
		b.fail(ce, err)
		return
	}
	if paused {
		reply(ce, "⏸️ Paused: I won't post articles here until you send `!resume`. Articles that arrive meanwhile stay in Vigilum.")
	} else {
		reply(ce, "▶️ Resumed: new articles are posted here again.")
	}
}

func (b *Bot) cmdDigest(ce *commands.Event[*Bot]) {
	room, _, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, _ := commands.ParseArgs[struct {
		Limit any `json:"limit"`
	}](ce)
	switch v := args.Limit.(type) {
	case nil:
		reply(ce, "%s Change it with `!digest <number>`, `!digest always`, `!digest never` or `!digest default`.", digestText(room.DigestOver))
		return
	case float64:
		if v < 1 || v > 1000 {
			reply(ce, "Use a number from 1 to 1000, or always, never or default.")
			return
		}
		room.DigestOver = int(v)
	case string:
		switch v {
		case "always":
			room.DigestOver = 0
		case "never":
			room.DigestOver = store.DigestNever
		default:
			room.DigestOver = store.DefaultDigestOver
		}
	}
	if err := b.st.UpdateMatrixRoom(ce.Ctx, room); err != nil {
		b.fail(ce, err)
		return
	}
	reply(ce, "%s", digestText(room.DigestOver))
}

func digestText(over int) string {
	switch over {
	case 0:
		return "Articles arrive here as one digest per batch, however few."
	case store.DigestNever:
		return "Articles arrive here one message each, never as a digest."
	}
	return fmt.Sprintf("Articles arrive here one message each, or as one digest when more than %d arrive at once.", over)
}

func (b *Bot) cmdQuiet(ce *commands.Event[*Bot]) {
	b.toggle(ce, func(r *store.MatrixRoom) *bool { return &r.Quiet },
		"🔇 Quiet: articles arrive as notices, which most clients don't notify for.",
		"🔔 Articles arrive as normal messages, which notify.")
}

func (b *Bot) cmdReactions(ce *commands.Event[*Bot]) {
	b.toggle(ce, func(r *store.MatrixRoom) *bool { return &r.Reactions },
		"I'll add ✅ ⭐ 🔕 under new articles: tap one to mark the article read, star it or mute its feed here.",
		"I won't add reactions under articles. Reacting yourself with ✅ ⭐ 🔕 still works.")
}

// toggle shows or sets an on/off room setting.
func (b *Bot) toggle(ce *commands.Event[*Bot], field func(*store.MatrixRoom) *bool, onText, offText string) {
	room, _, ok := b.ownRoom(ce)
	if !ok {
		return
	}
	args, _ := commands.ParseArgs[struct {
		Mode string `json:"mode"`
	}](ce)
	v := field(room)
	hint := ""
	switch args.Mode {
	case "on", "off":
		*v = args.Mode == "on"
		if err := b.st.UpdateMatrixRoom(ce.Ctx, room); err != nil {
			b.fail(ce, err)
			return
		}
	default:
		// No value: say how it is now, and how to change it.
		hint = fmt.Sprintf(" `!%s on` or `!%s off` changes it.", ce.Command, ce.Command)
	}
	if *v {
		reply(ce, "%s%s", onText, hint)
	} else {
		reply(ce, "%s%s", offText, hint)
	}
}

// markdownText escapes Markdown in names shown in replies.
func markdownText(s string) string {
	return markdownEscaper.Replace(s)
}

var markdownEscaper = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "\\`", "[", `\[`, "]", `\]`, "<", "&lt;", ">", "&gt;", "#", `\#`, "|", `\|`, "~", `\~`)
