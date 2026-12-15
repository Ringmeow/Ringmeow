package main

import (
	"os"
	"strings"
	"testing"
)

// TestStoredNamesNeverChange pins values that existing installations have
// already stored: renaming the product must not change them. A new backup
// marker would make every earlier backup unreadable, and a new SIP realm
// would invalidate every stored SIP password digest.
func TestStoredNamesNeverChange(t *testing.T) {
	if backupMagic != "WhatsSIP backup v1\n" {
		t.Fatalf("backup marker changed to %q", backupMagic)
	}
	if sipRealm != "WhatsSIP" {
		t.Fatalf("SIP realm changed to %q", sipRealm)
	}
	code, err := os.ReadFile("backup.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(code), `mac.Write([]byte("WhatsSIP backup installation identity v1"))`) {
		t.Fatal("the backup installation identity label changed")
	}
}

// TestFail2banMatchesTheLoginFailureLog keeps the fail2ban filter and the
// failed-sign-in log line in step, so a rename cannot silently switch off
// brute-force blocking.
func TestFail2banMatchesTheLoginFailureLog(t *testing.T) {
	filter, err := os.ReadFile("installers/linux/ringmeow-dashboard.conf")
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile("dashboard.go")
	if err != nil {
		t.Fatal(err)
	}
	const message = "Ringmeow Dashboard authentication failed from"
	if !strings.Contains(string(filter), "%(__prefix_line)s"+message+" <ADDR>$") || !strings.Contains(string(code), `log.Printf("`+message+` %s", ip)`) {
		t.Fatal("the fail2ban filter no longer matches the failed sign-in log line")
	}
	if !strings.Contains(string(filter), "journalmatch = _SYSTEMD_UNIT=ringmeow.service\n") {
		t.Fatal("the fail2ban filter does not watch the ringmeow service")
	}
	if _, err := os.Stat("installers/linux/ringmeow.service"); err != nil {
		t.Fatal(err)
	}
}

// TestSettingsAcceptTheNameUsedBeforeTheRename keeps older settings files and
// containers working.
func TestSettingsAcceptTheNameUsedBeforeTheRename(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_USER", "")
	t.Setenv("WHATSSIP_SIP_USER", "6002")
	if got := setting("SIP_USER"); got != "6002" {
		t.Fatalf("old name: got %q", got)
	}
	t.Setenv("RINGMEOW_SIP_USER", "6001")
	if got := setting("SIP_USER"); got != "6001" {
		t.Fatalf("new name must win: got %q", got)
	}
}
