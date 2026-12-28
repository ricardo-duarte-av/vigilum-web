package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
)

// testConfigs returns SQLite always, and Postgres when
// VIGILUM_TEST_POSTGRES_URI is set (CI sets it).
func testConfigs(t *testing.T) map[string]dbutil.Config {
	t.Helper()
	cfgs := map[string]dbutil.Config{
		"sqlite": {PoolConfig: dbutil.PoolConfig{
			Type:         "sqlite3-fk-wal",
			URI:          "file:" + filepath.Join(t.TempDir(), "test.db") + "?_txlock=immediate",
			MaxOpenConns: 1,
		}},
	}
	if uri := os.Getenv("VIGILUM_TEST_POSTGRES_URI"); uri != "" {
		cfgs["postgres"] = dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "postgres", URI: uri, MaxOpenConns: 2}}
	}
	return cfgs
}

func TestUpgrade(t *testing.T) {
	for name, cfg := range testConfigs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(cfg, zerolog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if name == "postgres" {
				resetPostgres(t, s)
			}
			if err := s.Upgrade(ctx); err != nil {
				t.Fatal(err)
			}
			// Running again is a no-op.
			if err := s.Upgrade(ctx); err != nil {
				t.Fatal(err)
			}
			for _, table := range []string{"users", "user_identities", "sessions", "settings"} {
				ok, err := s.DB.TableExists(ctx, table)
				if err != nil || !ok {
					t.Errorf("table %s missing (err=%v)", table, err)
				}
			}
			if _, err := s.DB.Exec(ctx, "INSERT INTO users (email, created_at) VALUES ($1, 0)", "A@example.org"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(ctx, "INSERT INTO users (email, created_at) VALUES ($1, 0)", "a@example.org"); err == nil {
				t.Error("expected case-insensitive unique email to reject duplicate")
			}
		})
	}
}

func resetPostgres(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), "DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
}
