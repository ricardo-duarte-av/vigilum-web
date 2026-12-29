package push

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Payload is what the app receives (after decrypting). Image and icon are
// paths on the Vigilum server; the app adds its server's base URL and may
// change the ?w= width. URL is the article's own address, opened only when
// the user asks.
type Payload struct {
	// Type is "entries" (new articles), "dismiss" (articles read
	// elsewhere: remove their notifications), "sync" (fetch changes) or
	// "test".
	Type    string         `json:"type"`
	Total   int            `json:"total,omitempty"`
	Entries []PayloadEntry `json:"entries,omitempty"`
	// IDs are the articles a "dismiss" is about.
	IDs []int64 `json:"ids,omitempty"`
}

type PayloadEntry struct {
	ID        int64  `json:"id"`
	FeedID    int64  `json:"feed_id"`
	Feed      string `json:"feed"`
	Title     string `json:"title"`
	URL       string `json:"url,omitempty"`
	Image     string `json:"image,omitempty"`
	Icon      string `json:"icon,omitempty"`
	Published int64  `json:"published"` // Unix ms
}

const (
	// maxPayload keeps the encrypted, base64-encoded FCM data message
	// under FCM's 4 KB limit (UnifiedPush's limit is larger).
	maxPayload    = 2800
	maxEntries    = 3
	maxTitleRunes = 200
	imageWidth    = 640
	iconWidth     = 160
	defaultWindow = 5 * time.Second
	// maxDismissIDs keeps a "dismiss" payload well under maxPayload.
	maxDismissIDs   = 200
	dropAfterErrors = 50
)

// Images says whether a thumbnail is cached (see imageproxy.Proxy).
type Images interface {
	CachedURL(raw string, width int) (string, bool)
}

// Notifier batches new entries per user and pushes them to the user's
// devices. It implements fetcher.Notifier.
type Notifier struct {
	store  *store.Store
	fcm    *FCM
	up     *UnifiedPush
	images Images
	log    zerolog.Logger
	// Window batches a user's new entries before pushing.
	Window time.Duration
	// OnConfigError is called when a push service rejects the server's
	// credentials (to alert admins).
	OnConfigError func(error)

	mu      sync.Mutex
	ctx     context.Context
	pending map[int64]map[int64]bool
	// reads are users whose reads are waiting to be checked for dismissals.
	reads map[int64]bool
}

// NewNotifier returns a notifier; fcm and up may be nil when unavailable.
func NewNotifier(st *store.Store, fcm *FCM, up *UnifiedPush, images Images, log zerolog.Logger) *Notifier {
	return &Notifier{
		store: st, fcm: fcm, up: up, images: images, Window: defaultWindow,
		log: log.With().Str("component", "push").Logger(), pending: map[int64]map[int64]bool{}, reads: map[int64]bool{}, ctx: context.Background(),
	}
}

// Run sets the context pushes run under and waits for it to end.
func (n *Notifier) Run(ctx context.Context) {
	n.mu.Lock()
	n.ctx = ctx
	n.mu.Unlock()
	<-ctx.Done()
}

// FCMProjectID is the Firebase project pushes are sent through ("" when
// FCM is not configured). Apps only use FCM if it matches their own.
func (n *Notifier) FCMProjectID() string {
	if n.fcm == nil {
		return ""
	}
	return n.fcm.ProjectID
}

// UnifiedPushEnabled reports whether UnifiedPush pushes can be sent.
func (n *Notifier) UnifiedPushEnabled() bool { return n.up != nil }

// VAPIDPublicKey is the key apps register UnifiedPush endpoints with ("" if
// none).
func (n *Notifier) VAPIDPublicKey() string {
	if n.up == nil || n.up.vapid == nil {
		return ""
	}
	return n.up.vapid.PublicKey()
}

// NewEntries queues new entries; a user's batch is pushed after Window.
func (n *Notifier) NewEntries(_ context.Context, perUser map[int64][]int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for uid, ids := range perUser {
		p, ok := n.pending[uid]
		if !ok {
			p = map[int64]bool{}
			n.pending[uid] = p
			time.AfterFunc(n.Window, func() { n.flush(uid) })
		}
		for _, id := range ids {
			p[id] = true
		}
	}
}

func (n *Notifier) flush(userID int64) {
	n.mu.Lock()
	ids := n.pending[userID]
	delete(n.pending, userID)
	ctx := n.ctx
	n.mu.Unlock()
	if ctx.Err() != nil || len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	entries, err := n.store.PushableEntries(ctx, userID, list)
	if err != nil {
		n.log.Error().Err(err).Int64("user_id", userID).Msg("Loading entries to push failed")
		return
	}
	if len(entries) == 0 {
		return
	}
	devices, err := n.store.UserPushDevices(ctx, userID)
	if err != nil || len(devices) == 0 {
		return
	}
	p, body := n.buildPayload(entries)
	sent := 0
	for _, d := range devices {
		if n.sendTo(ctx, d, body, UrgencyHigh) == nil {
			sent++
		}
	}
	if sent > 0 {
		// The ones with a notification of their own, to dismiss later.
		ids := make([]int64, len(p.Entries))
		for i, e := range p.Entries {
			ids[i] = e.ID
		}
		if err := n.store.AddPushSent(ctx, userID, ids, time.Now()); err != nil {
			n.log.Warn().Err(err).Msg("Recording pushed articles failed")
		}
	}
	n.log.Info().Int64("user_id", userID).Int("articles", len(entries)).Int("devices", len(devices)).Int("delivered", sent).Msg("Push sent")
}

// BuildPayload makes an "entries" payload for the newest entries that fits
// the size limit: article URLs go first, then entries, then title length.
func (n *Notifier) BuildPayload(entries []*store.Entry) []byte {
	_, body := n.buildPayload(entries)
	return body
}

func (n *Notifier) buildPayload(entries []*store.Entry) (Payload, []byte) {
	p := Payload{Type: "entries", Total: len(entries)}
	for _, e := range entries[:min(len(entries), maxEntries)] {
		pe := PayloadEntry{ID: e.ID, FeedID: e.FeedID, Feed: e.FeedTitle, Title: e.Title, URL: e.URL, Published: e.PublishedAt.UnixMilli()}
		if pe.Feed == "" {
			if u, err := url.Parse(e.SiteURL); err == nil {
				pe.Feed = u.Host
			}
		}
		if n.images != nil {
			if u, ok := n.images.CachedURL(e.ImageURL, imageWidth); ok && e.ImageURL != "" {
				pe.Image = u
			}
			if u, ok := n.images.CachedURL(e.IconURL, iconWidth); ok && e.IconURL != "" {
				pe.Icon = u
			}
		}
		if utf8.RuneCountInString(pe.Title) > maxTitleRunes {
			pe.Title = string([]rune(pe.Title)[:maxTitleRunes-1]) + "…"
		}
		p.Entries = append(p.Entries, pe)
	}
	body, _ := json.Marshal(p)
	for i := range p.Entries {
		if len(body) <= maxPayload {
			break
		}
		p.Entries[i].URL = ""
		body, _ = json.Marshal(p)
	}
	for len(body) > maxPayload && len(p.Entries) > 1 {
		p.Entries = p.Entries[:len(p.Entries)-1]
		body, _ = json.Marshal(p)
	}
	if len(body) > maxPayload {
		// One entry with huge fields: keep only what identifies it.
		e := p.Entries[0]
		p.Entries[0] = PayloadEntry{ID: e.ID, FeedID: e.FeedID, Title: string([]rune(e.Title)[:min(80, utf8.RuneCountInString(e.Title))]), Published: e.Published}
		body, _ = json.Marshal(p)
	}
	return p, body
}

// ReadChanged is told that a user read articles; after Window, the
// notifications of pushed articles that are now read are dismissed on the
// user's devices.
func (n *Notifier) ReadChanged(userID int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.reads[userID] {
		return
	}
	n.reads[userID] = true
	time.AfterFunc(n.Window, func() { n.dismiss(userID) })
}

func (n *Notifier) dismiss(userID int64) {
	n.mu.Lock()
	delete(n.reads, userID)
	ctx := n.ctx
	n.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ids, err := n.store.TakeReadPushed(ctx, userID, time.Now())
	if err != nil {
		n.log.Error().Err(err).Int64("user_id", userID).Msg("Loading read pushed articles failed")
		return
	}
	if len(ids) == 0 {
		return
	}
	devices, err := n.store.UserPushDevices(ctx, userID)
	if err != nil || len(devices) == 0 {
		return
	}
	for start := 0; start < len(ids); start += maxDismissIDs {
		body, _ := json.Marshal(Payload{Type: "dismiss", IDs: ids[start:min(len(ids), start+maxDismissIDs)]})
		for _, d := range devices {
			// Normal urgency: it can wait until the device is awake anyway.
			_ = n.sendTo(ctx, d, body, UrgencyNormal)
		}
	}
	n.log.Info().Int64("user_id", userID).Int("articles", len(ids)).Int("devices", len(devices)).Msg("Dismissed notifications of read articles")
}

// SendTest pushes a "test" payload to one device.
func (n *Notifier) SendTest(ctx context.Context, d *store.PushDevice) error {
	body, _ := json.Marshal(Payload{Type: "test"})
	err := n.sendTo(ctx, d, body, UrgencyHigh)
	if err == nil {
		n.log.Info().Int64("device_id", d.ID).Str("kind", d.Kind).Msg("Test push sent")
	}
	return err
}

func (n *Notifier) sendTo(ctx context.Context, d *store.PushDevice, plaintext []byte, urgency Urgency) error {
	log := n.log.With().Int64("device_id", d.ID).Str("kind", d.Kind).Logger()
	body, err := Encrypt(plaintext, d.P256dh, d.Auth)
	if err != nil {
		log.Warn().Err(err).Msg("Encrypting push failed; removing device")
		_ = n.store.DeletePushDeviceByID(ctx, d.ID)
		return err
	}
	switch {
	case d.Kind == store.PushFCM && n.fcm != nil:
		err = n.fcm.Send(ctx, d.Endpoint, body, urgency)
	case d.Kind == store.PushUnifiedPush && n.up != nil:
		err = n.up.Send(ctx, d.Endpoint, body, urgency)
	default:
		err = errors.New("push kind not available on this server")
	}
	switch {
	case err == nil:
		_, _ = n.store.RecordPushResult(ctx, d.ID, true)
		log.Debug().Int("bytes", len(body)).Msg("Push delivered")
		return nil
	case errors.Is(err, ErrGone):
		log.Info().Msg("Push registration is gone; removing device")
		_ = n.store.DeletePushDeviceByID(ctx, d.ID)
	case errors.Is(err, ErrConfig):
		log.Error().Err(err).Msg("Push service rejected the server's credentials")
		if n.OnConfigError != nil {
			n.OnConfigError(err)
		}
	default:
		log.Warn().Err(err).Msg("Push failed")
		if fails, _ := n.store.RecordPushResult(ctx, d.ID, false); fails >= dropAfterErrors {
			log.Info().Int("failures", fails).Msg("Removing device after repeated push failures")
			_ = n.store.DeletePushDeviceByID(ctx, d.ID)
		}
	}
	return err
}
