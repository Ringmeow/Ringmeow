package main

import (
	"bytes"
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
	readOnly := func(string) error { return os.ErrPermission }
	t.Cleanup(func() { removeLegacyFile = os.Remove })
	blockFile := filepath.Join(root, "blocklist.json")
	writeBlocks := func(content string) {
		t.Helper()
		if err := os.WriteFile(blockFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// First import in a read-only folder: the file is used once.
	removeLegacyFile = readOnly
	writeBlocks(`[{"phone":"+447700900101"}]`)
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(lists.blocked.entries) != 1 || !lists.blocked.fileIgnored() {
		t.Fatalf("first import: %v", err)
	}
	// A caller blocked in the Dashboard stays blocked after a restart.
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	again, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 2 || !again.blocked.fileIgnored() {
		t.Fatalf("Dashboard block lost after restart: %d entries, %v", len(again.blocked.entries), err)
	}
	// Upgrading from 1.0.1-1.0.3: the database already holds the lists
	// (with Dashboard changes) and an old file is still in a read-only
	// folder. Changing the file does not undo the Dashboard either.
	writeBlocks(`[]`)
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 2 {
		t.Fatalf("undeletable file replaced the list: %d entries, %v", len(again.blocked.entries), err)
	}
	if _, err := os.Stat(blockFile); err != nil {
		t.Fatal("the administrator's file should be left in place")
	}

	// Once the folder is writable the file replaces the list and is deleted.
	removeLegacyFile = os.Remove
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 0 || again.blocked.fileIgnored() {
		t.Fatalf("writable replacement: %d entries, %v", len(again.blocked.entries), err)
	}
	// A start without a file, then the same file put back, still replaces
	// the list (nothing about earlier files is remembered).
	if err := again.blocked.change("", &caller{Phone: "+447700900103"}); err != nil {
		t.Fatal(err)
	}
	if _, err := openCallerLists(t.Context(), db, root); err != nil {
		t.Fatal(err)
	}
	writeBlocks(`[]`)
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 0 {
		t.Fatalf("same file put back was not imported: %d entries, %v", len(again.blocked.entries), err)
	}
	if _, err := os.Stat(blockFile); !os.IsNotExist(err) {
		t.Fatal("imported file was not deleted")
	}
}

func TestReplacementAllowListRevokesAccess(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	allowFile := filepath.Join(root, "allowlist.json")
	if err := os.WriteFile(allowFile, []byte(`[{"phone":"+447700900100"},{"phone":"+447700900104"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openCallerLists(t.Context(), db, root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowFile, []byte(`[{"phone":"+447700900100"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if _, still := lists.lookup("447700900104@s.whatsapp.net"); err != nil || still || len(lists.entries) != 1 {
		t.Fatalf("replacement allow list did not revoke access: %v", err)
	}
}

func TestIgnoredCallerFileIsShownOnTheDashboard(t *testing.T) {
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, dashboardView{Version: "1.0.4-1", CallerFileIgnored: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "could not delete it, so it was not used") {
		t.Fatal("ignored caller file notice missing")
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
