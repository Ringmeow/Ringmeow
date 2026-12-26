package main

import "testing"

// Real admin logins keep the full-strength password hash: only the tests
// lower adminArgon2Memory (in TestMain).
func TestAdminPasswordHashKeepsItsStrength(t *testing.T) {
	if adminArgon2Default != 32*1024 {
		t.Fatalf("admin password hash memory = %d KiB, want 32 MiB", adminArgon2Default)
	}
}
