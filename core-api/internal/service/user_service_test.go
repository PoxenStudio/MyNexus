package service

import (
	"path/filepath"
	"testing"

	"mynexus/core-api/internal/models"
	"mynexus/core-api/internal/storage/sqlite"
)

func TestUserServiceAuthenticateAndNullLastLogin(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := NewUserService(store.DB())
	u, err := svc.Create("alice", "Alice", "SecretPass123", models.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if u.LastLoginAt != "" {
		t.Fatalf("expected empty LastLoginAt before login, got %q", u.LastLoginAt)
	}

	if _, _, err := svc.Authenticate("missing-user", "wrong"); err != ErrInvalidCredentials {
		t.Fatalf("expected ErrInvalidCredentials for missing user, got %v", err)
	}
	if id, role, err := svc.Authenticate("alice", "SecretPass123"); err != nil || id != u.ID || role != models.RoleAdmin {
		t.Fatalf("unexpected auth result: id=%q role=%q err=%v", id, role, err)
	}
}
