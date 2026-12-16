package auth

import "testing"

func TestSessionDeleteByUser(t *testing.T) {
	m := NewSessionManager()
	s1, err := m.Create("u1", "alice", "admin")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := m.Create("u1", "alice", "admin")
	if err != nil {
		t.Fatal(err)
	}
	s3, err := m.Create("u2", "bob", "user")
	if err != nil {
		t.Fatal(err)
	}

	m.DeleteByUser("u1")

	if _, _, _, ok := m.Validate(s1); ok {
		t.Fatal("expected s1 to be revoked")
	}
	if _, _, _, ok := m.Validate(s2); ok {
		t.Fatal("expected s2 to be revoked")
	}
	if uid, _, role, ok := m.Validate(s3); !ok || uid != "u2" || role != "user" {
		t.Fatalf("expected s3 to remain valid, got ok=%v uid=%q role=%q", ok, uid, role)
	}
}

func TestValidatePassword(t *testing.T) {
	if err := ValidatePassword("short"); err == nil {
		t.Fatal("expected error for <8 char password")
	}
	long73 := string(make([]byte, 73))
	if err := ValidatePassword(long73); err == nil {
		t.Fatal("expected error for >72 byte password")
	}
	if err := ValidatePassword("validPass123"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
