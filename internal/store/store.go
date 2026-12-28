// Package store owns Vigilum's database: connection, migrations and queries.
// It supports Postgres and SQLite through mautrix's dbutil.
package store

import (
	"context"
	"embed"
	"fmt"

	_ "github.com/lib/pq" // Postgres driver ("postgres")
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream" // SQLite driver ("sqlite3-fk-wal"), needs cgo
)

//go:embed upgrades/*.sql
var upgrades embed.FS

var upgradeTable = dbutil.BuildUpgradeTable().WithFSPath(upgrades, "upgrades").Finish()

// Owner marks the database as Vigilum's, so it is not confused with another
// program's database sharing the same version table.
const Owner = "vigilum"

type Store struct {
	DB *dbutil.Database
}

// Open connects to the database. It does not run migrations; call Upgrade.
func Open(cfg dbutil.Config, log zerolog.Logger) (*Store, error) {
	db, err := dbutil.NewFromConfig(Owner, cfg, dbutil.ZeroLogger(log.With().Str("component", "database").Logger()))
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	db.UpgradeTable = upgradeTable
	return &Store{DB: db}, nil
}

// Upgrade applies pending migrations.
func (s *Store) Upgrade(ctx context.Context) error {
	if err := s.DB.Upgrade(ctx); err != nil {
		return fmt.Errorf("upgrading database: %w", err)
	}
	return nil
}

// Ping checks that the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.DB.RawDB.PingContext(ctx)
}

func (s *Store) Close() error {
	return s.DB.Close()
}

// closeRows closes a result set whose rows were fully read; the error (if
// any) was already reported by rows.Err.
func closeRows(rows interface{ Close() error }) { _ = rows.Close() }
