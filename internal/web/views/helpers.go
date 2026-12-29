package views

import (
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func adminLabel(isAdmin bool) string {
	if isAdmin {
		return "Remove admin"
	}
	return "Make admin"
}

func boolValue(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func userActionURL(id int64, action string) string {
	return fmt.Sprintf("/admin/users/%d/%s", id, action)
}

func inviteStatus(inv service.InviteRow, nowMs int64) string {
	switch {
	case inv.Used():
		return "used " + inv.UsedAt.Format("2006-01-02")
	case inv.ExpiresAt.UnixMilli() <= nowMs:
		return "expired"
	default:
		return "valid until " + inv.ExpiresAt.Format(time.DateOnly)
	}
}

// --- Reader helpers ---

// readerURL builds the reader link for a scope. view is only added when set
// (the handler remembers it in a cookie).
func readerURL(sc Scope, showAll bool, view string) string {
	v := url.Values{}
	switch sc.Kind {
	case "feed":
		v.Set("feed", strconv.FormatInt(sc.ID, 10))
	case "folder":
		v.Set("folder", strconv.FormatInt(sc.ID, 10))
	case "starred":
		v.Set("starred", "1")
	}
	if showAll {
		v.Set("show", "all")
	}
	if view != "" {
		v.Set("view", view)
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func itemURL(id int64) string { return "/items/" + strconv.FormatInt(id, 10) }
func subURL(id int64) string  { return "/subscriptions/" + strconv.FormatInt(id, 10) }

// liveUpTo is the time after which fetched articles count as new for the
// page: the newest shown, or now when the list is empty.
func liveUpTo(d ReaderData) int64 {
	if d.UpTo > 0 {
		return d.UpTo
	}
	return d.Now
}

func starLabel(starred bool) string {
	if starred {
		return "Unstar"
	}
	return "Star"
}

func readLabel(read bool) string {
	if read {
		return "Mark as unread"
	}
	return "Mark as read"
}

func isoTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func longTime(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") }

// relTime is a short relative time like "5 min" or "3 d", then a date.
func relTime(t time.Time, nowMs int64) string {
	d := time.UnixMilli(nowMs).Sub(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h"
	case d < 7*24*time.Hour:
		return strconv.Itoa(int(d.Hours()/24)) + " d"
	case t.Year() == time.UnixMilli(nowMs).Year():
		return t.Format("2 Jan")
	default:
		return t.Format("2 Jan 2006")
	}
}

func initial(s string) string {
	if rest, ok := strings.CutPrefix(s, "The "); ok && rest != "" {
		s = rest
	}
	for _, r := range s {
		return strings.ToUpper(string(r))
	}
	return "·"
}

// hasImage reports whether the article content already shows an image (the
// feed's lead image is often the same picture at another size).
func hasImage(content string) bool {
	return strings.Contains(content, "<img") || strings.Contains(content, "<picture")
}

func isAudio(t string) bool { return strings.HasPrefix(t, "audio/") }
func isVideo(t string) bool { return strings.HasPrefix(t, "video/") }

func enclosureLabel(e store.Enclosure) string {
	name := e.URL
	if u, err := url.Parse(e.URL); err == nil {
		name = path.Base(u.Path)
	}
	if e.Length > 0 {
		return fmt.Sprintf("%s (%.1f MB)", name, float64(e.Length)/1e6)
	}
	return name
}

func feedStatus(f *store.Feed, nowMs int64) string {
	switch {
	case f.LastFetchedAt.IsZero():
		return "Waiting for first fetch"
	case f.ErrorCount > 0:
		return fmt.Sprintf("Failing (%d×)", f.ErrorCount)
	case relTime(f.LastSuccessAt, nowMs) == "now":
		return "Updated just now"
	default:
		return "Updated " + relTime(f.LastSuccessAt, nowMs) + " ago"
	}
}

// pushLabel describes an app's push registration.
func pushLabel(kind string) string {
	switch kind {
	case "fcm":
		return "Notifications: FCM"
	case "unifiedpush":
		return "Notifications: UnifiedPush"
	}
	return "No push notifications"
}

func id64(id int64) string { return strconv.FormatInt(id, 10) }

// digestOver is the number shown in a room's digest field.
func digestOver(over int) string {
	if over <= 0 {
		return strconv.Itoa(store.DefaultDigestOver)
	}
	return strconv.Itoa(over)
}

// roomFeedsSummary says what a room gets, in a few words.
func roomFeedsSummary(r *matrix.RoomView) string {
	s := "all"
	if r.Limited() {
		s = "only " + strconv.Itoa(len(r.Feeds)) + " feeds and " + strconv.Itoa(len(r.Folders)) + " folders"
	}
	if len(r.Mutes) > 0 {
		s += ", " + strconv.Itoa(len(r.Mutes)) + " muted"
	}
	return s
}
