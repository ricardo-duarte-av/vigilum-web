// Package live tells a user's open pages (and later apps) that something
// changed, so they can refresh what they show. Events carry no data: a
// listener asks for the current state, which stays right even if it missed
// events. The hub lives in memory: with several server instances, each only
// sees changes made through itself.
package live

import (
	"errors"
	"sync"
)

// Kinds of events.
const (
	// Changed: read/star state, subscriptions or folders changed.
	Changed = "changed"
	// New: new articles were fetched.
	New = "new"
)

// MaxPerUser bounds a user's simultaneous listeners (open tabs).
const MaxPerUser = 32

var (
	ErrTooMany = errors.New("too many live connections")
	ErrClosed  = errors.New("shutting down")
)

type listener struct{ ch chan string }

// Hub fans events out to each user's listeners.
type Hub struct {
	mu     sync.Mutex
	users  map[int64]map[*listener]struct{}
	closed bool
}

func NewHub() *Hub { return &Hub{users: map[int64]map[*listener]struct{}{}} }

// Subscribe registers a listener for userID. The channel is closed when the
// hub shuts down; call cancel when done.
func (h *Hub) Subscribe(userID int64) (events <-chan string, cancel func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, ErrClosed
	}
	ls := h.users[userID]
	if len(ls) >= MaxPerUser {
		return nil, nil, ErrTooMany
	}
	if ls == nil {
		ls = map[*listener]struct{}{}
		h.users[userID] = ls
	}
	l := &listener{ch: make(chan string, 4)}
	ls[l] = struct{}{}
	var once sync.Once
	return l.ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if ls, ok := h.users[userID]; ok {
				if _, ok := ls[l]; ok {
					delete(ls, l)
					close(l.ch)
				}
				if len(ls) == 0 {
					delete(h.users, userID)
				}
			}
		})
	}, nil
}

// Publish tells userID's listeners about a change. It never blocks: a
// listener that already has events waiting will refresh anyway.
func (h *Hub) Publish(userID int64, kind string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for l := range h.users[userID] {
		select {
		case l.ch <- kind:
		default:
		}
	}
}

// PublishMany sends kind to each user.
func (h *Hub) PublishMany(userIDs []int64, kind string) {
	for _, id := range userIDs {
		h.Publish(id, kind)
	}
}

// Listeners is how many listeners userID has.
func (h *Hub) Listeners(userID int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.users[userID])
}

// Close ends every listener's channel, so streams return on shutdown.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for _, ls := range h.users {
		for l := range ls {
			close(l.ch)
		}
	}
	h.users = map[int64]map[*listener]struct{}{}
}
