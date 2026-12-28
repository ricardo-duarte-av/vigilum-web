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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/fetcher"
	"github.com/ricardo-duarte-av/vigilum-web/internal/imageproxy"
	"github.com/ricardo-duarte-av/vigilum-web/internal/mail"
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

Configuration is read from the optional YAML file, then VIGILUM_* environment
variables. See config.example.yaml and .env.sample.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vigilum:", err)
		os.Exit(1)
	}
}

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
	}
	if cmd == "version" {
		fmt.Println(version.Version)
		return nil
	}
	if cmd != "serve" && cmd != "migrate" {
		fs.Usage()
		return fmt.Errorf("unknown command %q", cmd)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	log, err := newLogger(cfg.Logging)
	if err != nil {
		return err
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

	key, err := imageProxyKey(ctx, st)
	if err != nil {
		return err
	}
	images, err := imageproxy.New(key, cfg.Images.CacheDir, time.Duration(cfg.Images.CacheDays)*24*time.Hour,
		cfg.Fetcher.AllowPrivate, fetcher.UserAgent(cfg), log)
	if err != nil {
		return err
	}
	go images.Run(ctx)

	// Push notifications arrive in the next milestone; until then new
	// entries are only shown in the reader.
	fetch := fetcher.New(st, cfg, nil, log)
	fetch.SetPrefetcher(images)
	go fetch.Run(ctx)
	feeds := service.NewFeeds(st, fetch, log)

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           web.New(cfg, st, accounts, feeds, images, log),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info().Str("listen", cfg.Server.Listen).Str("public_url", cfg.Server.PublicURL).
			Str("version", version.Version).Msg("Vigilum is starting")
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

// imageProxyKey returns the key that signs image proxy URLs, creating it on
// first start. It lives in the database so URLs stay valid across restarts
// and replicas.
func imageProxyKey(ctx context.Context, st *store.Store) ([]byte, error) {
	const name = "image_proxy_key"
	if v, ok, err := st.GetSetting(ctx, name); err != nil {
		return nil, err
	} else if ok {
		return hex.DecodeString(v)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := st.SetSetting(ctx, name, hex.EncodeToString(key)); err != nil {
		return nil, err
	}
	return key, nil
}
