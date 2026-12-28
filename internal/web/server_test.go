package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
)

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

func TestHealthAndReady(t *testing.T) {
	ok := New(config.Default(), fakePinger{}, zerolog.Nop())
	if rec := get(t, ok, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("healthz: %d", rec.Code)
	}
	if rec := get(t, ok, "/readyz"); rec.Code != http.StatusOK {
		t.Errorf("readyz: %d", rec.Code)
	}
	down := New(config.Default(), fakePinger{err: errors.New("down")}, zerolog.Nop())
	if rec := get(t, down, "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz when down: %d", rec.Code)
	}
}

func TestWellKnown(t *testing.T) {
	cfg := config.Default()
	cfg.OIDC.Issuer = "https://auth.example.org"
	rec := get(t, New(cfg, fakePinger{}, zerolog.Nop()), "/.well-known/vigilum")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var doc WellKnown
	if err := json.NewDecoder(rec.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Server != "vigilum" || doc.Registration != "closed" || doc.SSO == nil {
		t.Errorf("unexpected document: %+v", doc)
	}
}

func TestUnknownPath(t *testing.T) {
	if rec := get(t, New(config.Default(), fakePinger{}, zerolog.Nop()), "/nope"); rec.Code != http.StatusNotFound {
		t.Errorf("status %d", rec.Code)
	}
}
