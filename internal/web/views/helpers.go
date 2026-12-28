package views

import (
	"fmt"
	"time"

	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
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
