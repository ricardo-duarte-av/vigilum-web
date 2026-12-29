// Package config loads Vigilum's configuration: built-in defaults, then an
// optional YAML file, then VIGILUM_* environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/util/dbutil"
	"gopkg.in/yaml.v3"
)

type RegistrationMode string

const (
	RegistrationOpen   RegistrationMode = "open"
	RegistrationInvite RegistrationMode = "invite"
	RegistrationClosed RegistrationMode = "closed"
)

type Config struct {
	Server       ServerConfig     `yaml:"server"`
	Database     dbutil.Config    `yaml:"database"`
	Logging      LoggingConfig    `yaml:"logging"`
	Registration RegistrationMode `yaml:"registration"`
	OIDC         OIDCConfig       `yaml:"oidc"`
	SMTP         SMTPConfig       `yaml:"smtp"`
	Admin        AdminConfig      `yaml:"admin"`
	FCM          FCMConfig        `yaml:"fcm"`
	Fetcher      FetcherConfig    `yaml:"fetcher"`
	Images       ImagesConfig     `yaml:"images"`
	Push         PushConfig       `yaml:"push"`
	Matrix       MatrixConfig     `yaml:"matrix"`
}

type ServerConfig struct {
	// Listen is the address the HTTP server binds to.
	Listen string `yaml:"listen"`
	// PublicURL is the externally visible base URL, e.g. https://vigilum.example.org.
	PublicURL string `yaml:"public_url"`
	// TrustProxy makes Vigilum take the client IP from X-Forwarded-For
	// (last entry). Enable only behind a reverse proxy that sets it.
	TrustProxy bool `yaml:"trust_proxy"`
	// SetupToken, if set, is the token required to create the first admin.
	// Otherwise a random one is generated and logged at startup.
	SetupToken string `yaml:"setup_token"`
}

type LoggingConfig struct {
	Level string `yaml:"level"`
	// Format is "json" or "pretty".
	Format string `yaml:"format"`
}

type OIDCConfig struct {
	Issuer       string `yaml:"issuer"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	ButtonLabel  string `yaml:"button_label"`
	// AutoRegister creates a Vigilum account on first SSO sign-in, whatever
	// the registration mode. Control who may sign in at the provider.
	AutoRegister bool `yaml:"auto_register"`
}

func (o OIDCConfig) Enabled() bool { return o.Issuer != "" }

type SMTPConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	From     string `yaml:"from"`
	// Security is "starttls", "tls" or "none".
	Security string `yaml:"security"`
}

func (s SMTPConfig) Enabled() bool { return s.Host != "" }

type AdminConfig struct {
	// Email receives admin alerts.
	Email string `yaml:"email"`
}

type FCMConfig struct {
	// ServiceAccountFile is the path to the Firebase service-account JSON.
	ServiceAccountFile string `yaml:"service_account_file"`
}

func (f FCMConfig) Enabled() bool { return f.ServiceAccountFile != "" }

type FetcherConfig struct {
	Interval time.Duration `yaml:"interval"`
	Workers  int           `yaml:"workers"`
	// AllowPrivate lets users subscribe to feeds on private, loopback and
	// link-local addresses (e.g. a LAN service). Off by default, so users
	// cannot make the server probe its own network.
	AllowPrivate bool `yaml:"allow_private"`
	// SampleFeed serves a feed of test articles at <public_url>/sample/,
	// covering everything the readers render; made afresh on every start.
	SampleFeed bool `yaml:"sample_feed"`
}

// PushConfig controls UnifiedPush delivery (FCM is configured under fcm).
type PushConfig struct {
	// AllowPrivate lets apps register UnifiedPush endpoints on private
	// addresses (e.g. an ntfy server on the LAN). Off by default, so users
	// cannot make the server post to its own network.
	AllowPrivate bool `yaml:"allow_private"`
}

// MatrixConfig sets up the Matrix bot, a plain account that posts users'
// new articles to their rooms (end-to-end encrypted).
type MatrixConfig struct {
	// Homeserver is the client-server API base URL, e.g. https://example.org.
	Homeserver string `yaml:"homeserver"`
	// UserID is the bot's account, e.g. @vigilum:example.org.
	UserID string `yaml:"user_id"`
	// Password logs the bot in at every start (keeping its device) and sets
	// up cross-signing the first time.
	Password string `yaml:"password"`
	// PickleKey encrypts the bot's keys in the database. Generated and kept
	// in the database when empty.
	PickleKey string `yaml:"pickle_key"`
	// RecoveryKey verifies the bot's device when its cross-signing was set
	// up elsewhere. Vigilum keeps the one it makes itself.
	RecoveryKey string `yaml:"recovery_key"`
}

// Enabled reports whether the bot is configured.
func (m MatrixConfig) Enabled() bool { return m.Homeserver != "" && m.UserID != "" }

// ImagesConfig controls the image proxy, which serves article images and
// feed icons through Vigilum.
type ImagesConfig struct {
	// CacheDir holds downloaded images and thumbnails. Relative paths are
	// relative to the working directory (/data in the Docker image).
	CacheDir string `yaml:"cache_dir"`
	// CacheDays removes cached images not used for this many days.
	CacheDays int `yaml:"cache_days"`
}

// Default returns the built-in defaults.
func Default() Config {
	return Config{
		Server: ServerConfig{Listen: ":8080", PublicURL: "http://localhost:8080"},
		Database: dbutil.Config{PoolConfig: dbutil.PoolConfig{
			Type:         "sqlite3-fk-wal",
			URI:          "file:vigilum.db?_txlock=immediate",
			MaxOpenConns: 5,
			MaxIdleConns: 2,
		}},
		Logging:      LoggingConfig{Level: "info", Format: "json"},
		Registration: RegistrationClosed,
		OIDC:         OIDCConfig{ButtonLabel: "Sign in with SSO", AutoRegister: true},
		SMTP:         SMTPConfig{Port: 587, Security: "starttls"},
		Fetcher:      FetcherConfig{Interval: 30 * time.Minute, Workers: 8},
		Images:       ImagesConfig{CacheDir: "cache/images", CacheDays: 30},
	}
}

// Load builds the configuration. path may be empty, in which case only
// defaults and environment variables are used.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("reading config file: %w", err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing config file: %w", err)
		}
	}
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return cfg, err
	}
	normalizeDatabase(&cfg.Database)
	return cfg, cfg.Validate()
}

// normalizeDatabase maps friendly type names to the driver names dbutil uses.
func normalizeDatabase(db *dbutil.Config) {
	switch strings.ToLower(db.Type) {
	case "sqlite", "sqlite3":
		db.Type = "sqlite3-fk-wal"
	case "postgresql":
		db.Type = "postgres"
	}
	if db.Type == "sqlite3-fk-wal" && db.MaxOpenConns == 0 {
		db.MaxOpenConns = 5
	}
}

func (c Config) Validate() error {
	var errs []error
	if u, err := url.Parse(c.Server.PublicURL); err != nil || u.Scheme == "" || u.Host == "" {
		errs = append(errs, fmt.Errorf("server.public_url must be an absolute URL, got %q", c.Server.PublicURL))
	}
	switch c.Registration {
	case RegistrationOpen, RegistrationInvite, RegistrationClosed:
	default:
		errs = append(errs, fmt.Errorf("registration must be open, invite or closed, got %q", c.Registration))
	}
	if _, err := dbutil.ParseDialect(c.Database.Type); err != nil {
		errs = append(errs, fmt.Errorf("database.type: %w", err))
	}
	if c.Database.URI == "" {
		errs = append(errs, errors.New("database.uri is required"))
	}
	if c.Server.SetupToken != "" && len(c.Server.SetupToken) < 16 {
		errs = append(errs, errors.New("server.setup_token must be at least 16 characters"))
	}
	if c.OIDC.Enabled() && c.OIDC.ClientID == "" {
		errs = append(errs, errors.New("oidc.client_id is required when oidc.issuer is set"))
	}
	switch c.SMTP.Security {
	case "starttls", "tls", "none":
	default:
		errs = append(errs, fmt.Errorf("smtp.security must be starttls, tls or none, got %q", c.SMTP.Security))
	}
	if c.Fetcher.Interval < time.Minute {
		errs = append(errs, errors.New("fetcher.interval must be at least 1m"))
	}
	if c.Fetcher.Workers < 1 {
		errs = append(errs, errors.New("fetcher.workers must be at least 1"))
	}
	if c.Images.CacheDir == "" {
		errs = append(errs, errors.New("images.cache_dir must be set"))
	}
	if c.Images.CacheDays < 1 {
		errs = append(errs, errors.New("images.cache_days must be at least 1"))
	}
	if c.Matrix.Enabled() {
		if u, err := url.Parse(c.Matrix.Homeserver); err != nil || u.Scheme == "" || u.Host == "" {
			errs = append(errs, fmt.Errorf("matrix.homeserver must be an absolute URL, got %q", c.Matrix.Homeserver))
		}
		if !strings.HasPrefix(c.Matrix.UserID, "@") || !strings.Contains(c.Matrix.UserID, ":") {
			errs = append(errs, fmt.Errorf("matrix.user_id must look like @bot:example.org, got %q", c.Matrix.UserID))
		}
		if c.Matrix.Password == "" {
			errs = append(errs, errors.New("matrix.password is required when the Matrix bot is configured"))
		}
	}
	return errors.Join(errs...)
}

type lookupFunc func(string) (string, bool)

// applyEnv overrides config fields from VIGILUM_* variables. Every variable
// can also be given as VIGILUM_X_FILE, naming a file that holds the value
// (useful for Docker secrets).
func applyEnv(cfg *Config, lookup lookupFunc) error {
	str := func(name string, dst *string) error {
		v, ok, err := envValue(lookup, name)
		if ok {
			*dst = v
		}
		return err
	}
	num := func(name string, dst *int) error {
		v, ok, err := envValue(lookup, name)
		if err != nil || !ok {
			return err
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		*dst = n
		return nil
	}
	dur := func(name string, dst *time.Duration) error {
		v, ok, err := envValue(lookup, name)
		if err != nil || !ok {
			return err
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		*dst = d
		return nil
	}
	boolean := func(name string, dst *bool) error {
		v, ok, err := envValue(lookup, name)
		if err != nil || !ok {
			return err
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		*dst = b
		return nil
	}
	var registration string
	errs := []error{
		boolean("VIGILUM_TRUST_PROXY", &cfg.Server.TrustProxy),
		str("VIGILUM_SETUP_TOKEN", &cfg.Server.SetupToken),
		boolean("VIGILUM_OIDC_AUTO_REGISTER", &cfg.OIDC.AutoRegister),
		str("VIGILUM_LISTEN", &cfg.Server.Listen),
		str("VIGILUM_PUBLIC_URL", &cfg.Server.PublicURL),
		str("VIGILUM_DB_TYPE", &cfg.Database.Type),
		str("VIGILUM_DB_URI", &cfg.Database.URI),
		num("VIGILUM_DB_MAX_OPEN_CONNS", &cfg.Database.MaxOpenConns),
		str("VIGILUM_LOG_LEVEL", &cfg.Logging.Level),
		str("VIGILUM_LOG_FORMAT", &cfg.Logging.Format),
		str("VIGILUM_REGISTRATION", &registration),
		str("VIGILUM_OIDC_ISSUER", &cfg.OIDC.Issuer),
		str("VIGILUM_OIDC_CLIENT_ID", &cfg.OIDC.ClientID),
		str("VIGILUM_OIDC_CLIENT_SECRET", &cfg.OIDC.ClientSecret),
		str("VIGILUM_OIDC_BUTTON_LABEL", &cfg.OIDC.ButtonLabel),
		str("VIGILUM_SMTP_HOST", &cfg.SMTP.Host),
		num("VIGILUM_SMTP_PORT", &cfg.SMTP.Port),
		str("VIGILUM_SMTP_USERNAME", &cfg.SMTP.Username),
		str("VIGILUM_SMTP_PASSWORD", &cfg.SMTP.Password),
		str("VIGILUM_SMTP_FROM", &cfg.SMTP.From),
		str("VIGILUM_SMTP_SECURITY", &cfg.SMTP.Security),
		str("VIGILUM_ADMIN_EMAIL", &cfg.Admin.Email),
		str("VIGILUM_FCM_SERVICE_ACCOUNT_FILE", &cfg.FCM.ServiceAccountFile),
		dur("VIGILUM_FETCH_INTERVAL", &cfg.Fetcher.Interval),
		num("VIGILUM_FETCH_WORKERS", &cfg.Fetcher.Workers),
		boolean("VIGILUM_FETCH_ALLOW_PRIVATE", &cfg.Fetcher.AllowPrivate),
		boolean("VIGILUM_SAMPLE_FEED", &cfg.Fetcher.SampleFeed),
		str("VIGILUM_IMAGE_CACHE_DIR", &cfg.Images.CacheDir),
		num("VIGILUM_IMAGE_CACHE_DAYS", &cfg.Images.CacheDays),
		boolean("VIGILUM_PUSH_ALLOW_PRIVATE", &cfg.Push.AllowPrivate),
		str("VIGILUM_MATRIX_HOMESERVER", &cfg.Matrix.Homeserver),
		str("VIGILUM_MATRIX_USER_ID", &cfg.Matrix.UserID),
		str("VIGILUM_MATRIX_PASSWORD", &cfg.Matrix.Password),
		str("VIGILUM_MATRIX_PICKLE_KEY", &cfg.Matrix.PickleKey),
		str("VIGILUM_MATRIX_RECOVERY_KEY", &cfg.Matrix.RecoveryKey),
	}
	if registration != "" {
		cfg.Registration = RegistrationMode(strings.ToLower(registration))
	}
	return errors.Join(errs...)
}

func envValue(lookup lookupFunc, name string) (string, bool, error) {
	if v, ok := lookup(name); ok {
		return v, true, nil
	}
	if path, ok := lookup(name + "_FILE"); ok && path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false, fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimRight(string(data), "\r\n"), true, nil
	}
	return "", false, nil
}
