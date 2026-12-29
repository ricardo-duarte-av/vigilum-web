package web

import (
	"errors"
	"net/http"

	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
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
