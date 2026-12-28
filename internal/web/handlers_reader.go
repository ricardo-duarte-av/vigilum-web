package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

const (
	viewCookie = "vigilum_view"
	pageSize   = 40
)

// readerCSP allows feed media from anywhere and the allow-listed embeds.
// readerCSP: images come through the image proxy ('self'); audio and video
// still stream from their sites, and only known players may be embedded.
const readerCSP = "default-src 'self'; img-src 'self' data:; media-src 'self'; " +
	"frame-src https://www.youtube-nocookie.com https://player.vimeo.com; style-src 'self'; script-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

func formInt(r *http.Request, key string) int64 {
	n, _ := strconv.ParseInt(r.FormValue(key), 10, 64)
	return n
}

// readerState parses the reader's query: scope, filter, layout and cursor.
func (s *Server) readerState(w http.ResponseWriter, r *http.Request, ov *service.Overview) (views.ReaderData, store.EntryFilter, error) {
	q := r.URL.Query()
	d := views.ReaderData{Overview: ov, Scope: views.Scope{Kind: "all", Title: "All articles"}, ShowAll: q.Get("show") == "all", Now: time.Now().UnixMilli()}
	f := store.EntryFilter{Limit: pageSize + 1}
	feedView := "" // the feed's own layout, if it has one
	switch {
	case q.Get("starred") == "1":
		d.Scope = views.Scope{Kind: "starred", Title: "Starred"}
		f.StarredOnly = true
		d.ShowAll = true
	case q.Get("feed") != "":
		id := formInt(r, "feed")
		d.Scope = views.Scope{Kind: "feed", ID: id}
		f.FeedID = id
		for _, sub := range allSubs(ov) {
			if sub.FeedID == id {
				d.Scope.Title = sub.DisplayTitle()
				feedView = sub.ViewWeb
			}
		}
		if d.Scope.Title == "" {
			return d, f, store.ErrNotFound
		}
	case q.Get("folder") != "":
		id := formInt(r, "folder")
		d.Scope = views.Scope{Kind: "folder", ID: id}
		f.FolderID = id
		for _, g := range ov.Groups {
			if g.Folder.ID == id {
				d.Scope.Title = g.Folder.Name
			}
		}
		if d.Scope.Title == "" {
			return d, f, store.ErrNotFound
		}
	}
	f.UnreadOnly = !d.ShowAll

	// Layout: the one picked on the page, else the feed's, else the last
	// one picked. Picking one in a feed with its own layout is for this
	// visit only; elsewhere it is remembered.
	d.View = store.ViewList
	if c, err := r.Cookie(viewCookie); err == nil && c.Value != "" && store.ValidView(c.Value) {
		d.View = c.Value
	}
	if feedView != "" {
		d.View = feedView
	}
	if v := q.Get("view"); v != "" && store.ValidView(v) {
		d.View = v
		if feedView == "" {
			http.SetCookie(w, &http.Cookie{Name: viewCookie, Value: v, Path: "/", MaxAge: 365 * 24 * 3600,
				HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
		}
	}

	if b := q.Get("before"); b != "" {
		if pub, id, ok := strings.Cut(b, "_"); ok {
			p, _ := strconv.ParseInt(pub, 10, 64)
			f.BeforePublished = time.UnixMilli(p)
			f.BeforeID, _ = strconv.ParseInt(id, 10, 64)
		}
	}
	return d, f, nil
}

func allSubs(ov *service.Overview) []*store.Subscription {
	out := append([]*store.Subscription{}, ov.Unfiled...)
	for _, g := range ov.Groups {
		out = append(out, g.Subscriptions...)
	}
	return out
}

// nextPage trims the extra entry fetched to detect more pages and builds
// the "load more" URL.
func nextPage(r *http.Request, entries []*store.Entry) ([]*store.Entry, string) {
	if len(entries) <= pageSize {
		return entries, ""
	}
	entries = entries[:pageSize]
	last := entries[len(entries)-1]
	q := r.URL.Query()
	q.Del("partial")
	q.Set("before", fmt.Sprintf("%d_%d", last.PublishedAt.UnixMilli(), last.ID))
	return entries, "/?" + q.Encode()
}

func (s *Server) handleReader(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	ov, err := s.feeds.Overview(r.Context(), u)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d, filter, err := s.readerState(w, r, ov)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	entries, err := s.feeds.Entries(r.Context(), u, filter)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Entries, d.More = nextPage(r, entries)
	if r.URL.Query().Get("before") != "" {
		d.UpTo = formInt(r, "up_to")
	}
	for _, e := range d.Entries {
		d.UpTo = max(d.UpTo, e.FetchedAt.UnixMilli())
	}
	if d.UpTo == 0 {
		d.UpTo = d.Now
	}
	w.Header().Set("Content-Security-Policy", readerCSP)
	if r.URL.Query().Get("partial") == "1" && isHTMX(r) {
		switch d.View {
		case store.ViewCards:
			s.render(w, r, http.StatusOK, views.CardItems(d.Entries, d.More, d.Now))
		case store.ViewGallery:
			s.render(w, r, http.StatusOK, views.GalleryItems(d.Entries, d.More))
		default:
			s.render(w, r, http.StatusOK, views.ListItems(d.Entries, d.More, d.Now))
		}
		return
	}
	s.render(w, r, http.StatusOK, views.Reader(s.shell(w, r, d.Scope.Title), d))
}

func (s *Server) handleItem(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	e, err := s.feeds.Open(r.Context(), u, id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	ov, err := s.feeds.Overview(r.Context(), u)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var enclosures []store.Enclosure
	_ = json.Unmarshal([]byte(e.Enclosures), &enclosures)
	d := views.ReaderData{Overview: ov, Scope: views.Scope{Kind: "feed", ID: e.FeedID, Title: e.FeedTitle}, Now: time.Now().UnixMilli()}
	w.Header().Set("Content-Security-Policy", readerCSP)
	s.render(w, r, http.StatusOK, views.Article(s.shell(w, r, e.Title), d, e, enclosures))
}

// handleItemToggle stars/unstars or marks read/unread one entry. htmx gets
// the new button back; plain forms are redirected.
func (s *Server) handleItemToggle(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	on := r.PostFormValue("value") == "1"
	switch r.PathValue("action") {
	case "star":
		err = s.feeds.SetStarred(r.Context(), u, id, on)
	case "read":
		err = s.feeds.SetRead(r.Context(), u, []int64{id}, on)
	default:
		s.notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	if isHTMX(r) {
		if r.PathValue("action") == "star" {
			s.render(w, r, http.StatusOK, views.StarButton(id, on))
		} else {
			s.render(w, r, http.StatusOK, views.ReadButton(id, on))
		}
		return
	}
	back := safeNext(r.PostFormValue("back"))
	if back == "/" {
		if ref, err := url.Parse(r.Referer()); err == nil && ref.Path != "" && !strings.HasPrefix(ref.Path, "/items/") {
			back = safeNext(ref.RequestURI())
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) handleMarkAllRead(w http.ResponseWriter, r *http.Request) {
	f := store.EntryFilter{}
	switch r.PostFormValue("scope") {
	case "feed":
		f.FeedID = formInt(r, "id")
	case "folder":
		f.FolderID = formInt(r, "id")
	case "all":
	default:
		s.notFound(w, r)
		return
	}
	upTo := time.UnixMilli(formInt(r, "up_to"))
	if upTo.After(time.Now()) || formInt(r, "up_to") == 0 {
		upTo = time.Now()
	}
	n, err := s.feeds.MarkAllRead(r.Context(), currentUser(r), f, upTo)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, fmt.Sprintf("Marked %d articles as read.", n), false)
	http.Redirect(w, r, safeNext(r.PostFormValue("back")), http.StatusSeeOther)
}

// --- Feed management ---

func (s *Server) renderFeeds(w http.ResponseWriter, r *http.Request, status int, d views.FeedsData) {
	u := currentUser(r)
	ov, err := s.feeds.Overview(r.Context(), u)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Overview = ov
	for _, g := range ov.Groups {
		d.Folders = append(d.Folders, g.Folder)
	}
	d.Now = time.Now().UnixMilli()
	s.render(w, r, status, views.FeedsPage(s.shell(w, r, "Feeds"), d))
}

func (s *Server) handleFeeds(w http.ResponseWriter, r *http.Request) {
	s.renderFeeds(w, r, http.StatusOK, views.FeedsData{})
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	raw, folder := r.PostFormValue("url"), formInt(r, "folder")
	key := "subscribe:" + strconv.FormatInt(u.ID, 10)
	if s.subscribeLimit.Blocked(key) {
		s.renderFeeds(w, r, http.StatusTooManyRequests, views.FeedsData{AddURL: raw, AddFolder: folder, AddError: tooManyAttempts})
		return
	}
	s.subscribeLimit.Add(key)
	sub, choices, err := s.feeds.Subscribe(r.Context(), u, raw, folder)
	if msg, ok := userError(err); ok {
		s.renderFeeds(w, r, http.StatusBadRequest, views.FeedsData{AddURL: raw, AddFolder: folder, AddError: msg})
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(choices) > 0 {
		s.renderFeeds(w, r, http.StatusOK, views.FeedsData{AddURL: raw, AddFolder: folder, Choices: choices})
		return
	}
	s.flash(w, "Subscribed to "+sub.DisplayTitle()+".", false)
	http.Redirect(w, r, "/?feed="+strconv.FormatInt(sub.FeedID, 10)+"&show=all", http.StatusSeeOther)
}

func (s *Server) handleSubscriptionAction(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	var msg string
	switch r.PathValue("action") {
	case "update":
		err = s.feeds.UpdateSubscription(r.Context(), u, id, service.SubscriptionSettings{
			FolderID: formInt(r, "folder"), Title: r.PostFormValue("title"), Push: r.PostFormValue("push") == "1",
			ViewWeb: r.PostFormValue("view_web"), ViewApp: r.PostFormValue("view_app"),
		})
		msg = "Subscription saved."
	case "refresh":
		err = s.feeds.RefreshFeed(r.Context(), u, id)
		msg = "The feed will be fetched within a minute."
	case "delete":
		err = s.feeds.Unsubscribe(r.Context(), u, id)
		msg = "Unsubscribed."
	default:
		s.notFound(w, r)
		return
	}
	s.afterFeedsAction(w, r, err, msg)
}

func (s *Server) afterFeedsAction(w http.ResponseWriter, r *http.Request, err error, msg string) {
	if m, ok := userError(err); ok {
		s.flash(w, m, true)
	} else if err != nil {
		s.serverError(w, r, err)
		return
	} else {
		s.flash(w, msg, false)
	}
	http.Redirect(w, r, "/feeds", http.StatusSeeOther)
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	_, err := s.feeds.CreateFolder(r.Context(), currentUser(r), r.PostFormValue("name"))
	s.afterFeedsAction(w, r, err, "Folder created.")
}

func (s *Server) handleFolderAction(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	switch r.PathValue("action") {
	case "rename":
		s.afterFeedsAction(w, r, s.feeds.RenameFolder(r.Context(), currentUser(r), id, r.PostFormValue("name")), "Folder renamed.")
	case "delete":
		s.afterFeedsAction(w, r, s.feeds.DeleteFolder(r.Context(), currentUser(r), id), "Folder deleted.")
	default:
		s.notFound(w, r)
	}
}

func (s *Server) handleImportOPML(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	file, _, err := r.FormFile("opml")
	if err != nil {
		s.flash(w, "Choose an OPML file (at most 5 MB).", true)
		http.Redirect(w, r, "/feeds", http.StatusSeeOther)
		return
	}
	defer func() { _ = file.Close() }()
	res, err := s.feeds.ImportOPML(r.Context(), currentUser(r), file)
	msg := fmt.Sprintf("Imported %d feeds", res.Added)
	if res.Skipped > 0 {
		msg += fmt.Sprintf(", %d already subscribed", res.Skipped)
	}
	if res.Failed > 0 {
		msg += fmt.Sprintf(", %d with invalid addresses skipped", res.Failed)
	}
	s.afterFeedsAction(w, r, err, msg+". New feeds are fetched within a minute.")
}

func (s *Server) handleExportOPML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="vigilum-`+time.Now().Format("2006-01-02")+`.opml"`)
	if err := s.feeds.ExportOPML(r.Context(), currentUser(r), w); err != nil {
		s.log.Error().Err(err).Msg("OPML export failed")
	}
}
