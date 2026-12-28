package web

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/sanitize"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// --- Plumbing ---

const grantKey ctxKey = 100

func currentGrant(r *http.Request) *store.Grant {
	g, _ := r.Context().Value(grantKey).(*store.Grant)
	return g
}

type apiErr struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func apiError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiErr{Error: code, Message: msg})
}

// apiFail maps service errors to API errors.
func (s *Server) apiFail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		apiError(w, http.StatusNotFound, "not_found", "not found")
	case errors.Is(err, store.ErrAlreadySubscribed), errors.Is(err, store.ErrFolderExists):
		apiError(w, http.StatusConflict, "conflict", err.Error())
	default:
		if msg, ok := userError(err); ok {
			apiError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
		s.log.Error().Err(err).Str("method", r.Method).Str("path", r.URL.Path).Msg("API request failed")
		apiError(w, http.StatusInternalServerError, "server_error", "the server could not complete the request")
	}
}

// api wraps an API handler: bearer token required, JSON responses, no
// caching.
func (s *Server) api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="vigilum"`)
			apiError(w, http.StatusUnauthorized, "unauthorized", "an access token is required")
			return
		}
		u, g, err := s.apps.Authenticate(r.Context(), strings.TrimSpace(token))
		if errors.Is(err, service.ErrInvalidToken) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="vigilum", error="invalid_token"`)
			apiError(w, http.StatusUnauthorized, "invalid_token", err.Error())
			return
		} else if err != nil {
			s.apiFail(w, r, err)
			return
		}
		setLogUser(r, u.ID)
		ctx := context.WithValue(r.Context(), userKey, u)
		ctx = context.WithValue(ctx, grantKey, g)
		h(w, r.WithContext(ctx))
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		apiError(w, http.StatusBadRequest, "invalid_json", "the request body is not valid JSON for this endpoint: "+err.Error())
		return false
	}
	return true
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// imagePath maps a third-party image URL to its proxy path (no width: the
// app adds ?w=). data: URLs pass; anything else is dropped.
func (s *Server) imagePath(raw string, width int) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "data:image/") {
		return raw
	}
	if s.images == nil || (!strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://")) {
		return ""
	}
	return s.images.URL(raw, width)
}

// mediaProxy is implemented by the image proxy, which also streams media.
type mediaProxy interface {
	MediaURL(raw string) string
	ServeMedia(w http.ResponseWriter, r *http.Request)
}

// mediaPath is the proxied path for audio or video; "" if there is no
// proxy or the URL is not http(s).
func (s *Server) mediaPath(raw string) string {
	if m, ok := s.images.(mediaProxy); ok {
		return m.MediaURL(raw)
	}
	return ""
}

// --- Representations ---

type apiUser struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

type apiFolder struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Position  int    `json:"position"`
	UpdatedAt int64  `json:"updated_at"`
}

func toFolder(f *store.Folder) apiFolder {
	return apiFolder{ID: f.ID, Name: f.Name, Position: f.Position, UpdatedAt: ms(f.UpdatedAt)}
}

type apiSubscription struct {
	ID            int64  `json:"id"`
	FeedID        int64  `json:"feed_id"`
	FolderID      *int64 `json:"folder_id"`
	Title         string `json:"title"`
	CustomTitle   string `json:"custom_title"`
	FeedURL       string `json:"feed_url"`
	SiteURL       string `json:"site_url"`
	Icon          string `json:"icon"`
	Push          bool   `json:"push"`
	ViewWeb       string `json:"view_web"`
	ViewApp       string `json:"view_app"`
	Unread        int    `json:"unread"`
	LastSuccessAt int64  `json:"last_success_at"`
	ErrorCount    int    `json:"error_count"`
	LastError     string `json:"last_error"`
	UpdatedAt     int64  `json:"updated_at"`
}

func (s *Server) toSubscription(sub *store.Subscription) apiSubscription {
	out := apiSubscription{
		ID: sub.ID, FeedID: sub.FeedID, Title: sub.DisplayTitle(), CustomTitle: sub.Title, Push: sub.PushEnabled,
		ViewWeb: sub.ViewWeb, ViewApp: sub.ViewApp,
		Unread: sub.Unread, UpdatedAt: ms(sub.UpdatedAt),
	}
	if sub.FolderID != 0 {
		id := sub.FolderID
		out.FolderID = &id
	}
	if f := sub.Feed; f != nil {
		out.FeedURL, out.SiteURL, out.Icon = f.URL, f.SiteURL, s.imagePath(f.IconURL, 0)
		out.LastSuccessAt, out.ErrorCount, out.LastError = ms(f.LastSuccessAt), f.ErrorCount, f.LastError
	}
	return out
}

// apiEnclosure is an attachment. For audio and video, url is the proxied
// stream (a path on this server) and original_url the publisher's.
type apiEnclosure struct {
	URL         string `json:"url"`
	OriginalURL string `json:"original_url"`
	Type        string `json:"type,omitempty"`
	Length      int64  `json:"length,omitempty"`
}

type apiEntry struct {
	ID          int64          `json:"id"`
	FeedID      int64          `json:"feed_id"`
	Feed        string         `json:"feed"`
	URL         string         `json:"url"`
	Title       string         `json:"title"`
	Author      string         `json:"author"`
	Summary     string         `json:"summary"`
	Content     *string        `json:"content,omitempty"`
	Image       string         `json:"image"`
	Icon        string         `json:"icon"`
	Enclosures  []apiEnclosure `json:"enclosures"`
	PublishedAt int64          `json:"published_at"`
	Read        bool           `json:"read"`
	Starred     bool           `json:"starred"`
	ReadAt      int64          `json:"read_at"`
	StarredAt   int64          `json:"starred_at"`
	UpdatedAt   int64          `json:"updated_at"`
}

func (s *Server) toEntry(e *store.Entry, withContent bool) apiEntry {
	out := apiEntry{
		ID: e.ID, FeedID: e.FeedID, Feed: e.FeedTitle, URL: e.URL, Title: e.Title, Author: e.Author, Summary: e.Summary,
		Image: s.imagePath(e.ImageURL, 0), Icon: s.imagePath(e.IconURL, 0), PublishedAt: ms(e.PublishedAt),
		Read: e.Read(), Starred: e.Starred(), ReadAt: ms(e.ReadAt), StarredAt: ms(e.StarredAt), UpdatedAt: ms(e.UpdatedAt),
		Enclosures: []apiEnclosure{},
	}
	var encs []store.Enclosure
	_ = json.Unmarshal([]byte(e.Enclosures), &encs)
	for _, enc := range encs {
		a := apiEnclosure{URL: enc.URL, OriginalURL: enc.URL, Type: enc.Type, Length: enc.Length}
		if t := strings.ToLower(enc.Type); strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/") {
			if p := s.mediaPath(enc.URL); p != "" {
				a.URL = p
			}
		}
		out.Enclosures = append(out.Enclosures, a)
	}
	if withContent {
		// Images and audio/video point at the proxy; links stay as published.
		c := sanitize.RewriteMedia(sanitize.RewriteImages(e.Content, s.imagePath), s.mediaPath)
		out.Content = &c
	}
	return out
}

type apiCounts struct {
	Unread  int           `json:"unread"`
	Starred int           `json:"starred"`
	Feeds   map[int64]int `json:"feeds"`
	Folders map[int64]int `json:"folders"`
}

// --- Handlers ---

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	writeJSON(w, http.StatusOK, apiUser{ID: u.ID, Email: u.Email, Name: u.DisplayName, IsAdmin: u.IsAdmin})
}

func (s *Server) apiCounts(w http.ResponseWriter, r *http.Request) {
	ov, err := s.feeds.Overview(r.Context(), currentUser(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	c := apiCounts{Unread: ov.Counts.Unread, Starred: ov.Counts.Starred, Feeds: map[int64]int{}, Folders: map[int64]int{}}
	for _, g := range ov.Groups {
		c.Folders[g.Folder.ID] = g.Unread
		for _, sub := range g.Subscriptions {
			c.Feeds[sub.FeedID] = sub.Unread
		}
	}
	for _, sub := range ov.Unfiled {
		c.Feeds[sub.FeedID] = sub.Unread
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) apiFolders(w http.ResponseWriter, r *http.Request) {
	ov, err := s.feeds.Overview(r.Context(), currentUser(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := []apiFolder{}
	for _, g := range ov.Groups {
		out = append(out, toFolder(g.Folder))
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": out})
}

type folderBody struct {
	Name string `json:"name"`
}

func (s *Server) apiCreateFolder(w http.ResponseWriter, r *http.Request) {
	var b folderBody
	if !decodeJSON(w, r, &b) {
		return
	}
	f, err := s.feeds.CreateFolder(r.Context(), currentUser(r), b.Name)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toFolder(f))
}

func (s *Server) apiUpdateFolder(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	var b folderBody
	if !ok || !decodeJSON(w, r, &b) {
		if !ok {
			apiError(w, http.StatusNotFound, "not_found", "not found")
		}
		return
	}
	if err := s.feeds.RenameFolder(r.Context(), currentUser(r), id, b.Name); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiDeleteFolder(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if err := s.feeds.DeleteFolder(r.Context(), currentUser(r), id); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) allSubscriptions(ctx context.Context, u *store.User) ([]*store.Subscription, error) {
	ov, err := s.feeds.Overview(ctx, u)
	if err != nil {
		return nil, err
	}
	subs := append([]*store.Subscription{}, ov.Unfiled...)
	for _, g := range ov.Groups {
		subs = append(subs, g.Subscriptions...)
	}
	return subs, nil
}

func (s *Server) apiSubscriptions(w http.ResponseWriter, r *http.Request) {
	subs, err := s.allSubscriptions(r.Context(), currentUser(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := []apiSubscription{}
	for _, sub := range subs {
		out = append(out, s.toSubscription(sub))
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": out})
}

type subscribeBody struct {
	URL      string `json:"url"`
	FolderID int64  `json:"folder_id"`
}

type apiChoice struct {
	URL   string `json:"url"`
	Title string `json:"title"`
}

// POST /api/v1/subscriptions: 201 with the subscription, or 200 with
// {"choices": [...]} when the address offers several feeds.
func (s *Server) apiSubscribe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	var b subscribeBody
	if !decodeJSON(w, r, &b) {
		return
	}
	key := "subscribe:" + strconv.FormatInt(u.ID, 10)
	if s.subscribeLimit.Blocked(key) {
		apiError(w, http.StatusTooManyRequests, "rate_limited", tooManyAttempts)
		return
	}
	s.subscribeLimit.Add(key)
	sub, choices, err := s.feeds.Subscribe(r.Context(), u, b.URL, b.FolderID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	if len(choices) > 0 {
		out := []apiChoice{}
		for _, c := range choices {
			out = append(out, apiChoice{URL: c.URL, Title: c.Title})
		}
		writeJSON(w, http.StatusOK, map[string]any{"choices": out})
		return
	}
	// Reload: the first fetch ran after the subscription was created.
	if subs, err := s.allSubscriptions(r.Context(), u); err == nil {
		for _, fresh := range subs {
			if fresh.ID == sub.ID {
				sub = fresh
			}
		}
	}
	writeJSON(w, http.StatusCreated, s.toSubscription(sub))
}

type subscriptionPatch struct {
	FolderID *int64  `json:"folder_id"`
	Title    *string `json:"title"`
	Push     *bool   `json:"push"`
	ViewWeb  *string `json:"view_web"`
	ViewApp  *string `json:"view_app"`
}

func (s *Server) apiUpdateSubscription(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	var b subscriptionPatch
	if !decodeJSON(w, r, &b) {
		return
	}
	u := currentUser(r)
	subs, err := s.allSubscriptions(r.Context(), u)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	var cur *store.Subscription
	for _, sub := range subs {
		if sub.ID == id {
			cur = sub
		}
	}
	if cur == nil {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	c := service.SubscriptionSettingsOf(cur)
	if b.FolderID != nil {
		c.FolderID = *b.FolderID
	}
	if b.Title != nil {
		c.Title = *b.Title
	}
	if b.Push != nil {
		c.Push = *b.Push
	}
	if b.ViewWeb != nil {
		c.ViewWeb = *b.ViewWeb
	}
	if b.ViewApp != nil {
		c.ViewApp = *b.ViewApp
	}
	if err := s.feeds.UpdateSubscription(r.Context(), u, id, c); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if err := s.feeds.Unsubscribe(r.Context(), currentUser(r), id); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiRefreshSubscription(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if err := s.feeds.RefreshFeed(r.Context(), currentUser(r), id); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// entryFilter reads ?status=unread|all&starred=true&feed_id=&folder_id=.
func entryFilter(q url.Values) (store.EntryFilter, bool) {
	var f store.EntryFilter
	switch q.Get("status") {
	case "", "unread":
		f.UnreadOnly = true
	case "all":
	default:
		return f, false
	}
	f.StarredOnly = q.Get("starred") == "true" || q.Get("starred") == "1"
	if f.StarredOnly && q.Get("status") == "" {
		f.UnreadOnly = false
	}
	var err error
	if v := q.Get("feed_id"); v != "" {
		if f.FeedID, err = strconv.ParseInt(v, 10, 64); err != nil {
			return f, false
		}
	}
	if v := q.Get("folder_id"); v != "" {
		if f.FolderID, err = strconv.ParseInt(v, 10, 64); err != nil {
			return f, false
		}
	}
	return f, true
}

// GET /api/v1/entries: newest first, cursor paging with ?before=.
func (s *Server) apiEntries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, ok := entryFilter(q)
	if !ok {
		apiError(w, http.StatusBadRequest, "invalid", "invalid status, feed_id or folder_id")
		return
	}
	if b := q.Get("before"); b != "" {
		p, id, ok := strings.Cut(b, "_")
		pub, err1 := strconv.ParseInt(p, 10, 64)
		iid, err2 := strconv.ParseInt(id, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			apiError(w, http.StatusBadRequest, "invalid", "invalid before cursor")
			return
		}
		f.BeforePublished, f.BeforeID = time.UnixMilli(pub), iid
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	f.Limit = limit + 1
	entries, err := s.feeds.Entries(r.Context(), currentUser(r), f)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[len(entries)-1]
		next = fmt.Sprintf("%d_%d", last.PublishedAt.UnixMilli(), last.ID)
	}
	out := make([]apiEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, s.toEntry(e, false))
	}
	writeLargeJSON(w, r, http.StatusOK, map[string]any{"entries": out, "next": next})
}

// GET /api/v1/entries/{id}: with content. Does not mark the entry read.
func (s *Server) apiEntry(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		apiError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	e, err := s.feeds.Entry(r.Context(), currentUser(r), id)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeLargeJSON(w, r, http.StatusOK, s.toEntry(e, true))
}

type entriesPatch struct {
	IDs     []int64 `json:"ids"`
	Read    *bool   `json:"read"`
	Starred *bool   `json:"starred"`
}

// PATCH /api/v1/entries: bulk read/star changes.
func (s *Server) apiUpdateEntries(w http.ResponseWriter, r *http.Request) {
	var b entriesPatch
	if !decodeJSON(w, r, &b) {
		return
	}
	if len(b.IDs) == 0 || len(b.IDs) > 1000 || (b.Read == nil && b.Starred == nil) {
		apiError(w, http.StatusBadRequest, "invalid", "give 1 to 1000 ids and read and/or starred")
		return
	}
	u := currentUser(r)
	if b.Read != nil {
		if err := s.feeds.SetRead(r.Context(), u, b.IDs, *b.Read); err != nil {
			s.apiFail(w, r, err)
			return
		}
	}
	if b.Starred != nil {
		for _, id := range b.IDs {
			if err := s.feeds.SetStarred(r.Context(), u, id, *b.Starred); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.apiFail(w, r, err)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type markAllBody struct {
	FeedID   int64 `json:"feed_id"`
	FolderID int64 `json:"folder_id"`
	Starred  bool  `json:"starred"`
	// UpTo (Unix ms): only entries fetched up to then, i.e. what the user saw.
	UpTo int64 `json:"up_to"`
}

func (s *Server) apiMarkAllRead(w http.ResponseWriter, r *http.Request) {
	var b markAllBody
	if !decodeJSON(w, r, &b) {
		return
	}
	upTo := time.Now()
	if b.UpTo > 0 {
		upTo = time.UnixMilli(b.UpTo)
	}
	n, err := s.feeds.MarkAllRead(r.Context(), currentUser(r),
		store.EntryFilter{FeedID: b.FeedID, FolderID: b.FolderID, StarredOnly: b.Starred}, upTo)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"marked": n})
}

type apiDeleted struct {
	Folders       []int64 `json:"folders"`
	Subscriptions []int64 `json:"subscriptions"`
	Entries       []int64 `json:"entries"`
}

type apiSync struct {
	Full          bool              `json:"full"`
	Cursor        string            `json:"cursor"`
	More          bool              `json:"more"`
	Folders       []apiFolder       `json:"folders"`
	Subscriptions []apiSubscription `json:"subscriptions"`
	Entries       []apiEntry        `json:"entries"`
	Deleted       apiDeleted        `json:"deleted"`
	Unread        int               `json:"unread"`
	Starred       int               `json:"starred"`
}

// GET /api/v1/sync?cursor=&limit=&content=false
func (s *Server) apiSync(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	withContent := q.Get("content") != "false" && q.Get("content") != "0"
	res, err := s.feeds.Sync(r.Context(), currentUser(r), q.Get("cursor"), limit, withContent)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := apiSync{
		Full: res.Full, Cursor: res.Cursor, More: res.More, Unread: res.Counts.Unread, Starred: res.Counts.Starred,
		Folders: []apiFolder{}, Subscriptions: []apiSubscription{}, Entries: []apiEntry{},
		Deleted: apiDeleted{Folders: []int64{}, Subscriptions: []int64{}, Entries: []int64{}},
	}
	for _, f := range res.Folders {
		out.Folders = append(out.Folders, toFolder(f))
	}
	for _, sub := range res.Subscriptions {
		out.Subscriptions = append(out.Subscriptions, s.toSubscription(sub))
	}
	for _, e := range res.Entries {
		out.Entries = append(out.Entries, s.toEntry(e, withContent))
	}
	for _, d := range res.Deleted {
		switch d.Kind {
		case store.DeletedFolder:
			out.Deleted.Folders = append(out.Deleted.Folders, d.RefID)
		case store.DeletedSubscription:
			out.Deleted.Subscriptions = append(out.Deleted.Subscriptions, d.RefID)
		case store.DeletedEntry:
			out.Deleted.Entries = append(out.Deleted.Entries, d.RefID)
		}
	}
	writeLargeJSON(w, r, http.StatusOK, out)
}

func (s *Server) apiExportOPML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	if err := s.feeds.ExportOPML(r.Context(), currentUser(r), w); err != nil {
		s.log.Error().Err(err).Msg("OPML export failed")
	}
}

func (s *Server) apiImportOPML(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	res, err := s.feeds.ImportOPML(r.Context(), currentUser(r), r.Body)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"added": res.Added, "skipped": res.Skipped, "failed": res.Failed})
}

// --- Push registration ---

type pushBody struct {
	// Kind is "fcm" or "unifiedpush".
	Kind string `json:"kind"`
	// Endpoint is the FCM registration token or UnifiedPush endpoint URL.
	Endpoint string `json:"endpoint"`
	// P256dh and Auth are the device's Web Push keys, base64url.
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

func decodeKey(s string) []byte {
	s = strings.TrimRight(s, "=")
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		b, _ = base64.RawStdEncoding.DecodeString(s)
	}
	return b
}

// PUT /api/v1/push: registers this app installation for push.
func (s *Server) apiSetPush(w http.ResponseWriter, r *http.Request) {
	var b pushBody
	if !decodeJSON(w, r, &b) {
		return
	}
	d := &store.PushDevice{GrantID: currentGrant(r).ID, UserID: currentUser(r).ID, Kind: b.Kind, Endpoint: strings.TrimSpace(b.Endpoint),
		P256dh: decodeKey(b.P256dh), Auth: decodeKey(b.Auth)}
	switch {
	case s.push == nil:
		apiError(w, http.StatusConflict, "push_unavailable", "this server does not send push notifications")
		return
	case b.Kind == store.PushFCM && s.push.FCMProjectID() == "":
		apiError(w, http.StatusConflict, "push_unavailable", "this server is not set up for FCM")
		return
	case b.Kind == store.PushUnifiedPush && !s.push.UnifiedPushEnabled():
		apiError(w, http.StatusConflict, "push_unavailable", "this server is not set up for UnifiedPush")
		return
	case b.Kind != store.PushFCM && b.Kind != store.PushUnifiedPush:
		apiError(w, http.StatusBadRequest, "invalid", "kind must be fcm or unifiedpush")
		return
	case d.Endpoint == "" || len(d.Endpoint) > 4096:
		apiError(w, http.StatusBadRequest, "invalid", "endpoint is required")
		return
	case len(d.P256dh) != 65 || d.P256dh[0] != 4 || len(d.Auth) != 16:
		apiError(w, http.StatusBadRequest, "invalid", "p256dh must be an uncompressed P-256 key and auth 16 bytes (base64url)")
		return
	}
	if b.Kind == store.PushUnifiedPush {
		u, err := url.Parse(d.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			apiError(w, http.StatusBadRequest, "invalid", "endpoint must be an http(s) URL")
			return
		}
	}
	if err := s.apps.SetPush(r.Context(), d); err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": d.Kind})
}

func (s *Server) apiDeletePush(w http.ResponseWriter, r *http.Request) {
	if err := s.apps.DeletePush(r.Context(), currentGrant(r).ID); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/push/test: sends {"type":"test"} to this installation.
func (s *Server) apiTestPush(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		apiError(w, http.StatusConflict, "push_unavailable", "this server does not send push notifications")
		return
	}
	d, err := s.apps.PushDevice(r.Context(), currentUser(r), currentGrant(r).ID)
	if errors.Is(err, store.ErrNotFound) {
		apiError(w, http.StatusNotFound, "not_registered", "this app has not registered for push")
		return
	} else if err != nil {
		s.apiFail(w, r, err)
		return
	}
	if err := s.push.SendTest(r.Context(), d); err != nil {
		apiError(w, http.StatusBadGateway, "push_failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

//go:embed openapi.yaml
var openAPISpec []byte

func (s *Server) handleOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = w.Write(openAPISpec)
}
