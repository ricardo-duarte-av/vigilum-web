package service

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	vmail "github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	alertInterval       = 24 * time.Hour
	failingFor          = 24 * time.Hour
	failingMinErrors    = 3
	failingFeedsSetting = "alerts_failing_feeds"
)

// Alerts emails the instance's admin address (admin.email) about problems.
// Each kind of alert is sent at most once a day.
type Alerts struct {
	store *store.Store
	mail  vmail.Sender
	cfg   config.Config
	log   zerolog.Logger

	mu   sync.Mutex
	sent map[string]time.Time
}

func NewAlerts(st *store.Store, sender vmail.Sender, cfg config.Config, log zerolog.Logger) *Alerts {
	return &Alerts{store: st, mail: sender, cfg: cfg, log: log.With().Str("component", "alerts").Logger(), sent: map[string]time.Time{}}
}

// Enabled reports whether alerts can be emailed.
func (a *Alerts) Enabled() bool { return a.cfg.Admin.Email != "" && a.mail.Enabled() }

// Send emails an alert unless one with the same key went out in the last
// day. It reports whether the email was sent.
func (a *Alerts) Send(key, subject, body string) bool {
	if !a.Enabled() {
		return false
	}
	a.mu.Lock()
	if last, ok := a.sent[key]; ok && time.Since(last) < alertInterval {
		a.mu.Unlock()
		return false
	}
	a.sent[key] = time.Now()
	a.mu.Unlock()
	a.mail.Send(vmail.Message{To: a.cfg.Admin.Email, Subject: "[Vigilum] " + subject,
		Body: body + "\n\n-- \nVigilum at " + a.cfg.Server.PublicURL + "\n"})
	return true
}

// PushConfigError alerts about push credentials a push service rejected.
func (a *Alerts) PushConfigError(err error) {
	a.Send("push-config", "Push notifications are failing",
		"A push service rejected this server's credentials, so app notifications are not being delivered:\n\n  "+err.Error()+
			"\n\nCheck the FCM service account (VIGILUM_FCM_SERVICE_ACCOUNT_FILE) and that it belongs to the app's Firebase project.")
}

// ConfigError alerts about a configuration problem found at start.
func (a *Alerts) ConfigError(what string, err error) {
	a.Send("config-"+what, "Configuration problem: "+what, "Vigilum started, but "+what+" does not work:\n\n  "+err.Error())
}

// RunFeedReport checks for failing feeds shortly after start and then
// daily, and emails a summary when the set of failing feeds changed.
func (a *Alerts) RunFeedReport(ctx context.Context) {
	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if err := a.feedReport(ctx, time.Now()); err != nil && ctx.Err() == nil {
			a.log.Warn().Err(err).Msg("Failing-feeds report failed")
		}
		timer.Reset(alertInterval)
	}
}

func (a *Alerts) feedReport(ctx context.Context, now time.Time) error {
	feeds, err := a.store.FailingFeeds(ctx, now.Add(-failingFor), failingMinErrors)
	if err != nil {
		return err
	}
	ids := make([]string, len(feeds))
	for i, f := range feeds {
		ids[i] = strconv.FormatInt(f.ID, 10)
	}
	slices.Sort(ids)
	key := strings.Join(ids, ",")
	prev, _, err := a.store.GetSetting(ctx, failingFeedsSetting)
	if err != nil {
		return err
	}
	if key == prev {
		return nil
	}
	if err := a.store.SetSetting(ctx, failingFeedsSetting, key); err != nil {
		return err
	}
	if len(feeds) == 0 || !a.Enabled() {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d subscribed feed(s) have not been fetched successfully for over a day:\n\n", len(feeds))
	for _, f := range feeds {
		title := f.Title
		if title == "" {
			title = f.URL
		}
		since := "never"
		if !f.LastSuccessAt.IsZero() {
			since = f.LastSuccessAt.UTC().Format("2 Jan 2006 15:04 UTC")
		}
		fmt.Fprintf(&b, "- %s\n  %s\n  last success: %s · %d error(s) in a row · %d subscriber(s)\n  last error: %s\n\n",
			title, f.URL, since, f.ErrorCount, f.Subscribers, f.LastError)
	}
	b.WriteString("Vigilum keeps retrying with backoff. You get this email again only when the list changes.")
	a.mail.Send(vmail.Message{To: a.cfg.Admin.Email, Subject: fmt.Sprintf("[Vigilum] %d feed(s) failing", len(feeds)),
		Body: b.String() + "\n\n-- \nVigilum at " + a.cfg.Server.PublicURL + "\n"})
	return nil
}
