package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A database from before 1.0.5 keeps its settings in a table under the product's
// former name, which is no longer read. Rather than silently resetting the box
// to a new installation (which would also open it to all callers), the loader
// refuses to start and leaves the database untouched — even when a stale
// credentials.json is also present.
func TestPre105InstallationRefusesToReset(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// one-time move: begin
	if _, err := db.ExecContext(ctx, `CREATE TABLE whatssip_credentials (id INTEGER PRIMARY KEY CHECK(id=1), value BLOB NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO whatssip_credentials (id, value) VALUES (1, ?)`, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	// one-time move: end

	admin := strings.Repeat("a", 24)
	sip := strings.Repeat("s", 24)

	// A stale credentials.json must not let the loader proceed either.
	legacyPath := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(legacyPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadAdminPasswordsForSetup(ctx, db, legacyPath, "6001", admin, sip, false); !errors.Is(err, errLegacyDatabase) {
		t.Fatalf("expected errLegacyDatabase, got %v", err)
	}

	// The refusal must leave the database untouched: no current table created.
	if present, err := tableExists(ctx, db, "ringmeow_credentials"); err != nil {
		t.Fatal(err)
	} else if present {
		t.Fatal("the loader created ringmeow_credentials on a database it refused")
	}
}
