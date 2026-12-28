package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	vmail "github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func TestFailingFeedsReport(t *testing.T) {
	ctx := context.Background()
	rec := &vmail.Recorder{}
	a := newTestAccounts(t, rec)
	st := a.store
	u := setupAdmin(t, a)
	cfg := config.Default()
	cfg.Admin.Email = "ops@example.org"
	alerts := NewAlerts(st, rec, cfg, zerolog.Nop())
	sentBefore := len(rec.Sent)

	feed, _, _ := st.GetOrCreateFeed(ctx, "https://down.example/feed")
	unsubscribed, _, _ := st.GetOrCreateFeed(ctx, "https://nobody.example/feed")
	if err := st.Subscribe(ctx, &store.Subscription{UserID: u.ID, FeedID: feed.ID}); err != nil {
		t.Fatal(err)
	}
	fail := func(id int64) {
		for range 3 {
			_ = st.RecordFetch(ctx, store.FetchResult{FeedID: id, FetchedAt: time.Now(), NextFetchAt: time.Now(), Error: "HTTP 500 Internal Server Error"})
		}
	}
	fail(feed.ID)
	fail(unsubscribed.ID)

	if err := alerts.feedReport(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(rec.Sent) != sentBefore+1 {
		t.Fatalf("emails: %d", len(rec.Sent)-sentBefore)
	}
	m := rec.Sent[len(rec.Sent)-1]
	if m.To != "ops@example.org" || !strings.Contains(m.Subject, "1 feed(s) failing") || !strings.Contains(m.Body, "https://down.example/feed") ||
		strings.Contains(m.Body, "nobody.example") || !strings.Contains(m.Body, "HTTP 500") {
		t.Fatalf("email: %+v", m)
	}
	// Same failing set: no new email.
	_ = alerts.feedReport(ctx, time.Now())
	if len(rec.Sent) != sentBefore+1 {
		t.Error("report repeated for an unchanged set")
	}

	// Push credential errors: at most one email a day.
	alerts.PushConfigError(errors.New("401"))
	alerts.PushConfigError(errors.New("401"))
	if len(rec.Sent) != sentBefore+2 {
		t.Errorf("push alerts: %d", len(rec.Sent)-sentBefore-1)
	}
}
