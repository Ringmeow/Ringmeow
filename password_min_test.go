package main

import (
	"strings"
	"testing"
)

// The admin and backup minimums are 12; the SIP password stays at 24
// (John, 31 December 2026).
func TestPasswordMinimums(t *testing.T) {
	if !validAdminPassword(strings.Repeat("a", 12)) {
		t.Error("a 12-character admin password should be allowed")
	}
	if validAdminPassword(strings.Repeat("a", 11)) {
		t.Error("an 11-character admin password should be rejected")
	}
	if !validNewPassword(strings.Repeat("a", 24)) {
		t.Error("a 24-character SIP password should be allowed")
	}
	if validNewPassword(strings.Repeat("a", 23)) {
		t.Error("the SIP password minimum should still be 24")
	}
	salt := make([]byte, 16)
	if _, err := backupKey(strings.Repeat("a", 12), salt); err != nil {
		t.Errorf("a 12-character backup passphrase should be allowed: %v", err)
	}
	if _, err := backupKey(strings.Repeat("a", 11), salt); err == nil {
		t.Error("an 11-character backup passphrase should be rejected")
	}
}
