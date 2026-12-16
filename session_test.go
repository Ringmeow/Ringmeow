package main

import (
	"bytes"
	"database/sql"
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

// callerFileFixture opens a fresh session database and controls whether
// Ringmeow can change (rename or delete) files in the settings folder.
func callerFileFixture(t *testing.T) (db *sql.DB, root string, readOnly func(bool), open func() *allowedCallers, writeBlocks func(string)) {
	t.Helper()
	root = t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	readOnly = func(on bool) {
		removeLegacyFile, renameLegacyFile = os.Remove, os.Rename
		if on {
			removeLegacyFile = func(string) error { return os.ErrPermission }
			renameLegacyFile = func(string, string) error { return os.ErrPermission }
		}
	}
	t.Cleanup(func() { readOnly(false) })
	open = func() *allowedCallers {
		t.Helper()
		lists, err := openCallerLists(t.Context(), db, root)
		if err != nil {
			t.Fatal(err)
		}
		return lists
	}
	writeBlocks = func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "blocklist.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return db, root, readOnly, open, writeBlocks
}

func fileGone(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

func TestUndeletableCallerFileDoesNotUndoDashboardChanges(t *testing.T) {
	_, root, readOnly, open, writeBlocks := callerFileFixture(t)
	blockFile := filepath.Join(root, "blocklist.json")

	// First import in a read-only folder: used once, reported as used.
	readOnly(true)
	writeBlocks(`[{"phone":"+447700900101"}]`)
	lists := open()
	if len(lists.blocked.entries) != 1 || !lists.blocked.fileKept() || lists.blocked.fileIgnored() {
		t.Fatalf("first import: %d entries, kept %v, ignored %v", len(lists.blocked.entries), lists.blocked.fileKept(), lists.blocked.fileIgnored())
	}
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	if again := open(); len(again.blocked.entries) != 2 {
		t.Fatalf("Dashboard block lost after restart: %d entries", len(again.blocked.entries))
	}
	// Making the folder writable deletes the used file without reading it.
	readOnly(false)
	again := open()
	if len(again.blocked.entries) != 2 || again.blocked.fileKept() || !fileGone(t, blockFile) {
		t.Fatalf("after the folder became writable: %d entries, file gone %v", len(again.blocked.entries), fileGone(t, blockFile))
	}
}

func TestUpgradeLeavesListsFromEarlierVersionsAlone(t *testing.T) {
	db, root, readOnly, open, writeBlocks := callerFileFixture(t)
	blockFile := filepath.Join(root, "blocklist.json")
	// 1.0.3 state: two blocks in the database (one added in the Dashboard)
	// and its read-only file with one, read at every start.
	lists := open()
	for _, phone := range []string{"+447700900101", "+447700900102"} {
		if err := lists.blocked.change("", &caller{Phone: phone}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DROP TABLE ringmeow_caller_list_imports"); err != nil {
		t.Fatal(err)
	}
	readOnly(true)
	writeBlocks(`[{"phone":"+447700900101"}]`)
	again := open()
	if len(again.blocked.entries) != 2 || !again.blocked.fileKept() {
		t.Fatalf("upgrade replaced the stored list: %d entries", len(again.blocked.entries))
	}
	readOnly(false)
	again = open()
	if len(again.blocked.entries) != 2 || !fileGone(t, blockFile) {
		t.Fatalf("old file applied once writable: %d entries", len(again.blocked.entries))
	}
}

func TestNewCallerFileWaitsForAWritableFolder(t *testing.T) {
	_, root, readOnly, open, writeBlocks := callerFileFixture(t)
	blockFile := filepath.Join(root, "blocklist.json")
	lists := open()
	if err := lists.blocked.change("", &caller{Phone: "+447700900101"}); err != nil {
		t.Fatal(err)
	}
	readOnly(true)
	writeBlocks(`[]`)
	again := open()
	if len(again.blocked.entries) != 1 || !again.blocked.fileIgnored() || again.blocked.fileKept() {
		t.Fatalf("undeletable new file: %d entries", len(again.blocked.entries))
	}
	readOnly(false)
	again = open()
	if len(again.blocked.entries) != 0 || again.blocked.fileIgnored() || !fileGone(t, blockFile) {
		t.Fatalf("writable replacement: %d entries", len(again.blocked.entries))
	}
}

func TestSameCallerFilePutBackReplacesTheList(t *testing.T) {
	_, root, readOnly, open, writeBlocks := callerFileFixture(t)
	blockFile := filepath.Join(root, "blocklist.json")
	readOnly(true)
	writeBlocks(`[{"phone":"+447700900101"}]`)
	lists := open() // remembered as used
	readOnly(false)
	if err := os.Remove(blockFile); err != nil {
		t.Fatal(err)
	}
	open() // a start without the file forgets it
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	writeBlocks(`[{"phone":"+447700900101"}]`)
	again := open()
	if len(again.blocked.entries) != 1 || !fileGone(t, blockFile) {
		t.Fatalf("same file put back: %d entries", len(again.blocked.entries))
	}
}

func TestFailedReplacementKeepsTheFile(t *testing.T) {
	db, root, _, open, writeBlocks := callerFileFixture(t)
	blockFile := filepath.Join(root, "blocklist.json")
	lists := open()
	if err := lists.blocked.change("", &caller{Phone: "+447700900101"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER fail_store BEFORE UPDATE ON ringmeow_caller_lists BEGIN SELECT RAISE(ABORT, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	writeBlocks(`[]`)
	if _, err := openCallerLists(t.Context(), db, root); err == nil {
		t.Fatal("a failed save should stop the start")
	}
	if fileGone(t, blockFile) || !fileGone(t, blockFile+".importing") {
		t.Fatal("the replacement file was not put back")
	}
	if _, err := db.Exec("DROP TRIGGER fail_store"); err != nil {
		t.Fatal(err)
	}
	// An import interrupted after the claim is finished at the next start.
	if err := os.Rename(blockFile, blockFile+".importing"); err != nil {
		t.Fatal(err)
	}
	again := open()
	if len(again.blocked.entries) != 0 || !fileGone(t, blockFile) || !fileGone(t, blockFile+".importing") {
		t.Fatalf("interrupted import: %d entries", len(again.blocked.entries))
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
	for _, view := range []dashboardView{{CallerFileKept: true}, {CallerFileIgnored: true}} {
		buf.Reset()
		if err := dashboardTemplate.Execute(&buf, view); err != nil {
			t.Fatal(err)
		}
		used := strings.Contains(buf.String(), "has already used")
		ignored := strings.Contains(buf.String(), "so it was not used")
		if used != view.CallerFileKept || ignored != view.CallerFileIgnored {
			t.Fatalf("notices for %+v: used %v, ignored %v", view, used, ignored)
		}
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

// The same check with real folder permissions; skipped as root, which can
// delete files regardless.
func TestCallerFileInARealReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	root := t.TempDir()
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	blockFile := filepath.Join(config, "blocklist.json")
	if err := os.WriteFile(blockFile, []byte(`[{"phone":"+447700900101"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(config, 0o700) })
	lists, err := openCallerLists(t.Context(), db, config)
	if err != nil || len(lists.blocked.entries) != 1 || !lists.blocked.fileKept() {
		t.Fatalf("first import: %v", err)
	}
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0o700); err != nil {
		t.Fatal(err)
	}
	again, err := openCallerLists(t.Context(), db, config)
	if err != nil || len(again.blocked.entries) != 2 || !fileGone(t, blockFile) {
		t.Fatalf("after restoring write access: %d entries, %v", len(again.blocked.entries), err)
	}
}
