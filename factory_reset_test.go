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

// CodeRabbit, PR #32: "Nothing was changed" only when that is certain.
func TestAResetIsStartedOrTakenBack(t *testing.T) {
	bad := errors.New("disk")
	for _, c := range []struct {
		name             string
		syncs            []error
		folder           bool
		started, pending bool
		marker           bool
	}{
		{"works", []error{nil}, true, true, false, true},
		{"not on the disk, taken back", []error{bad, nil}, true, false, false, false},
		{"nor certain to be gone", []error{bad, bad}, true, false, true, false},
		{"no folder", nil, false, false, false, false},
	} {
		state := filepath.Join(t.TempDir(), "session.db")
		if !c.folder {
			state = filepath.Join(t.TempDir(), "missing", "session.db")
		}
		started, pending := startReset(state, func(string) error {
			err := c.syncs[0]
			c.syncs = c.syncs[1:]
			return err
		})
		_, err := os.Lstat(state + resetMarker)
		if started != c.started || pending != c.pending || (err == nil) != c.marker || len(c.syncs) != 0 {
			t.Errorf("%s: started %v, pending %v, marker %v", c.name, started, pending, err == nil)
		}
	}
}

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
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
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
		if err := saveAdminFile(state+resetMarker, time.Now()); err != nil {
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

// Codex, 2026-12-28: what the page says when it cannot be certain. It must not
// send anyone to a backup that is refused, nor promise that the reset runs.
func TestAnUncertainResetSaysWhatToDo(t *testing.T) {
	passwords, password := testPasswords(t)
	t.Cleanup(func() { syncResetFolder = syncFolder; log.SetOutput(io.Discard) })
	for name, sync := range map[string]func(marker string) error{
		"perhaps gone": func(string) error { return errors.New("disk") },
		"still there": func(marker string) error { // and cannot be removed
			if err := os.Remove(marker); err != nil {
				t.Error(err)
			}
			if err := os.MkdirAll(filepath.Join(marker, "stuck"), 0o700); err != nil {
				t.Error(err)
			}
			return errors.New("disk")
		},
	} {
		state := filepath.Join(t.TempDir(), "state", "session.db")
		if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		marker, backup := state+resetMarker, &backupManager{state: state}
		syncResetFolder = func(string) error { return sync(marker) }
		var logged bytes.Buffer
		log.SetOutput(&logged)
		status, said := 0, ""
		mux := http.NewServeMux()
		registerReset(mux, dashboardConnection{localAdmin: true, backup: backup}, passwords,
			func(context.Context) { t.Error(name, "logged out") }, func() { t.Error(name, "restarted") },
			func(_ http.ResponseWriter, _ *http.Request, code int, text string, _ bool, _ ...string) {
				status, said = code, text
			})
		r := httptest.NewRequest("POST", "/factory-reset", nil)
		r.PostForm = url.Values{"password": {password}, "confirmation": {"RESET"}}
		mux.ServeHTTP(httptest.NewRecorder(), r)
		cancel := "sudo rm -f " + marker + " && sync"
		if status != http.StatusInternalServerError || !strings.Contains(said, "Do not restart") || !strings.Contains(said, "could delete everything") || !strings.Contains(said, cancel) || strings.Contains(said, "ownload") || strings.Contains(said, "Nothing was changed") {
			t.Errorf("%s: %d %s", name, status, said)
		}
		if text := logged.String(); !strings.Contains(text, "may delete everything") || !strings.Contains(text, cancel) {
			t.Errorf("%s, in the log: %s", name, text)
		}
		if backup.mu.TryLock() {
			t.Error(name, "a backup or restore could start")
		}
		if !backup.resetUncertain.Load() {
			t.Error(name, "the Dashboard would still offer a restart")
		}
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

func TestShellQuoted(t *testing.T) {
	for path, want := range map[string]string{
		"/var/lib/ringmeow/state/data.reset": "/var/lib/ringmeow/state/data.reset",
		"/srv/my phone/data.reset":           "'/srv/my phone/data.reset'",
		"/srv/$(id)/data.reset":              "'/srv/$(id)/data.reset'",
		"/srv/Mum's/data.reset":              `'/srv/Mum'\''s/data.reset'`,
	} {
		if got := shellQuoted(path); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
}

// CodeRabbit, 2026-12-28: a data folder given as a relative path. The command
// is typed somewhere else, so it needs the whole path.
func TestAnUncertainResetNamesTheWholePath(t *testing.T) {
	passwords, password := testPasswords(t)
	t.Cleanup(func() { syncResetFolder = syncFolder; log.SetOutput(io.Discard) })
	t.Chdir(t.TempDir())
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join("my  data", "state", "session.db")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	syncResetFolder = func(string) error { return errors.New("disk") }
	log.SetOutput(io.Discard)
	said := ""
	mux := http.NewServeMux()
	registerReset(mux, dashboardConnection{localAdmin: true, backup: &backupManager{state: state}}, passwords, func(context.Context) {}, func() { t.Error("restarted") },
		func(_ http.ResponseWriter, _ *http.Request, _ int, text string, _ bool, _ ...string) { said = text })
	r := httptest.NewRequest("POST", "/factory-reset", nil)
	r.PostForm = url.Values{"password": {password}, "confirmation": {"RESET"}}
	mux.ServeHTTP(httptest.NewRecorder(), r)
	if want := "sudo rm -f '" + filepath.Join(here, state) + resetMarker + "' && sync"; !strings.Contains(said, want) || !strings.Contains(said, filepath.Join(here, "my  data")+" to another disk") {
		t.Fatalf("%s\nwant %s", said, want)
	}
}
