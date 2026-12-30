package matrix

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"html"
	"image"
	_ "image/gif" // register decoders for the image sizes
	_ "image/jpeg"
	_ "image/png"
	"math"
	"net/url"
	"slices"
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
	// defaultWindow batches a user's new articles before posting them; the
	// same as push, so the phone and Matrix get them together.
	defaultWindow = 5 * time.Second
	// digestMax is how many titles a digest lists.
	digestMax = 30
	// thumbWidth is the width of the thumbnails sent with article images.
	thumbWidth = 960
	// largeWidth replaces an original too big or in a format clients
	// may not show.
	largeWidth = 1280
	// maxImageBytes: a bigger original is sent at largeWidth instead.
	maxImageBytes = 20 << 20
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
	entries, err := b.st.MatrixEntries(ctx, userID, list)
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
	subs, err := b.st.ListSubscriptions(ctx, userID)
	if err != nil {
		log.Error().Err(err).Msg("Loading subscriptions failed")
		return
	}
	folderOf := map[int64]int64{}
	for _, s := range subs {
		folderOf[s.FeedID] = s.FolderID
	}
	for _, r := range active {
		started := time.Now()
		room := id.RoomID(r.RoomID)
		mine, err := b.roomEntries(ctx, r, entries, folderOf)
		if err != nil {
			log.Error().Err(err).Stringer("room_id", room).Msg("Loading a room's feeds failed")
			continue
		}
		if len(mine) == 0 {
			continue
		}
		asDigest := r.DigestOver != store.DigestNever && len(mine) > r.DigestOver
		if asDigest {
			b.sendDigest(ctx, r, mine)
		} else {
			for _, e := range mine {
				b.sendArticle(ctx, r, e)
			}
		}
		log.Info().Stringer("room_id", room).Int("articles", len(mine)).Bool("digest", asDigest).
			Dur("took", time.Since(started)).Msg("Posted new articles to Matrix")
	}
}

// roomEntries keeps the entries a room gets: from its chosen feeds and
// folders (all when none are chosen), minus its muted feeds.
func (b *Bot) roomEntries(ctx context.Context, r *store.MatrixRoom, entries []*store.Entry, folderOf map[int64]int64) ([]*store.Entry, error) {
	feeds, folders, err := b.st.MatrixRoomSources(ctx, r.RoomID)
	if err != nil {
		return nil, err
	}
	mutes, err := b.st.MatrixMutes(ctx, r.RoomID)
	if err != nil {
		return nil, err
	}
	return filterEntries(entries, feeds, folders, mutes, folderOf), nil
}

func filterEntries(entries []*store.Entry, feeds, folders, mutes []int64, folderOf map[int64]int64) []*store.Entry {
	limited := len(feeds)+len(folders) > 0
	var out []*store.Entry
	for _, e := range entries {
		if slices.Contains(mutes, e.FeedID) {
			continue
		}
		if limited && !slices.Contains(feeds, e.FeedID) && !slices.Contains(folders, folderOf[e.FeedID]) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// sendArticle posts one article: its image with the title, feed and
// excerpt as caption, or the text alone when there is no usable image.
// Quiet rooms get the text alone as an m.notice: the default push rule
// .m.rule.suppress_notices matches only msgtype m.notice, so an m.image
// would still notify, and an m.notice cannot carry an image.
func (b *Bot) sendArticle(ctx context.Context, r *store.MatrixRoom, e *store.Entry) {
	room := id.RoomID(r.RoomID)
	content := articleContent(e, false, e.Starred())
	if r.Quiet {
		content.MsgType = event.MsgNotice
	} else if b.Images != nil {
		if err := b.attachImage(ctx, room, content, e); err != nil {
			b.log.Debug().Err(err).Int64("item_id", e.ID).Msg("Posting the article without its image")
		}
	}
	stored, err := json.Marshal(content)
	if err != nil {
		b.log.Warn().Err(err).Msg("Encoding an article failed")
		return
	}
	msg, err := withButtons(content, articleButtons(e, idOf(r.MatrixUser), false, e.Starred()))
	if err != nil {
		b.log.Warn().Err(err).Msg("Encoding an article failed")
		return
	}
	resp, err := b.cli.SendMessageEvent(ctx, room, event.EventMessage, msg)
	if err != nil {
		b.log.Warn().Err(err).Stringer("room_id", room).Int64("item_id", e.ID).Msg("Posting an article failed")
		return
	}
	if err := b.st.AddMatrixPost(ctx, room.String(), resp.EventID.String(), e.ID, string(stored)); err != nil {
		b.log.Warn().Err(err).Msg("Recording a Matrix post failed")
	}
	if r.Reactions {
		b.addReactions(ctx, room, resp.EventID)
	}
	pause(ctx)
}

// articleContent is an article as an m.text message (HTML and plain text),
// marked read and starred as asked.
func articleContent(e *store.Entry, read, starred bool) *event.MessageEventContent {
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
	if read {
		h.WriteString(" · ✓ Read")
	}
	if starred {
		h.WriteString(" · ⭐ Starred")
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

// attachImage turns content into an m.image whose caption is the text:
// the article's full-size image, with a thumbnail (the feed's own when it
// has one) and its blurhash. Uploads are encrypted in encrypted rooms.
func (b *Bot) attachImage(ctx context.Context, room id.RoomID, content *event.MessageEventContent, e *store.Entry) error {
	full, thumbSrc := articleImages(e)
	if full == "" {
		return nil
	}
	main, err := b.image(ctx, full, 0)
	if err != nil || len(main.data) > maxImageBytes {
		if main, err = b.image(ctx, full, largeWidth); err != nil {
			return err
		}
	}
	// The thumbnail: smaller than the image, or none (the image is small).
	// The feed's own only if it has the image's shape: feeds often crop
	// theirs (a portrait wallpaper with a 16:9 preview), and clients lay
	// the thumbnail out in the image's size.
	thumb, err := b.image(ctx, thumbSrc, thumbWidth)
	if thumbSrc != full && (err != nil || !sameShape(thumb, main)) {
		thumb, err = b.image(ctx, full, thumbWidth)
	}
	if err != nil || len(thumb.data) >= len(main.data) {
		thumb = nil
	}
	hashed := main
	if thumb != nil {
		hashed = thumb
	}
	encrypted, err := b.cli.StateStore.IsEncrypted(ctx, room)
	if err != nil {
		return err
	}
	info := main.info()
	if img, _, err := image.Decode(bytes.NewReader(hashed.data)); err == nil {
		info.Blurhash = blurhash(img)
		info.AnoaBlurhash = info.Blurhash
	}
	if thumb != nil {
		url, file, err := b.upload(ctx, thumb.data, thumb.ctype, encrypted)
		if err != nil {
			return err
		}
		info.ThumbnailInfo = thumb.info()
		info.ThumbnailURL, info.ThumbnailFile = url, file
	}
	url, file, err := b.upload(ctx, main.data, main.ctype, encrypted)
	if err != nil {
		return err
	}
	content.MsgType = event.MsgImage
	content.FileName = "image" + imageExts[main.ctype]
	content.Info = info
	content.URL, content.File = url, file
	return nil
}

// sameShape reports whether two images have the same aspect ratio, give
// or take rounding (2%). Unknown sizes don't match.
func sameShape(a, b *fetchedImage) bool {
	if a == nil || b == nil || a.width <= 0 || a.height <= 0 || b.width <= 0 || b.height <= 0 {
		return false
	}
	ra := float64(a.width) / float64(a.height)
	rb := float64(b.width) / float64(b.height)
	return math.Abs(ra-rb) <= 0.02*rb
}

// articleImages picks an article's full-size image (the lead image of its
// content, or the original it links to) and its thumbnail (the feed's list
// image); either stands in for the other.
func articleImages(e *store.Entry) (full, thumb string) {
	full, thumb = safeLink(sanitize.FullImage(e.Content)), safeLink(e.ImageURL)
	if full == "" {
		full = thumb
	}
	if thumb == "" {
		thumb = full
	}
	return full, thumb
}

type fetchedImage struct {
	data          []byte
	ctype         string
	width, height int
}

func (f *fetchedImage) info() *event.FileInfo {
	return &event.FileInfo{MimeType: f.ctype, Size: len(f.data), Width: f.width, Height: f.height}
}

// image fetches an image through the proxy (width 0: original), only in a
// format Matrix clients show.
func (b *Bot) image(ctx context.Context, raw string, width int) (*fetchedImage, error) {
	data, ctype, err := b.Images.Image(ctx, raw, width)
	if err != nil {
		return nil, err
	}
	if _, ok := imageExts[ctype]; !ok {
		return nil, fmt.Errorf("image type %q not posted", ctype)
	}
	f := &fetchedImage{data: data, ctype: ctype}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		f.width, f.height = cfg.Width, cfg.Height
	}
	return f, nil
}

// upload sends a file to the media repository: encrypted (a copy, as the
// proxy may share data with other callers) in encrypted rooms.
func (b *Bot) upload(ctx context.Context, data []byte, ctype string, encrypted bool) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	if !encrypted {
		resp, err := b.cli.UploadBytes(ctx, data, ctype)
		if err != nil {
			return "", nil, fmt.Errorf("uploading an image: %w", err)
		}
		return resp.ContentURI.CUString(), nil, nil
	}
	file := attachment.NewEncryptedFile()
	sealed := bytes.Clone(data)
	file.EncryptInPlace(sealed)
	resp, err := b.cli.UploadBytes(ctx, sealed, "application/octet-stream")
	if err != nil {
		return "", nil, fmt.Errorf("uploading an image: %w", err)
	}
	return "", &event.EncryptedFileInfo{EncryptedFile: *file, URL: resp.ContentURI.CUString()}, nil
}

var imageExts = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp"}

// sendDigest posts many articles as one message: titles grouped by feed.
func (b *Bot) sendDigest(ctx context.Context, r *store.MatrixRoom, entries []*store.Entry) {
	room := id.RoomID(r.RoomID)
	content := digestContent(entries, b.publicURL)
	if r.Quiet {
		content.MsgType = event.MsgNotice
	}
	if _, err := b.cli.SendMessageEvent(ctx, room, event.EventMessage, content); err != nil {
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
