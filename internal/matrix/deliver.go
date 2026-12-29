package matrix

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"image"
	_ "image/gif" // register decoders for the image sizes
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/sanitize"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	// defaultWindow batches a user's new articles before posting them.
	defaultWindow = 2 * time.Minute
	// digestOver: a batch with more articles than this is sent as one
	// digest message instead of one message per article.
	digestOver = 15
	// digestMax is how many titles a digest lists.
	digestMax = 30
	// imageWidth is the width of the thumbnails posted with articles.
	imageWidth = 800
	// maxImageBytes skips images too big to be worth posting.
	maxImageBytes = 4 << 20
	excerptRunes  = 280
	// sendGap spaces out messages, to stay clear of rate limits.
	sendGap = 300 * time.Millisecond
)

// Images fetches images through Vigilum's image proxy (see
// imageproxy.Proxy.Image).
type Images interface {
	Image(ctx context.Context, raw string, width int) ([]byte, string, error)
}

// NewEntries queues new articles (item IDs per user); a user's batch is
// posted to their rooms after Window. It implements fetcher.Notifier.
func (b *Bot) NewEntries(_ context.Context, perUser map[int64][]int64) {
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	for uid, ids := range perUser {
		p, ok := b.pending[uid]
		if !ok {
			p = map[int64]bool{}
			b.pending[uid] = p
			time.AfterFunc(b.Window, func() { b.flush(uid) })
		}
		for _, id := range ids {
			p[id] = true
		}
	}
}

func (b *Bot) flush(userID int64) {
	b.deliverMu.Lock()
	ids := b.pending[userID]
	delete(b.pending, userID)
	b.deliverMu.Unlock()
	ctx := b.runCtx()
	if ctx == nil || ctx.Err() != nil || len(ids) == 0 {
		return
	}
	log := b.log.With().Int64("user_id", userID).Logger()
	rooms, err := b.st.MatrixRooms(ctx, userID)
	if err != nil {
		log.Error().Err(err).Msg("Loading Matrix rooms failed")
		return
	}
	active := rooms[:0]
	for _, r := range rooms {
		if !r.Paused {
			active = append(active, r)
		}
	}
	if len(active) == 0 {
		return
	}
	if !b.Ready() {
		log.Warn().Int("articles", len(ids)).Msg("Matrix bot is not running: new articles were not posted")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	// Same choice as push: unread, from feeds with notifications on.
	entries, err := b.st.PushableEntries(ctx, userID, list)
	if err != nil {
		log.Error().Err(err).Msg("Loading articles to post failed")
		return
	}
	if len(entries) == 0 {
		return
	}
	// Oldest first, so the newest ends up at the bottom of the room.
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	for _, r := range active {
		room := id.RoomID(r.RoomID)
		if len(entries) > digestOver {
			b.sendDigest(ctx, room, entries)
		} else {
			for _, e := range entries {
				b.sendArticle(ctx, room, e)
			}
		}
		log.Info().Stringer("room_id", room).Int("articles", len(entries)).Bool("digest", len(entries) > digestOver).Msg("Posted new articles to Matrix")
	}
}

// sendArticle posts one article: its image with the title, feed and
// excerpt as caption, or the text alone when there is no usable image.
func (b *Bot) sendArticle(ctx context.Context, room id.RoomID, e *store.Entry) {
	content := articleContent(e)
	if e.ImageURL != "" && b.Images != nil {
		if err := b.attachImage(ctx, room, content, e.ImageURL); err != nil {
			b.log.Debug().Err(err).Int64("item_id", e.ID).Msg("Posting the article without its image")
		}
	}
	resp, err := b.cli.SendMessageEvent(ctx, room, event.EventMessage, content)
	if err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Int64("item_id", e.ID).Msg("Posting an article failed")
		return
	}
	if err := b.st.AddMatrixPost(ctx, room.String(), resp.EventID.String(), e.ID); err != nil {
		b.log.Warn().Err(err).Msg("Recording a Matrix post failed")
	}
	pause(ctx)
}

// articleContent is an article as an m.text message (HTML and plain text).
func articleContent(e *store.Entry) *event.MessageEventContent {
	var h strings.Builder
	title := e.Title
	if title == "" {
		title = "(untitled)"
	}
	h.WriteString("<p><b>")
	if link := safeLink(e.URL); link != "" {
		fmt.Fprintf(&h, `<a href="%s">%s</a>`, html.EscapeString(link), html.EscapeString(title))
	} else {
		h.WriteString(html.EscapeString(title))
	}
	h.WriteString("</b><br>")
	fmt.Fprintf(&h, "<i>%s</i>", html.EscapeString(feedName(e)))
	if e.Author != "" {
		fmt.Fprintf(&h, " · %s", html.EscapeString(e.Author))
	}
	h.WriteString("</p>")
	text := e.Summary
	if text == "" {
		text = e.Content
	}
	if ex := sanitize.Excerpt(text, excerptRunes); ex != "" && ex != sanitize.Text(title) {
		fmt.Fprintf(&h, "<p>%s</p>", html.EscapeString(ex))
	}
	content := format.HTMLToContent(h.String())
	content.MsgType = event.MsgText
	if link := safeLink(e.URL); link != "" && !strings.Contains(content.Body, link) {
		content.Body += "\n" + link
	}
	// Articles never ping anyone, whatever their text says.
	content.Mentions = &event.Mentions{}
	return &content
}

// attachImage turns content into an m.image whose caption is the text,
// uploading the image (encrypted in encrypted rooms).
func (b *Bot) attachImage(ctx context.Context, room id.RoomID, content *event.MessageEventContent, raw string) error {
	data, ctype, err := b.Images.Image(ctx, raw, imageWidth)
	if err != nil {
		return err
	}
	if len(data) > maxImageBytes {
		return fmt.Errorf("image too big (%d bytes)", len(data))
	}
	ext, ok := imageExts[ctype]
	if !ok {
		return fmt.Errorf("image type %q not posted", ctype)
	}
	info := &event.FileInfo{MimeType: ctype, Size: len(data)}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		info.Width, info.Height = cfg.Width, cfg.Height
	}
	encrypted, err := b.cli.StateStore.IsEncrypted(ctx, room)
	if err != nil {
		return err
	}
	var file *attachment.EncryptedFile
	upload, uploadType := data, ctype
	if encrypted {
		file = attachment.NewEncryptedFile()
		// A copy: the proxy may share data with other callers.
		upload, uploadType = bytes.Clone(data), "application/octet-stream"
		file.EncryptInPlace(upload)
	}
	resp, err := b.cli.UploadBytes(ctx, upload, uploadType)
	if err != nil {
		return fmt.Errorf("uploading the image: %w", err)
	}
	content.MsgType = event.MsgImage
	content.FileName = "image" + ext
	content.Info = info
	if file != nil {
		content.File = &event.EncryptedFileInfo{EncryptedFile: *file, URL: resp.ContentURI.CUString()}
	} else {
		content.URL = resp.ContentURI.CUString()
	}
	return nil
}

var imageExts = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp"}

// sendDigest posts many articles as one message: titles grouped by feed.
func (b *Bot) sendDigest(ctx context.Context, room id.RoomID, entries []*store.Entry) {
	if _, err := b.cli.SendMessageEvent(ctx, room, event.EventMessage, digestContent(entries, b.publicURL)); err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Msg("Posting a digest failed")
	}
	pause(ctx)
}

// digestContent lists up to digestMax titles, grouped by feed in the order
// the feeds first appear, and says how many more there are.
func digestContent(entries []*store.Entry, publicURL string) *event.MessageEventContent {
	var order []string
	groups := map[string][]*store.Entry{}
	for _, e := range entries[:min(len(entries), digestMax)] {
		name := feedName(e)
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], e)
	}
	var h strings.Builder
	fmt.Fprintf(&h, "<p>📰 <b>%d new articles</b></p>", len(entries))
	for _, name := range order {
		fmt.Fprintf(&h, "<p><b>%s</b></p><ul>", html.EscapeString(name))
		for _, e := range groups[name] {
			title := e.Title
			if title == "" {
				title = "(untitled)"
			}
			if link := safeLink(e.URL); link != "" {
				fmt.Fprintf(&h, `<li><a href="%s">%s</a></li>`, html.EscapeString(link), html.EscapeString(title))
			} else {
				fmt.Fprintf(&h, "<li>%s</li>", html.EscapeString(title))
			}
		}
		h.WriteString("</ul>")
	}
	if more := len(entries) - digestMax; more > 0 {
		fmt.Fprintf(&h, `<p>…and %d more <a href="%s">in Vigilum</a>.</p>`, more, html.EscapeString(publicURL))
	}
	content := format.HTMLToContent(h.String())
	content.MsgType = event.MsgText
	content.Mentions = &event.Mentions{}
	return &content
}

// feedName is the feed's title, or its site's host.
func feedName(e *store.Entry) string {
	if e.FeedTitle != "" {
		return e.FeedTitle
	}
	if u, err := url.Parse(e.SiteURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "Feed"
}

// safeLink keeps only http(s) links.
func safeLink(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return u.String()
}

func pause(ctx context.Context) { sleep(ctx, sendGap) }
