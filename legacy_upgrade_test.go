package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// An installation from before 1.0.5 keeps its settings in a table under the
// product's former name. That table is no longer read, so rather than silently
// resetting the box to a new installation (which would also open it to all
// callers), the loader refuses to start and leaves the saved data untouched.
func TestPre105InstallationRefusesToReset(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "session.db"), strings.Repeat("a1", 32))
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
	if _, err := loadAdminPasswords(ctx, db, "", "6001", admin, sip); err == nil {
		t.Fatal("the loader reset a database from before 1.0.5 instead of refusing")
	}
}
