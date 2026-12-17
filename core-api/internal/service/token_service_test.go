package service

import (
	"path/filepath"
	"testing"
	"time"

	"mynexus/core-api/internal/storage/sqlite"
)

func TestTokenAuthenticateExpiryFormatsAndFailClosed(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := NewTokenService(store.DB(), "mnx_")
	raw, tok, err := svc.Create("local-user", "ci")
	if err != nil {
		t.Fatal(err)
	}

	// Future Postgres-style timestamp -> allowed
	future := time.Now().UTC().Add(1 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE api_tokens SET expires_at = ? WHERE id = ?`, future, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, role, _, ok := svc.Authenticate(raw); !ok || role != "admin" {
		t.Fatalf("expected valid token with future Postgres timestamp, ok=%v role=%q", ok, role)
	}

	// Past Postgres-style timestamp -> rejected
	past := time.Now().UTC().Add(-1 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE api_tokens SET expires_at = ? WHERE id = ?`, past, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := svc.Authenticate(raw); ok {
		t.Fatal("expected expired Postgres-formatted token to be rejected")
	}

	// Unparseable timestamp -> fail closed
	if _, err := store.DB().Exec(`UPDATE api_tokens SET expires_at = ? WHERE id = ?`, "not-a-timestamp", tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := svc.Authenticate(raw); ok {
		t.Fatal("expected malformed expires_at to fail closed")
	}
}
