package web

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web/views"
)

// GET /link/matrix?code=…: the page that confirms !login's link.
func (s *Server) handleMatrixLinkForm(w http.ResponseWriter, r *http.Request) {
	if s.matrix == nil {
		s.notFound(w, r)
		return
	}
	code := r.URL.Query().Get("code")
	matrixUser, err := s.matrix.PendingLink(r.Context(), code)
	if err != nil {
		s.matrixLinkError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, views.MatrixLinkPage(s.shell(w, r, "Link your Matrix account"), views.MatrixLinkData{
		MatrixUser: matrixUser, Email: currentUser(r).Email, Code: code,
	}))
}

// POST /link/matrix: link (or cancel).
func (s *Server) handleMatrixLink(w http.ResponseWriter, r *http.Request) {
	if s.matrix == nil {
		s.notFound(w, r)
		return
	}
	if r.PostFormValue("decision") != "link" {
		s.render(w, r, http.StatusOK, views.Message(s.shell(w, r, "Not linked"), "Not linked",
			"Nothing was linked. You can close this page.", "/", "Go to Vigilum"))
		return
	}
	matrixUser, err := s.matrix.CompleteLink(r.Context(), currentUser(r).ID, r.PostFormValue("code"))
	if err != nil {
		s.matrixLinkError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, views.Message(s.shell(w, r, "Linked"), "Linked",
		matrixUser+" is now linked to your Vigilum account, and the room you asked from will get your new articles. You can go back to your Matrix client.",
		"/", "Go to Vigilum"))
}

func (s *Server) matrixLinkError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, matrix.ErrLinkCode) {
		s.render(w, r, http.StatusNotFound, views.Message(s.shell(w, r, "Link expired"), "This link has expired",
			"It was already used, or it is more than 10 minutes old. Send !login to the bot again for a new one.", "/", "Go to Vigilum"))
		return
	}
	s.serverError(w, r, err)
}

// GET /account/matrix: the user's linked Matrix accounts and RSS rooms.
func (s *Server) handleAccountMatrix(w http.ResponseWriter, r *http.Request) {
	d := views.AccountMatrixData{Enabled: s.matrix != nil}
	if s.matrix != nil {
		o, err := s.matrix.Overview(r.Context(), currentUser(r).ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Overview = o
	}
	s.render(w, r, http.StatusOK, views.AccountMatrixPage(s.shell(w, r, "Matrix"), d))
}

// POST /account/matrix/unlink
func (s *Server) handleMatrixUnlink(w http.ResponseWriter, r *http.Request) {
	if s.matrix == nil {
		s.notFound(w, r)
		return
	}
	who := r.PostFormValue("matrix_user")
	s.afterMatrix(w, r, s.matrix.Unlink(r.Context(), currentUser(r).ID, who), who+" is unlinked: its rooms no longer get your articles.")
}

// POST /account/matrix/room: save a room's settings, or remove it.
func (s *Server) handleMatrixRoom(w http.ResponseWriter, r *http.Request) {
	if s.matrix == nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad form", http.StatusBadRequest)
		return
	}
	ctx, user, room := r.Context(), currentUser(r), r.PostForm.Get("room")
	if r.PostForm.Get("action") == "remove" {
		s.afterMatrix(w, r, s.matrix.RemoveRoom(ctx, user.ID, room), "The bot stopped posting there, and left the room.")
		return
	}
	settings := matrix.RoomSettings{
		Paused:    r.PostForm.Get("paused") != "",
		Quiet:     r.PostForm.Get("quiet") != "",
		Reactions: r.PostForm.Get("reactions") != "",
		Mutes:     formIDs(r.PostForm["mute"]),
	}
	switch r.PostForm.Get("digest_mode") {
	case "always":
		settings.DigestOver = 0
	case "never":
		settings.DigestOver = store.DigestNever
	default:
		n, err := strconv.Atoi(r.PostForm.Get("digest_over"))
		if err != nil || n < 1 {
			n = store.DefaultDigestOver
		}
		settings.DigestOver = n
	}
	if r.PostForm.Get("sources") == "only" {
		settings.Feeds, settings.Folders = formIDs(r.PostForm["feed"]), formIDs(r.PostForm["folder"])
	}
	s.afterMatrix(w, r, s.matrix.UpdateRoom(ctx, user.ID, room, settings), "Room settings saved.")
}

func (s *Server) afterMatrix(w http.ResponseWriter, r *http.Request, err error, ok string) {
	if errors.Is(err, matrix.ErrNotYours) {
		s.notFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, ok, false)
	http.Redirect(w, r, "/account/matrix", http.StatusSeeOther)
}

func formIDs(values []string) []int64 {
	var out []int64
	for _, v := range values {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// GET /admin/matrix: the bot's state.
func (s *Server) handleAdminMatrix(w http.ResponseWriter, r *http.Request) {
	var st *matrix.Status
	if s.matrix != nil {
		var err error
		if st, err = s.matrix.Status(r.Context()); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, views.AdminMatrixPage(s.shell(w, r, "Admin · Matrix"), st, time.Now()))
}
