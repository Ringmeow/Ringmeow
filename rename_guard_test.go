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
}

// TestFail2banMatchesTheLoginFailureLog keeps the fail2ban filter and the
// failed-sign-in log line in step, so a rename cannot silently switch off
// brute-force blocking.
func TestFail2banMatchesTheLoginFailureLog(t *testing.T) {
	filter, err := os.ReadFile("installers/linux/whatssip-dashboard.conf")
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile("dashboard.go")
	if err != nil {
		t.Fatal(err)
	}
	const message = "WhatsSIP Dashboard authentication failed from"
	if !strings.Contains(string(filter), "%(__prefix_line)s"+message+" <ADDR>$") || !strings.Contains(string(code), `log.Printf("`+message+` %s", ip)`) {
		t.Fatal("the fail2ban filter no longer matches the failed sign-in log line")
	}
}
