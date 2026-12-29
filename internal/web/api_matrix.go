package web

import (
	"errors"
	"net/http"

	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
)

// The Matrix bot in the API: the user's linked accounts and rooms (as on
// Account › Matrix) and, for admins, the bot's state without its recovery
// key, which stays on the web.

type apiMatrix struct {
	Enabled bool            `json:"enabled"`
	BotID   string          `json:"bot_id,omitempty"`
	Links   []string        `json:"links"`
	Rooms   []apiMatrixRoom `json:"rooms"`
}

type apiMatrixRoom struct {
	RoomID     string  `json:"room_id"`
	Name       string  `json:"name"`
	MatrixUser string  `json:"matrix_user"`
	Paused     bool    `json:"paused"`
	Quiet      bool    `json:"quiet"`
	Reactions  bool    `json:"reactions"`
	DigestOver int     `json:"digest_over"`
	FeedIDs    []int64 `json:"feed_ids"`
	FolderIDs  []int64 `json:"folder_ids"`
	MutedIDs   []int64 `json:"muted_feed_ids"`
}

type apiMatrixRoomPut struct {
	Paused     bool    `json:"paused"`
	Quiet      bool    `json:"quiet"`
	Reactions  bool    `json:"reactions"`
	DigestOver int     `json:"digest_over"`
	FeedIDs    []int64 `json:"feed_ids"`
	FolderIDs  []int64 `json:"folder_ids"`
	MutedIDs   []int64 `json:"muted_feed_ids"`
}

type apiMatrixStatus struct {
	UserID      string `json:"user_id"`
	Homeserver  string `json:"homeserver"`
	DeviceID    string `json:"device_id,omitempty"`
	Running     bool   `json:"running"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt int64  `json:"last_error_at,omitempty"`
	Users       int    `json:"users"`
	Links       int    `json:"links"`
	Rooms       int    `json:"rooms"`
	Posts       int    `json:"posts"`
}

func orEmpty(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

func (s *Server) apiMatrix(w http.ResponseWriter, r *http.Request) {
	out := apiMatrix{Links: []string{}, Rooms: []apiMatrixRoom{}}
	if s.matrix == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	o, err := s.matrix.Overview(r.Context(), currentUser(r).ID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out.Enabled, out.BotID = true, o.BotID
	if o.Links != nil {
		out.Links = o.Links
	}
	for _, room := range o.Rooms {
		out.Rooms = append(out.Rooms, apiMatrixRoom{
			RoomID: room.RoomID, Name: room.Name, MatrixUser: room.MatrixUser,
			Paused: room.Paused, Quiet: room.Quiet, Reactions: room.Reactions, DigestOver: room.DigestOver,
			FeedIDs: orEmpty(room.Feeds), FolderIDs: orEmpty(room.Folders), MutedIDs: orEmpty(room.Mutes),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// matrixDone answers a change: 204, 404 for what isn't the user's or when
// there is no bot.
func (s *Server) matrixDone(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, matrix.ErrNotYours) {
		apiError(w, http.StatusNotFound, "not_found", err.Error())
		return
	} else if err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) noMatrix(w http.ResponseWriter) bool {
	if s.matrix == nil {
		apiError(w, http.StatusNotFound, "not_found", "this server runs no Matrix bot")
		return true
	}
	return false
}

func (s *Server) apiMatrixUnlink(w http.ResponseWriter, r *http.Request) {
	if s.noMatrix(w) {
		return
	}
	s.matrixDone(w, r, s.matrix.Unlink(r.Context(), currentUser(r).ID, r.PathValue("user")))
}

func (s *Server) apiMatrixUpdateRoom(w http.ResponseWriter, r *http.Request) {
	if s.noMatrix(w) {
		return
	}
	var b apiMatrixRoomPut
	if !decodeJSON(w, r, &b) {
		return
	}
	s.matrixDone(w, r, s.matrix.UpdateRoom(r.Context(), currentUser(r).ID, r.PathValue("room"), matrix.RoomSettings{
		Paused: b.Paused, Quiet: b.Quiet, Reactions: b.Reactions, DigestOver: b.DigestOver,
		Feeds: b.FeedIDs, Folders: b.FolderIDs, Mutes: b.MutedIDs,
	}))
}

func (s *Server) apiMatrixRemoveRoom(w http.ResponseWriter, r *http.Request) {
	if s.noMatrix(w) {
		return
	}
	s.matrixDone(w, r, s.matrix.RemoveRoom(r.Context(), currentUser(r).ID, r.PathValue("room")))
}

func (s *Server) apiAdminMatrix(w http.ResponseWriter, r *http.Request) {
	if !currentUser(r).IsAdmin {
		apiError(w, http.StatusForbidden, "forbidden", "only admins can see this")
		return
	}
	if s.noMatrix(w) {
		return
	}
	st, err := s.matrix.Status(r.Context())
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := apiMatrixStatus{
		UserID: st.UserID, Homeserver: st.Homeserver, DeviceID: st.DeviceID, Running: st.Running,
		LastError: st.LastError, Users: st.Counts.Users, Links: st.Counts.Links, Rooms: st.Counts.Rooms, Posts: st.Counts.Posts,
	}
	if !st.LastErrorAt.IsZero() {
		out.LastErrorAt = ms(st.LastErrorAt)
	}
	writeJSON(w, http.StatusOK, out)
}
