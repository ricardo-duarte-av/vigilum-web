package matrix

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// What the web pages show and change: a user's Matrix accounts and rooms
// (Account › Matrix) and the bot's state (Admin › Matrix).

// ErrNotYours means a room or Matrix account isn't the user's.
var ErrNotYours = errors.New("that isn't one of your Matrix rooms or accounts")

// Overview is a user's Matrix side.
type Overview struct {
	BotID string
	Links []string
	Rooms []*RoomView
	// The user's feeds and folders, for choosing what rooms get.
	Feeds   []*store.Subscription
	Folders []*store.Folder
}

// RoomView is one RSS room and what it gets.
type RoomView struct {
	*store.MatrixRoom
	Name    string
	Feeds   []int64 // chosen feeds (none and no folders: all)
	Folders []int64
	Mutes   []int64
}

func (r *RoomView) Limited() bool                 { return len(r.Feeds)+len(r.Folders) > 0 }
func (r *RoomView) HasFeed(feedID int64) bool     { return slices.Contains(r.Feeds, feedID) }
func (r *RoomView) HasFolder(folderID int64) bool { return slices.Contains(r.Folders, folderID) }
func (r *RoomView) Muted(feedID int64) bool       { return slices.Contains(r.Mutes, feedID) }

// Overview returns a user's linked Matrix accounts and RSS rooms.
func (b *Bot) Overview(ctx context.Context, userID int64) (*Overview, error) {
	o := &Overview{BotID: b.cfg.UserID}
	var err error
	if o.Links, err = b.st.MatrixLinks(ctx, userID); err != nil {
		return nil, err
	}
	rooms, err := b.st.MatrixRooms(ctx, userID)
	if err != nil {
		return nil, err
	}
	src, err := b.loadSources(ctx, userID)
	if err != nil {
		return nil, err
	}
	o.Feeds, o.Folders = src.subs, src.folders
	for _, r := range rooms {
		v := &RoomView{MatrixRoom: r, Name: b.roomName(ctx, id.RoomID(r.RoomID))}
		if v.Feeds, v.Folders, err = b.st.MatrixRoomSources(ctx, r.RoomID); err != nil {
			return nil, err
		}
		if v.Mutes, err = b.st.MatrixMutes(ctx, r.RoomID); err != nil {
			return nil, err
		}
		o.Rooms = append(o.Rooms, v)
	}
	return o, nil
}

// roomName is a room's name for people: its name, else "Direct chat" for
// a room of two, else its ID. Asked of the homeserver, briefly.
func (b *Bot) roomName(ctx context.Context, room id.RoomID) string {
	if !b.Ready() {
		return room.String()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var name event.RoomNameEventContent
	if err := b.cli.StateEvent(ctx, room, event.StateRoomName, "", &name); err == nil && strings.TrimSpace(name.Name) != "" {
		return name.Name
	}
	if members, err := b.cli.JoinedMembers(ctx, room); err == nil && len(members.Joined) == 2 {
		return "Direct chat"
	}
	return room.String()
}

// Unlink unlinks one of the user's Matrix accounts (its rooms stop).
func (b *Bot) Unlink(ctx context.Context, userID int64, matrixUser string) error {
	linked, err := b.st.MatrixLinkedUser(ctx, matrixUser)
	if errors.Is(err, store.ErrNotFound) || (err == nil && linked != userID) {
		return ErrNotYours
	} else if err != nil {
		return err
	}
	return b.st.UnlinkMatrix(ctx, matrixUser)
}

// RoomSettings is what the web changes in a room.
type RoomSettings struct {
	Paused, Quiet, Reactions bool
	DigestOver               int
	// Feeds and Folders limit the room (both empty: all feeds).
	Feeds, Folders []int64
	Mutes          []int64
}

// UpdateRoom saves a room's settings, if it is the user's.
func (b *Bot) UpdateRoom(ctx context.Context, userID int64, roomID string, s RoomSettings) error {
	room, err := b.userRoom(ctx, userID, roomID)
	if err != nil {
		return err
	}
	src, err := b.loadSources(ctx, userID)
	if err != nil {
		return err
	}
	// Only the user's own feeds and folders.
	ownFeeds := func(ids []int64) []int64 {
		return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return src.feed(id) == nil })
	}
	folders := slices.DeleteFunc(slices.Clone(s.Folders), func(id int64) bool {
		return !slices.ContainsFunc(src.folders, func(f *store.Folder) bool { return f.ID == id })
	})
	if s.DigestOver < store.DigestNever || s.DigestOver > 1000 {
		s.DigestOver = store.DefaultDigestOver
	}
	room.Paused, room.Quiet, room.Reactions, room.DigestOver = s.Paused, s.Quiet, s.Reactions, s.DigestOver
	if err := b.st.UpdateMatrixRoom(ctx, room); err != nil {
		return err
	}
	if err := b.st.SetMatrixRoomSources(ctx, roomID, ownFeeds(s.Feeds), folders); err != nil {
		return err
	}
	mutes := ownFeeds(s.Mutes)
	old, err := b.st.MatrixMutes(ctx, roomID)
	if err != nil {
		return err
	}
	for _, f := range old {
		if !slices.Contains(mutes, f) {
			if _, err := b.st.SetMatrixMute(ctx, roomID, f, false); err != nil {
				return err
			}
		}
	}
	for _, f := range mutes {
		if _, err := b.st.SetMatrixMute(ctx, roomID, f, true); err != nil {
			return err
		}
	}
	return nil
}

// RemoveRoom stops posting to one of the user's rooms; the bot leaves it.
func (b *Bot) RemoveRoom(ctx context.Context, userID int64, roomID string) error {
	if _, err := b.userRoom(ctx, userID, roomID); err != nil {
		return err
	}
	if err := b.st.DeleteMatrixRoom(ctx, roomID); err != nil {
		return err
	}
	if b.Ready() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		b.notice(ctx, id.RoomID(roomID), "👋 I won't post articles here any more (removed on the Vigilum website). Bye!")
		if _, err := b.cli.LeaveRoom(ctx, id.RoomID(roomID)); err != nil {
			b.log.Warn().Err(err).Str("room_id", roomID).Msg("Leaving a room failed")
		}
	}
	return nil
}

func (b *Bot) userRoom(ctx context.Context, userID int64, roomID string) (*store.MatrixRoom, error) {
	room, err := b.st.MatrixRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && room.UserID != userID) {
		return nil, ErrNotYours
	}
	return room, err
}

// Status is the bot's state, for admins.
type Status struct {
	UserID, Homeserver string
	DeviceID           string
	Running            bool
	// LastError is why the bot last failed to start ("" if it didn't).
	LastError   string
	LastErrorAt time.Time
	// RecoveryKey unlocks the bot's cross-signing keys ("" if none is kept).
	RecoveryKey string
	Counts      store.MatrixCounts
}

// Status reports the bot's state.
func (b *Bot) Status(ctx context.Context) (*Status, error) {
	s := &Status{UserID: b.cfg.UserID, Homeserver: b.cfg.Homeserver, Running: b.Ready()}
	if s.Running {
		s.DeviceID = b.cli.DeviceID.String()
	}
	if e := b.lastErr.Load(); e != nil {
		s.LastError, s.LastErrorAt = e.msg, e.at
	}
	var err error
	if s.RecoveryKey = b.cfg.RecoveryKey; s.RecoveryKey == "" {
		if s.RecoveryKey, _, err = b.st.GetSetting(ctx, settingRecoveryKey); err != nil {
			return nil, err
		}
	}
	if s.Counts, err = b.st.CountMatrix(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// startError is the last start failure.
type startError struct {
	msg string
	at  time.Time
}
