package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/live"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// Live updates for open pages: GET /events is a Server-Sent Events stream
// that says *that* something changed; the page then asks GET /live/state
// for the current state of what it shows.

const (
	liveHeartbeat = 25 * time.Second
	// liveMaxAge ends a stream now and then; the browser reconnects at once.
	liveMaxAge = 30 * time.Minute
	// liveMaxIDs bounds the rows one state request asks about.
	liveMaxIDs = 500
)

// GET /events (web session) and GET /api/v1/events (app access token).
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u == nil {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	if s.live == nil {
		http.Error(w, "live updates are off", http.StatusNotFound)
		return
	}
	events, cancel, err := s.live.Subscribe(u.ID)
	if errors.Is(err, live.ErrTooMany) {
		http.Error(w, "too many open pages", http.StatusTooManyRequests)
		return
	} else if err != nil {
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	defer cancel()

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx: do not buffer the stream
	w.WriteHeader(http.StatusOK)
	// retry: how long the browser waits before reconnecting.
	if _, err := fmt.Fprint(w, "retry: 5000\n: connected\n\n"); err != nil || rc.Flush() != nil {
		return
	}

	heartbeat := time.NewTicker(liveHeartbeat)
	defer heartbeat.Stop()
	maxAge := time.NewTimer(liveMaxAge)
	defer maxAge.Stop()
	for {
		var msg string
		select {
		case <-r.Context().Done():
			return
		case <-maxAge.C:
			return
		case kind, ok := <-events:
			if !ok {
				return // server shutting down
			}
			msg = "event: " + kind + "\ndata: {}\n\n"
		case <-heartbeat.C:
			msg = ": ping\n\n"
		}
		if _, err := fmt.Fprint(w, msg); err != nil || rc.Flush() != nil {
			return
		}
	}
}

type liveState struct {
	Entries map[string]liveEntry `json:"entries"`
	Counts  apiCounts            `json:"counts"`
	// Newer: unread entries in the page's scope fetched after its up_to.
	Newer int `json:"newer"`
}

type liveEntry struct {
	Read    bool `json:"read"`
	Starred bool `json:"starred"`
}

// GET /live/state?ids=1,2&scope=feed&id=10&up_to=<ms>
func (s *Server) handleLiveState(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u == nil {
		apiError(w, http.StatusUnauthorized, "unauthorized", "sign in first")
		return
	}
	q := r.URL.Query()
	var ids []int64
	for _, part := range strings.Split(q.Get("ids"), ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
		if len(ids) >= liveMaxIDs {
			break
		}
	}
	ctx := r.Context()
	states, err := s.feeds.EntryStates(ctx, u, ids)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	ov, err := s.feeds.Overview(ctx, u)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := liveState{
		Entries: map[string]liveEntry{},
		Counts:  apiCounts{Unread: ov.Counts.Unread, Starred: ov.Counts.Starred, Feeds: map[int64]int{}, Folders: map[int64]int{}},
	}
	for id, st := range states {
		out.Entries[strconv.FormatInt(id, 10)] = liveEntry{Read: st.Read, Starred: st.Starred}
	}
	for _, g := range ov.Groups {
		out.Counts.Folders[g.Folder.ID] = g.Unread
		for _, sub := range g.Subscriptions {
			out.Counts.Feeds[sub.FeedID] = sub.Unread
		}
	}
	for _, sub := range ov.Unfiled {
		out.Counts.Feeds[sub.FeedID] = sub.Unread
	}

	if upTo, _ := strconv.ParseInt(q.Get("up_to"), 10, 64); upTo > 0 {
		id, _ := strconv.ParseInt(q.Get("id"), 10, 64)
		f := store.EntryFilter{UnreadOnly: true, MinFetchedAt: time.UnixMilli(upTo)}
		count := true
		switch q.Get("scope") {
		case "feed":
			f.FeedID = id
		case "folder":
			f.FolderID = id
		case "all":
		default:
			count = false // starred: new articles are never starred
		}
		if count {
			if out.Newer, err = s.feeds.CountEntries(ctx, u, f); err != nil {
				s.apiFail(w, r, err)
				return
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
