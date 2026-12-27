package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A database from before 1.0.5 keeps its settings: the credentials table is
// moved to its current name, and SIP logins saved with the earlier realm are
// listed until the same password is entered again.
func TestEarlierDatabaseKeepsItsSettings(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := strings.Repeat("a", 24)
	sharedPassword := strings.Repeat("s", 24)
	settings, err := loadAdminPasswords(ctx, db, "", "6001", admin, sharedPassword)
	if err != nil {
		t.Fatal(err)
	}
	if realm := settings.snapshot().SIPRealm; realm != sipRealm {
		t.Fatalf("a new installation saved the SIP password with realm %q", realm)
	}
	shared := &registrar{user: "6001"}
	settings.initializeRoutes(shared)
	dedicatedPassword := strings.Repeat("d", 24)
	if err := settings.changeAccountSIP(ctx, shared, "second", admin, "6002", dedicatedPassword, dedicatedPassword, "", false); err != nil {
		t.Fatal(err)
	}

	// Make it look like a database saved before 1.0.5.
	earlier := settings.snapshot()
	earlier.SIPRealm = ""
	route := earlier.AccountSIP["second"]
	route.Realm = ""
	earlier.AccountSIP["second"] = route
	if err := settings.persist(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	oldTable := "whats" + "sip_credentials"
	if _, err := db.ExecContext(ctx, "ALTER TABLE ringmeow_credentials RENAME TO "+oldTable); err != nil {
		t.Fatal(err)
	}

	reloaded, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE '%credentials'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if !slices.Equal(tables, []string{"ringmeow_credentials"}) {
		t.Fatalf("credentials tables = %v", tables)
	}
	values := reloaded.snapshot()
	if !values.matchesAdmin(admin) || values.SIPUser != "6001" || values.AccountSIP["second"].User != "6002" {
		t.Fatal("the settings did not survive the move")
	}
	if values.SIPRealm == sipRealm || values.AccountSIP["second"].Realm == sipRealm {
		t.Fatal("the moved settings claim the current realm")
	}

	// The same passwords are accepted again and saved with the current realm.
	reloaded.initializeRoutes(shared)
	if err := reloaded.change(admin, sharedPassword, sharedPassword, "", shared); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.changeAccountSIP(ctx, shared, "second", admin, "6002", dedicatedPassword, dedicatedPassword, "", false); err != nil {
		t.Fatal(err)
	}
	if again := reloaded.snapshot(); again.SIPRealm != sipRealm || again.AccountSIP["second"].Realm != sipRealm {
		t.Fatal("entering the same passwords again did not save them with the current realm")
	}
	// Once current, the shared line still asks for a new password.
	if err := reloaded.change(admin, sharedPassword, sharedPassword, "", shared); err == nil {
		t.Fatal("accepted the current SIP password as a new one")
	}
}

// The Dashboard no longer shows the "Enter your SIP passwords again" notice
// (John, 1.0.32): it only ever concerned versions from before 1.0.5.
func TestDashboardNoLongerAsksForStaleSIPPasswords(t *testing.T) {
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, dashboardView{Version: "1.0.32-1", SIPAddress: "192.168.50.10:5060"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "Enter your SIP passwords again") || strings.Contains(buf.String(), "stores SIP passwords in a new way") {
		t.Fatal("the Dashboard still asks for SIP passwords again")
	}
	html, err := os.ReadFile("admin_assets/dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(html), "StaleSIPLogins") {
		t.Fatal("dashboard.html still has the SIP passwords notice")
	}
}
