package main

import (
	"bytes"
	"encoding/json"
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
	// A file placed later is not read: the Dashboard lists stay in use.
	if err := os.WriteFile(blockFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(again.blocked.entries) != 1 || len(again.entries) != 2 || !again.blocked.fileIgnored() || again.fileIgnored() {
		t.Fatalf("lists after a new block file: %v", err)
	}
	if _, err := os.Stat(blockFile); err != nil {
		t.Fatal("a file Ringmeow did not read should be left for the administrator")
	}
}

// Codex reviews of the 1.0.4 fixes: no file may undo the Dashboard, whatever
// the folder permissions, upgrade timing or file content.
func TestCallerFileIsReadOnlyOnce(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Cleanup(func() { removeLegacyFile = os.Remove })
	blockFile := filepath.Join(root, "blocklist.json")
	open := func() *allowedCallers {
		t.Helper()
		lists, err := openCallerLists(t.Context(), db, root)
		if err != nil {
			t.Fatal(err)
		}
		return lists
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(blockFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// First import from a read-only folder: used once, then reported.
	removeLegacyFile = func(string) error { return os.ErrPermission }
	write(`[{"phone":"+447700900101"}]`)
	lists := open()
	if len(lists.blocked.entries) != 1 || !lists.blocked.fileIgnored() {
		t.Fatalf("first import: %d entries", len(lists.blocked.entries))
	}
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	// Restarts read-only, then writable, with the old file or a new one:
	// the Dashboard block is never lost.
	for _, step := range []struct {
		writable bool
		content  string
	}{{false, `[{"phone":"+447700900101"}]`}, {true, `[{"phone":"+447700900101"}]`}, {true, `[]`}, {false, `[{"phone":"+447700900103"}]`}, {true, `not json`}} {
		removeLegacyFile = os.Remove
		if !step.writable {
			removeLegacyFile = func(string) error { return os.ErrPermission }
		}
		write(step.content)
		again := open()
		if len(again.blocked.entries) != 2 || again.blocked.invalidFile() || !again.blocked.fileIgnored() {
			t.Fatalf("restart with %+v: %d entries, invalid %v", step, len(again.blocked.entries), again.blocked.invalidFile())
		}
		if again.blocked.pendingFileError() != nil {
			t.Fatal("an unread file must not stop a restart")
		}
		if _, err := os.Stat(blockFile); err != nil {
			t.Fatal("an unread file was deleted")
		}
	}
	// Without a file, no notice.
	if err := os.Remove(blockFile); err != nil {
		t.Fatal(err)
	}
	if again := open(); again.blocked.fileIgnored() || len(again.blocked.entries) != 2 {
		t.Fatal("notice shown without a file")
	}
}

func TestIgnoredCallerFileIsShownOnTheDashboard(t *testing.T) {
	for _, ignored := range []bool{false, true} {
		var buf bytes.Buffer
		if err := dashboardTemplate.Execute(&buf, dashboardView{Version: "1.0.4-1", CallerFileIgnored: ignored}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "reads these files only once") != ignored {
			t.Fatalf("caller file notice shown = %v, want %v", !ignored, ignored)
		}
	}
}

// The same with real folder permissions; skipped as root, which can delete
// files regardless.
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
	if err != nil || len(lists.blocked.entries) != 1 || !lists.blocked.fileIgnored() {
		t.Fatalf("first import: %v", err)
	}
	if err := lists.blocked.change("", &caller{Phone: "+447700900102"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0o700); err != nil {
		t.Fatal(err)
	}
	again, err := openCallerLists(t.Context(), db, config)
	if err != nil || len(again.blocked.entries) != 2 {
		t.Fatalf("after restoring write access: %d entries, %v", len(again.blocked.entries), err)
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

// Codex, 1.0.4 review: a dangling symlink must not save an empty list.
func TestBrokenCallerFileLinkDoesNotSaveAnEmptyList(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	target, blockFile := filepath.Join(root, "real-blocklist.json"), filepath.Join(root, "blocklist.json")
	if err := os.Symlink(target, blockFile); err != nil {
		t.Fatal(err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || !lists.blocked.invalidFile() {
		t.Fatalf("broken link should be reported as an invalid list: %v", err)
	}
	var saved int
	if err := db.QueryRow("SELECT count(*) FROM ringmeow_caller_lists WHERE name = 'block'").Scan(&saved); err != nil || saved != 0 {
		t.Fatalf("a broken link saved a block list (%d rows): %v", saved, err)
	}
	// Once the link works, its list is imported.
	if err := os.WriteFile(target, []byte(`[{"phone":"+447700900101"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	lists, err = openCallerLists(t.Context(), db, root)
	if err != nil || len(lists.blocked.entries) != 1 || lists.blocked.invalidFile() {
		t.Fatalf("repaired link: %v", err)
	}
}

// Codex, 1.0.4 review: a file Ringmeow cannot delete must not stop a backup
// restore; the restored lists are saved, so the file is not read.
func TestRestoreFinishesBesideAnUndeletableCallerFile(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Cleanup(func() { removeLegacyFile = os.Remove })
	removeLegacyFile = func(string) error { return os.ErrPermission }
	if err := os.WriteFile(filepath.Join(root, "blocklist.json"), []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	staged, err := json.Marshal(backupLists{Allow: []caller{}, Block: []caller{{Phone: "+447700900101"}, {Phone: "+447700900102"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE whatssip_restore_lists (value BLOB NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO whatssip_restore_lists VALUES (?)", staged); err != nil {
		t.Fatal(err)
	}
	if err := restoreCallerFiles(t.Context(), db, root); err != nil {
		t.Fatalf("restore stopped by an undeletable file: %v", err)
	}
	lists, err := openCallerLists(t.Context(), db, root)
	if err != nil || len(lists.blocked.entries) != 2 || !lists.blocked.fileIgnored() {
		t.Fatalf("restored lists: %v", err)
	}
}
