// Command vigilum runs the Vigilum RSS reader server.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/imageproxy"
	"github.com/ricardo-duarte-av/vigilum-web/internal/live"
	"github.com/ricardo-duarte-av/vigilum-web/internal/mail"
	"github.com/ricardo-duarte-av/vigilum-web/internal/matrix"
	"github.com/ricardo-duarte-av/vigilum-web/internal/push"
	"github.com/ricardo-duarte-av/vigilum-web/internal/safehttp"
	"github.com/ricardo-duarte-av/vigilum-web/internal/sample"
	"github.com/ricardo-duarte-av/vigilum-web/internal/service"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
	"github.com/ricardo-duarte-av/vigilum-web/internal/version"
	"github.com/ricardo-duarte-av/vigilum-web/internal/web"
)

const usage = `Usage: vigilum [-config FILE] <command>

Commands:
  serve     run the server (default); applies database migrations first
  migrate   apply database migrations and exit
  version   print the version

Configuration is read from the YAML file (-config, VIGILUM_CONFIG, or else
config.yaml in the working directory if present), then VIGILUM_* environment
variables. Flags may come before or after the command. See config.example.yaml
and .env.sample.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vigilum:", err)
		os.Exit(1)
	}
}

// defaultConfigFile is read from the working directory when no config file
// is given.
const defaultConfigFile = "config.yaml"

func run(args []string) error {
	fs := flag.NewFlagSet("vigilum", flag.ContinueOnError)
	fs.Usage = func() { _, _ = fmt.Fprint(fs.Output(), usage) }
	configPath := fs.String("config", os.Getenv("VIGILUM_CONFIG"), "path to config.yaml (optional)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmd := "serve"
	if fs.NArg() > 0 {
		cmd = fs.Arg(0)
		// Flags may also follow the command ("serve -config x").
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			fs.Usage()
			return fmt.Errorf("unexpected argument %q", fs.Arg(0))
		}
	}
	if cmd == "version" {
		fmt.Println(version.Version)
		return nil
	}
	if cmd != "serve" && cmd != "migrate" {
		fs.Usage()
		return fmt.Errorf("unknown command %q", cmd)
	}

	// Without -config or VIGILUM_CONFIG, use config.yaml in the working
	// directory (/data in the Docker image) if there is one.
	path := *configPath
	if path == "" {
		if _, err := os.Stat(defaultConfigFile); err == nil {
			path = defaultConfigFile
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	log, err := newLogger(cfg.Logging)
	if err != nil {
		return err
	}
	if path != "" {
		abs, _ := filepath.Abs(path)
		log.Info().Str("file", abs).Msg("Loaded configuration file")
	} else {
		log.Info().Msg("No configuration file; using defaults and VIGILUM_* environment variables")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(cfg.Database, log)
	if err != nil {
		return err
	}
	defer func() {
		if err := st.Close(); err != nil {
			log.Warn().Err(err).Msg("Closing database failed")
		}
	}()
	if err := st.Upgrade(ctx); err != nil {
		return err
	}
	if cmd == "migrate" {
		log.Info().Msg("Database is up to date")
		return nil
	}
	return serve(ctx, cfg, st, log)
}

func serve(ctx context.Context, cfg config.Config, st *store.Store, log zerolog.Logger) error {
	sender, err := mail.New(cfg.SMTP, log)
	if err != nil {
		return err
	}
	if !sender.Enabled() {
		log.Warn().Msg("SMTP is not configured: email verification and password reset by email are off")
	}
	if !strings.HasPrefix(cfg.Server.PublicURL, "https://") {
		log.Warn().Str("public_url", cfg.Server.PublicURL).Msg("Public URL is not https: session cookies are not marked Secure")
	}
	accounts := service.NewAccounts(st, sender, cfg, log)
	if err := accounts.LogSetupInstructions(ctx); err != nil {
		return err
	}
	go accounts.RunCleanup(ctx)
	alerts := service.NewAlerts(st, sender, cfg, log)
	if cfg.Admin.Email == "" || !sender.Enabled() {
		log.Info().Msg("Admin alert emails are off (they need SMTP and VIGILUM_ADMIN_EMAIL)")
	}
	go alerts.RunFeedReport(ctx)
	apps := service.NewApps(st, log)
	go apps.RunCleanup(ctx)

	key, err := storedKey(ctx, st, "image_proxy_key", func() ([]byte, error) { return randomBytes(32) })
	if err != nil {
		return err
	}
	images, err := imageproxy.New(key, cfg.Images.CacheDir, time.Duration(cfg.Images.CacheDays)*24*time.Hour,
		cfg.Fetcher.AllowPrivate, fetcher.UserAgent(cfg), log)
	if err != nil {
		return err
	}
	go images.Run(ctx)

	notifier, err := newNotifier(ctx, cfg, st, images, alerts, log)
	if err != nil {
		return err
	}
	go notifier.Run(ctx)

	var bot *matrix.Bot
	if cfg.Matrix.Enabled() {
		pickleKey := []byte(cfg.Matrix.PickleKey)
		if len(pickleKey) == 0 {
			if pickleKey, err = storedKey(ctx, st, "matrix_pickle_key", func() ([]byte, error) { return randomBytes(32) }); err != nil {
				return err
			}
		}
		bot = matrix.New(cfg.Matrix, cfg.Server.PublicURL, st, pickleKey, log.With().Str("component", "matrix").Logger())
		bot.Images = images
	} else {
		log.Info().Msg("Matrix bot is off (it needs VIGILUM_MATRIX_HOMESERVER, VIGILUM_MATRIX_USER_ID and VIGILUM_MATRIX_PASSWORD)")
	}

	var sampleFeed http.Handler
	if cfg.Fetcher.SampleFeed {
		sf := sample.New(cfg.Server.PublicURL, time.Now())
		sampleFeed = sf.Handler()
		// The fetcher and image proxy get it without the network.
		base, err := url.Parse(sf.URL())
		if err != nil {
			return err
		}
		safehttp.ServeLocally(base, sampleFeed)
		log.Info().Str("url", sf.URL()).Msg("Sample feed on: subscribe to this address to test the readers")
	}

	hub := live.NewHub()
	var newEntries fetcher.Notifier = notifier
	if bot != nil {
		newEntries = fetcher.Notifiers{notifier, bot}
	}
	fetch := fetcher.New(st, cfg, newEntries, log)
	fetch.SetPrefetcher(images)
	fetch.SetObserver(func(users []int64) { hub.PublishMany(users, live.New) })
	go fetch.Run(ctx)
	feeds := service.NewFeeds(st, fetch, log)
	feeds.OnChange = func(userID int64) {
		notifier.ReadChanged(userID)
		if bot != nil {
			bot.EntriesChanged(userID)
		}
	}
	if bot != nil {
		bot.Feeds = feeds
		go bot.Run(ctx)
	}
	feeds.SetLive(hub)

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           web.New(cfg, web.Deps{DB: st, Accounts: accounts, Feeds: feeds, Apps: apps, Images: images, Push: notifier, Live: hub, Sample: sampleFeed, Matrix: matrixLinker(bot)}, log),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Open event streams end on shutdown instead of holding it up.
	srv.RegisterOnShutdown(hub.Close)
	errCh := make(chan error, 1)
	go func() {
		log.Info().Str("listen", cfg.Server.Listen).Str("public_url", cfg.Server.PublicURL).
			Str("version", version.Version).Str("database", cfg.Database.Type).
			Bool("sso", cfg.OIDC.Enabled()).Bool("smtp", sender.Enabled()).
			Str("fcm_project", notifier.FCMProjectID()).Bool("unifiedpush", notifier.UnifiedPushEnabled()).
			Msg("Vigilum is starting")
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info().Msg("Shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newLogger(cfg config.LoggingConfig) (zerolog.Logger, error) {
	level, err := zerolog.ParseLevel(strings.ToLower(cfg.Level))
	if err != nil {
		return zerolog.Logger{}, fmt.Errorf("logging.level: %w", err)
	}
	var log zerolog.Logger
	switch cfg.Format {
	case "pretty":
		log = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.DateTime})
	case "json", "":
		log = zerolog.New(os.Stderr)
	default:
		return zerolog.Logger{}, fmt.Errorf("logging.format must be json or pretty, got %q", cfg.Format)
	}
	return log.Level(level).With().Timestamp().Logger(), nil
}

// storedKey returns a secret kept in the settings table, creating it on
// first start, so it survives restarts and is shared by replicas.
func storedKey(ctx context.Context, st *store.Store, name string, gen func() ([]byte, error)) ([]byte, error) {
	if v, ok, err := st.GetSetting(ctx, name); err != nil {
		return nil, err
	} else if ok {
		return hex.DecodeString(v)
	}
	key, err := gen()
	if err != nil {
		return nil, err
	}
	if err := st.SetSetting(ctx, name, hex.EncodeToString(key)); err != nil {
		return nil, err
	}
	return key, nil
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := rand.Read(b)
	return b, err
}

// newNotifier sets up push delivery: UnifiedPush always (with a VAPID key
// kept in the database), FCM when a service account is configured. An
// unusable FCM configuration is logged and emailed to the admin, and the
// server runs without FCM.
func newNotifier(ctx context.Context, cfg config.Config, st *store.Store, images *imageproxy.Proxy, alerts *service.Alerts, log zerolog.Logger) (*push.Notifier, error) {
	vapidKey, err := storedKey(ctx, st, "vapid_key", push.NewVAPIDKey)
	if err != nil {
		return nil, err
	}
	subject := cfg.Server.PublicURL
	if !strings.HasPrefix(subject, "https://") && cfg.Admin.Email != "" {
		subject = "mailto:" + cfg.Admin.Email
	}
	vapid, err := push.NewVAPID(vapidKey, subject)
	if err != nil {
		return nil, fmt.Errorf("loading VAPID key: %w", err)
	}
	up := push.NewUnifiedPush(vapid, cfg.Push.AllowPrivate, fetcher.UserAgent(cfg))

	var fcm *push.FCM
	if cfg.FCM.Enabled() {
		sa, err := push.LoadServiceAccount(cfg.FCM.ServiceAccountFile)
		if err != nil {
			log.Error().Err(err).Msg("FCM is configured but unusable; continuing without FCM")
			alerts.ConfigError("FCM", err)
		} else {
			fcm = push.NewFCM(sa)
			log.Info().Str("project_id", sa.ProjectID).Msg("FCM push enabled")
		}
	}
	n := push.NewNotifier(st, fcm, up, images, log)
	n.OnConfigError = alerts.PushConfigError
	return n, nil
}

// matrixLinker keeps a nil bot a nil interface for the web server.
func matrixLinker(bot *matrix.Bot) web.MatrixLinker {
	if bot == nil {
		return nil
	}
	return bot
}
