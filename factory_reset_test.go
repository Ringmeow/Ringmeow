package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// "Nothing was changed" only when that is certain, and a reset that was started
// is never taken back (CodeRabbit, PR #32 and #34).
func TestAResetIsStartedOrNotThere(t *testing.T) {
	log.SetOutput(io.Discard)
	for _, sync := range []error{nil, errors.New("disk")} {
		state := filepath.Join(t.TempDir(), "session.db")
		if !startReset(state, "key", func(string) error { return sync }) {
			t.Error("not started, but it is there:", sync)
		}
		if _, err := os.Lstat(state + resetMarker); err != nil {
			t.Error("started without a marker:", err)
		}
		state = filepath.Join(t.TempDir(), "missing", "session.db")
		if startReset(state, "key", func(string) error { return sync }) {
			t.Error("started without a folder")
		}
	}
}

// CodeRabbit, 2026-12-29: a marker that nothing can read was not left.
func TestAResetNeedsAMarkerThatCanBeRead(t *testing.T) {
	log.SetOutput(io.Discard)
	state := filepath.Join(t.TempDir(), "session.db")
	if err := os.Mkdir(state+resetMarker, 0o700); err != nil { // it can neither be replaced nor read
		t.Fatal(err)
	}
	if startReset(state, "key", func(string) error { return nil }) {
		t.Error("started without a marker that counts")
	}
}

// A marker that comes back after the reset, or was for other data, deletes
// nothing.
func TestAnOldResetMarkerDeletesNothing(t *testing.T) {
	log.SetOutput(io.Discard)
	for name, marker := range map[string]any{"of the data before": resetMark(strings.Repeat("a1", 32)), "of 2.0.0": time.Now(), "empty": ""} {
		secrets, config, state := resetFolders(t)
		if err := saveAdminFile(state+resetMarker, marker); err != nil {
			t.Fatal(err)
		}
		before := filesIn(t, config) + filesIn(t, secrets)
		if err := activateReset(secrets, config, state); err != nil {
			t.Error(name, err)
		}
		if _, err := os.Lstat(state + resetMarker); !os.IsNotExist(err) || filesIn(t, config)+filesIn(t, secrets) != before || !strings.Contains(filesIn(t, filepath.Dir(state)), "voicemail.db") {
			t.Error(name, "files went, or it stayed:", err)
		}
	}
}

// Codex, 2026-12-29: a key that is missing or damaged says nothing about the
// marker. With the key back, the reset is finished.
func TestAResetWaitsForTheKey(t *testing.T) {
	log.SetOutput(io.Discard)
	for name, damaged := range map[string]string{"missing": "-", "empty": "", "cut short": oldKey[:40], "not hex": strings.Repeat("zz", 32)} {
		secrets, config, state := resetFolders(t)
		if err := saveAdminFile(state+resetMarker, resetMark(oldKey)); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(secrets, "session-key")
		if err := os.Remove(key); err != nil {
			t.Fatal(err)
		}
		if name != "missing" {
			if err := os.WriteFile(key, []byte(damaged), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := activateReset(secrets, config, state); err == nil || !strings.Contains(filesIn(t, filepath.Dir(state)), "voicemail.db") {
			t.Fatal(name, "went on without the key:", err)
		}
		if _, err := os.Lstat(state + resetMarker); err != nil {
			t.Fatal(name, "the reset was forgotten:", err)
		}
		if err := os.WriteFile(key, []byte(oldKey), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := activateReset(secrets, config, state); err != nil || filesIn(t, filepath.Dir(state)) != "" {
			t.Fatal(name, "not finished with the key:", err)
		}
	}
}

// oldKey is the key of the data before a reset.
var oldKey = strings.Repeat("0f", 32)

// resetFolders makes an installation with every kind of file it can hold.
func resetFolders(t *testing.T) (secrets, config, state string) {
	t.Helper()
	root := t.TempDir()
	secrets, config, state = filepath.Join(root, "secrets"), filepath.Join(root, "config"), filepath.Join(root, "state", "session.db")
	for _, name := range []string{
		"secrets/session-key", "secrets/.session-key.abc", "secrets/admin-password", "secrets/admin-setup-code", "secrets/sip-password",
		"config/allowlist.json", "config/blocklist.json", "config/credentials.json", "config/.restore-check-1",
		"state/session.db", "state/session.db-wal", "state/session.db-shm", "state/session.db-journal", "state/session.db.restore",
		"state/session.db.before-restore-20261201T000000.000000000", "state/session.db.before-restore-20261201T000000.000000000.callers.json",
		"state/voicemail.db", "state/voicemail.db-wal", "state/password-reset-code", "state/.backup-1/copy.db", "state/.restore-1/copy.db",
		"tls/server.key",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		content := "old"
		if name == "secrets/session-key" {
			content = oldKey
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return secrets, config, state
}

func filesIn(t *testing.T, folder string) string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, " ")
}

func TestFactoryResetLeavesNothingBehind(t *testing.T) {
	// Interrupted after any number of steps, the next start finishes it.
	for done := 0; done <= len(resetSteps("", "", "")); done++ {
		secrets, config, state := resetFolders(t)
		root := filepath.Dir(secrets)
		if err := activateReset(secrets, config, state); err != nil || !strings.Contains(filesIn(t, filepath.Dir(state)), "voicemail.db") {
			t.Fatal("files went without a reset being asked for:", err)
		}
		if err := saveAdminFile(state+resetMarker, resetMark(oldKey)); err != nil {
			t.Fatal(err)
		}
		for _, step := range resetSteps(secrets, config, state)[:done] {
			if err := step(); err != nil {
				t.Fatal(done, err)
			}
		}
		if err := activateReset(secrets, config, state); err != nil {
			t.Fatal(done, err)
		}
		if left := filesIn(t, filepath.Dir(state)) + filesIn(t, config); left != "" {
			t.Fatalf("after %d steps: %s", done, left)
		}
		if left := filesIn(t, secrets); left != "session-key" {
			t.Fatalf("after %d steps, secrets: %s", done, left)
		}
		if filesIn(t, filepath.Join(root, "tls")) != "server.key" {
			t.Fatal("the certificate must stay")
		}
		key, err := secret(secrets, "session-key")
		raw, decodeErr := hex.DecodeString(key)
		info, statErr := os.Stat(filepath.Join(secrets, "session-key"))
		if err != nil || decodeErr != nil || len(raw) != 32 || statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("no usable new key:", err, decodeErr, statErr)
		}
		// The start after it opens a new, empty database at the welcome screen.
		db, err := openSessionDB(state, key)
		if err != nil {
			t.Fatal(err)
		}
		passwords, err := loadAdminPasswordsForSetup(t.Context(), db, filepath.Join(config, "credentials.json"), "6001", rand.Text(), rand.Text(), true)
		if err != nil || !passwords.setupPending() {
			t.Fatal("not at the welcome screen:", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFactoryResetAsksTwice(t *testing.T) {
	const password = "admin password for the reset"
	state := filepath.Join(t.TempDir(), "session.db")
	db, err := openSessionDB(state, strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", password, "shared SIP password for the reset")
	if err != nil {
		t.Fatal(err)
	}
	backup := &backupManager{state: state}
	connection := dashboardConnection{localAdmin: true, backup: backup, lanAddress: netip.MustParseAddr("192.168.0.9")}
	restarted, loggedOut := make(chan struct{}, 1), 0
	var status int
	var next []string
	try := func(connection dashboardConnection, password, word string) int {
		t.Helper()
		mux := http.NewServeMux()
		registerReset(mux, connection, passwords, func(ctx context.Context) {
			loggedOut++
			if _, err := os.Stat(state + resetMarker); err != nil || ctx.Err() != nil {
				t.Error("logged out before the reset was certain, or without time for it:", err)
			}
		}, func() { restarted <- struct{}{} }, func(_ http.ResponseWriter, _ *http.Request, code int, _ string, _ bool, address ...string) {
			status, next = code, address
		})
		gone, leave := context.WithCancel(t.Context())
		leave() // the browser went away
		r := httptest.NewRequestWithContext(gone, "POST", "http://ringmeow.example/factory-reset", nil)
		r.PostForm = url.Values{"password": {password}, "confirmation": {word}}
		mux.ServeHTTP(httptest.NewRecorder(), r)
		return status
	}
	docker := connection
	docker.localAdmin = false
	for name, got := range map[string][2]int{
		"Docker":         {try(docker, password, "RESET"), http.StatusServiceUnavailable},
		"wrong password": {try(connection, "wrong", "RESET"), http.StatusBadRequest},
		"wrong word":     {try(connection, password, "reset"), http.StatusBadRequest},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: %d", name, got[0])
		}
	}
	backup.mu.Lock()
	if got := try(connection, password, "RESET"); got != http.StatusConflict {
		t.Error("during a backup:", got)
	}
	backup.mu.Unlock()
	if _, err := os.Stat(state + resetMarker); !os.IsNotExist(err) || loggedOut != 0 {
		t.Fatal("a refused reset must change nothing:", err, loggedOut)
	}
	if got := try(connection, password, "RESET"); got != http.StatusAccepted || loggedOut != 1 {
		t.Fatal(got, loggedOut)
	}
	if len(next) != 1 || next[0] != "http://192.168.0.9:8443/" {
		t.Fatal("where to go next:", next)
	}
	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("did not restart")
	}
	if backup.mu.TryLock() {
		t.Fatal("a backup could start before the restart")
	}
}

func TestMenuBackToTheUsualPages(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for the menu", "shared SIP password for the menu")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerMenu(mux, passwords, func(http.ResponseWriter, *http.Request, int, string, bool, ...string) {})
	post := func(form url.Values) menuSettings {
		r := httptest.NewRequest("POST", "/menu", bytes.NewReader(nil))
		r.PostForm = form
		mux.ServeHTTP(httptest.NewRecorder(), r)
		return passwords.snapshot().Menu
	}
	if got := post(url.Values{"simple": {"yes"}, "choose": {"yes"}, "page": {"log"}}); !got.Simple || !got.Shows("log") || got.Shows("voicemail") {
		t.Fatal(got)
	}
	// The form sends its other fields too; only the pages go back.
	if got := post(url.Values{"simple": {"no"}, "choose": {"yes"}, "page": {"log"}, "usual": {"yes"}}); !got.Simple || got.Chosen || got.Shows("log") || !got.Shows("voicemail") {
		t.Fatal(got)
	}
}
