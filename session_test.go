package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionDatabaseURIPath(t *testing.T) {
	for _, test := range []struct{ path, want string }{
		{"/var/lib/Ringmeow #1/state/session.db", "file:///var/lib/Ringmeow%20%231/state/session.db"},
		{"/var/lib/ringmeow/state/session.db", "file:///var/lib/ringmeow/state/session.db"},
	} {
		u := url.URL{Scheme: "file", Path: test.path}
		if got := u.String(); got != test.want {
			t.Errorf("file URI for %q = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestCallerFilesOnFreshDatabase(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := restoreCallerFiles(t.Context(), db, root); err != nil {
		t.Fatalf("startup without a staged caller-list restore: %v", err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(lists.entries) != 0 || len(lists.blocked.entries) != 0 || lists.invalidFile() || lists.blocked.invalidFile() {
		t.Fatalf("fresh caller lists: %v", err)
	}
}

func TestCallerFilesMoveIntoTheEncryptedDatabase(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("1234", 16)
	db, err := openSessionDB(filepath.Join(root, "session.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	allowFile, blockFile := filepath.Join(root, "allowlist.json"), filepath.Join(root, "blocklist.json")
	if err := os.WriteFile(allowFile, []byte(`[{"phone":"+447700900100","username":"Grandma","important":true}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blockFile, []byte(`[{"phone":"+447700900101"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || !lists.entries["447700900100@s.whatsapp.net"].Important || len(lists.blocked.entries) != 1 {
		t.Fatalf("imported lists: %+v, %v", lists, err)
	}
	for _, path := range []string{allowFile, blockFile} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("plain file %s was not removed after the import", path)
		}
	}
	// The phone numbers are in the encrypted database, not in plain text.
	raw, err := os.ReadFile(filepath.Join(root, "session.db"))
	if err != nil || strings.Contains(string(raw), "447700900100") {
		t.Fatal("caller number readable in the database file")
	}
	// Edits are kept across a restart.
	if err := lists.change("", &caller{Phone: "+447700900102", Username: "Sam"}); err != nil {
		t.Fatal(err)
	}
	again, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(again.entries) != 2 || len(again.blocked.entries) != 1 {
		t.Fatalf("lists after restart: %v", err)
	}
	// A file dropped in later (Docker) replaces the list at the next start.
	if err := os.WriteFile(blockFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 0 || len(again.entries) != 2 {
		t.Fatalf("lists after a new block file: %v", err)
	}
}

func TestUndeletableCallerFileDoesNotUndoDashboardChanges(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	removeLegacyFile = func(string) error { return os.ErrPermission }
	t.Cleanup(func() { removeLegacyFile = os.Remove })
	blockFile := filepath.Join(root, "blocklist.json")
	if err := os.WriteFile(blockFile, []byte(`[{"phone":"+447700900101"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(lists.blocked.entries) != 1 {
		t.Fatalf("first import: %v", err)
	}
	// A caller blocked in the Dashboard stays blocked after a restart.
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	again, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 2 {
		t.Fatalf("Dashboard block lost after restart: %d entries, %v", len(again.blocked.entries), err)
	}
	// Changing the file still replaces the list, as documented.
	if err := os.WriteFile(blockFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 0 {
		t.Fatalf("changed file not imported: %d entries, %v", len(again.blocked.entries), err)
	}
}

func TestInvalidCallerFileBlocksUntilCorrected(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	allowFile := filepath.Join(root, "allowlist.json")
	if err := os.WriteFile(allowFile, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || !lists.invalidFile() || lists.pendingFileError() == nil {
		t.Fatalf("invalid file was accepted: %v", err)
	}
	if err := lists.change("", &caller{Phone: "+447700900100"}); err != nil {
		t.Fatal(err)
	}
	if lists.invalidFile() || lists.pendingFileError() != nil {
		t.Fatal("list still invalid after it was saved")
	}
	if _, err := os.Stat(allowFile); !os.IsNotExist(err) {
		t.Fatal("invalid file left in place after saving")
	}
	kept, _ := filepath.Glob(allowFile + "-invalid-*")
	if len(kept) != 1 {
		t.Fatal("the invalid file was not kept for the administrator")
	}
}
