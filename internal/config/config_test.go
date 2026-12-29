package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func lookupMap(m map[string]string) lookupFunc {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaultsAreValid(t *testing.T) {
	cfg := Default()
	normalizeDatabase(&cfg.Database)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
}

func TestEnvOverrides(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	err := applyEnv(&cfg, lookupMap(map[string]string{
		"VIGILUM_PUBLIC_URL":              "https://vigilum.example.org",
		"VIGILUM_DB_TYPE":                 "postgres",
		"VIGILUM_REGISTRATION":            "OPEN",
		"VIGILUM_SMTP_PORT":               "465",
		"VIGILUM_FETCH_INTERVAL":          "15m",
		"VIGILUM_OIDC_CLIENT_SECRET_FILE": secret,
		"VIGILUM_TRUST_PROXY":             "true",
		"VIGILUM_OIDC_AUTO_REGISTER":      "false",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.PublicURL != "https://vigilum.example.org" || cfg.Database.Type != "postgres" ||
		cfg.Registration != RegistrationOpen || cfg.SMTP.Port != 465 ||
		cfg.Fetcher.Interval != 15*time.Minute || cfg.OIDC.ClientSecret != "s3cret" ||
		!cfg.Server.TrustProxy || cfg.OIDC.AutoRegister {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestEnvBadNumber(t *testing.T) {
	cfg := Default()
	if err := applyEnv(&cfg, lookupMap(map[string]string{"VIGILUM_SMTP_PORT": "abc"})); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateRejects(t *testing.T) {
	cfg := Default()
	cfg.Server.PublicURL = "vigilum.example.org"
	cfg.Registration = "maybe"
	cfg.OIDC.Issuer = "https://auth.example.org"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation errors")
	}
}

func TestNormalizeDatabase(t *testing.T) {
	for in, want := range map[string]string{"sqlite": "sqlite3-fk-wal", "postgresql": "postgres", "postgres": "postgres"} {
		cfg := Default()
		cfg.Database.Type = in
		normalizeDatabase(&cfg.Database)
		if cfg.Database.Type != want {
			t.Errorf("%s: got %s, want %s", in, cfg.Database.Type, want)
		}
	}
}

func TestMatrixConfig(t *testing.T) {
	cfg := Default()
	if cfg.Matrix.Enabled() {
		t.Fatal("the bot must be off by default")
	}
	env := map[string]string{
		"VIGILUM_MATRIX_HOMESERVER": "https://example.org",
		"VIGILUM_MATRIX_USER_ID":    "@bot:example.org",
	}
	if err := applyEnv(&cfg, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	if !cfg.Matrix.Enabled() || cfg.Validate() == nil {
		t.Fatal("a bot without a password must not validate")
	}
	cfg.Matrix.Password = "secret"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Matrix.UserID = "bot"
	if cfg.Validate() == nil {
		t.Fatal("a malformed user ID must not validate")
	}
}
