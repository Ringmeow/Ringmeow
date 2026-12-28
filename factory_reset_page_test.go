package main

import (
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// CodeRabbit, 2026-12-28: while it is not certain whether a reset is cancelled,
// the page offers nothing that restarts Ringmeow or the computer, and no backup
// or restore, which would be refused.
func TestThePageAfterAnUncertainReset(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state", "session.db")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := openSessionDB(state, strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswordsForSetup(t.Context(), db, filepath.Join(dir, "credentials.json"), "6001", "disposable initial admin password", "distinct initial SIP password", true)
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	backup := &backupManager{db: db, state: state, settings: passwords}
	accounts := &whatsappAccounts{}
	handler := (&pairing{restart: func() { t.Error("restarted") }}).dashboardHandler(passwords, callers, &registrar{user: "6001"}, accounts, dashboardConnection{localAdmin: true, mode: "both", backup: backup})
	const base = "https://192.168.1.80:8443"
	var cookies []*http.Cookie
	do := func(path string, values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, base+path, nil)
		if values != nil {
			request = httptest.NewRequest(http.MethodPost, base+path, strings.NewReader(values.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		request.RemoteAddr = "192.168.1.12:1234"
		request.Header.Set("Origin", base)
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	token := func(page *httptest.ResponseRecorder) string {
		match := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
		if len(match) != 2 {
			t.Fatal("form token missing")
		}
		return match[1]
	}
	const password = "new independent dashboard password"
	page := do("/login", nil)
	cookies = page.Result().Cookies()
	do("/login", url.Values{"token": {token(page)}, "replacement": {password}, "confirmation": {password}})
	cookies = nil
	page = do("/login", nil)
	cookies = page.Result().Cookies()
	cookies = do("/login", url.Values{"token": {token(page)}, "password": {password}}).Result().Cookies()
	offers := []string{`action="/backup"`, `action="/restore"`, `action="/factory-reset"`, `action="/restart"`, `action="/updates/check"`}
	page = do("/", nil)
	for _, form := range offers {
		if !strings.Contains(page.Body.String(), form) {
			t.Fatal("before the reset, the page has no ", form)
		}
	}
	t.Cleanup(func() { syncResetFolder = syncFolder; log.SetOutput(io.Discard) })
	syncResetFolder = func(string) error { return errors.New("disk") }
	log.SetOutput(io.Discard)
	form := token(page)
	answer := do("/factory-reset", url.Values{"token": {form}, "password": {password}, "confirmation": {"RESET"}})
	if answer.Code != http.StatusInternalServerError {
		t.Fatal(answer.Code)
	}
	for _, page := range []*httptest.ResponseRecorder{answer, do("/", nil)} {
		for _, form := range append(offers, `action="/system/power"`) {
			if strings.Contains(page.Body.String(), form) {
				t.Error("the page still offers ", form)
			}
		}
	}
	if !strings.Contains(answer.Body.String(), "sudo rm -f "+state+resetMarker) {
		t.Error("the page does not say what to do")
	}
	// The command keeps every space of a folder name when it is copied.
	if css, err := os.ReadFile("admin_assets/dashboard.css"); err != nil || !strings.Contains(string(css), "p.notice[data-notice-view] { white-space: pre-wrap; }") || !regexp.MustCompile(`<p class="notice[^"]*" role="status" data-notice-view="[^"]*">The disk has a problem`).MatchString(answer.Body.String()) {
		t.Error("the message can lose spaces")
	}
	if code := do("/system/power", url.Values{"token": {form}, "action": {"reboot"}, "confirmation": {"RESTART"}}).Code; code != http.StatusServiceUnavailable {
		t.Error("the machine could be restarted: ", code)
	}
}
