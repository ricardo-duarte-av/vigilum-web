package matrix

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/sqlstatestore"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + filepath.Join(t.TempDir(), "t.db") + "?_txlock=immediate", MaxOpenConns: 1,
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

// The bot keeps mautrix's state and crypto stores in Vigilum's own
// database: their migrations must run there, next to Vigilum's tables.
func TestMautrixStoresShareTheDatabase(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	state := sqlstatestore.NewSQLStateStore(st.DB, dbutil.ZeroLogger(zerolog.Nop()), false)
	if err := state.Upgrade(ctx); err != nil {
		t.Fatalf("state store: %v", err)
	}
	cs := crypto.NewSQLCryptoStore(st.DB, dbutil.ZeroLogger(zerolog.Nop()), "", "DEVICE", []byte("pickle"))
	if err := cs.DB.Upgrade(ctx); err != nil {
		t.Fatalf("crypto store: %v", err)
	}
	// Vigilum's own migrations still see an up-to-date database.
	if err := st.Upgrade(ctx); err != nil {
		t.Fatalf("vigilum upgrade after mautrix: %v", err)
	}
}

func TestSyncStoreKeepsPosition(t *testing.T) {
	ctx := context.Background()
	s := syncStore{newTestStore(t)}
	if v, err := s.LoadNextBatch(ctx, ""); err != nil || v != "" {
		t.Fatalf("empty: %q %v", v, err)
	}
	if err := s.SaveNextBatch(ctx, "", "s123"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFilterID(ctx, "", "f1"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.LoadNextBatch(ctx, ""); v != "s123" {
		t.Errorf("next batch %q", v)
	}
	if v, _ := s.LoadFilterID(ctx, ""); v != "f1" {
		t.Errorf("filter %q", v)
	}
}
