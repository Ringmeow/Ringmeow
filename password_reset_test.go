package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow"
)

func TestForgottenPassword(t *testing.T) {
	directory, key := t.TempDir(), strings.Repeat("a1", 32)
	state := filepath.Join(directory, "session.db")
	db, err := openSessionDB(state, key)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old, fresh := "the password that was forgotten", "the password that is chosen now"
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", old, "original sip password 8005")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, directory)
	if err != nil {
		t.Fatal(err)
	}
	type mail struct{ to, subject, text string }
	mails := make(chan mail, 10)
	before := sendAlertEmail
	sendAlertEmail = func(_ context.Context, s alertSettings, subject, text string) error {
		mails <- mail{s.To, subject, text}
		return nil
	}
	defer func() { sendAlertEmail = before }()
	var elapsed atomic.Int64
	start := time.Now()
	file := filepath.Join(directory, resetCodeFile)
	if err := os.WriteFile(file, []byte("left by an earlier run"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := httptest.NewServer((&pairing{client: &whatsmeow.Client{}, restart: func() {}}).dashboardHandlerWithLoginClock(passwords, callers, &registrar{user: "6001"}, nil,
		dashboardConnection{localAdmin: true, backup: &backupManager{db: db, state: state, config: directory, key: key, user: "6001"}}, func() time.Time { return start.Add(time.Duration(elapsed.Load())) }))
	defer service.Close()
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a code from before the restart is still there")
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(res *http.Response, err error) (int, string, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body), res.Header.Get("Location")
	}
	get := func(path string) (int, string, string) { t.Helper(); return do(client.Get(service.URL + path)) }
	_, page, _ := get("/login")
	if !strings.Contains(page, `href="/forgot"`) {
		t.Fatal("the sign-in page has no link")
	}
	token := regexp.MustCompile(`name="token" value="([A-Z2-7]+)"`).FindStringSubmatch(page)[1]
	post := func(path string, fields url.Values) (int, string, string) {
		t.Helper()
		elapsed.Add(int64(12 * time.Second)) // clear of the sign-in limits
		fields.Set("token", token)
		return do(client.PostForm(service.URL+path, fields))
	}
	arrived := func() mail {
		t.Helper()
		select {
		case m := <-mails:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("no e-mail arrived")
			return mail{}
		}
	}
	reset := func(code, password string) (int, string, string) {
		t.Helper()
		return post("/reset", url.Values{"code": {code}, "replacement": {password}, "confirmation": {password}})
	}
	code := func() string {
		t.Helper()
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}

	// Before a code was asked for, nothing works, not even an empty one.
	for _, guess := range []string{"", "AAAA-AAAA-AAAA-AAAA"} {
		if status, _, _ := reset(guess, fresh); status != http.StatusBadRequest {
			t.Fatalf("%q: %d", guess, status)
		}
	}
	// Off by default: the code is only on the server, for its owner alone.
	if status, _, to := post("/forgot", url.Values{}); status != http.StatusSeeOther || to != "/forgot?code=1" {
		t.Fatal(status, to)
	}
	first := code()
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 || len(first) != 19 {
		t.Fatal(info, err, len(first))
	}
	if _, page, _ := get("/forgot?code=1"); strings.Contains(page, first) || strings.Contains(page, "e-mail address") || !strings.Contains(page, "sudo cat "+file) {
		t.Fatal("the page shows the code, promises an e-mail, or lacks the command")
	}
	select {
	case m := <-mails:
		t.Fatal("an e-mail although that is off:", m.subject)
	case <-time.After(100 * time.Millisecond):
	}
	// Asking again keeps the code, so nobody can end one in use.
	if post("/forgot", url.Values{}); code() != first {
		t.Fatal("asking again replaced a code in use")
	}
	// A wrong code, a wrong form token and a short password change nothing.
	if status, _, _ := reset("AAAA-AAAA-AAAA-AAAA", fresh); status != http.StatusBadRequest {
		t.Fatal(status)
	}
	if status, _, _ := do(client.PostForm(service.URL+"/reset", url.Values{"token": {"wrong"}, "code": {first}, "replacement": {fresh}, "confirmation": {fresh}})); status != http.StatusForbidden {
		t.Fatal(status)
	}
	if status, _, _ := reset(first, "short"); status != http.StatusBadRequest || !passwords.snapshot().matchesAdmin(old) {
		t.Fatal(status)
	}
	// It runs out after 15 minutes.
	elapsed.Add(int64(resetCodeLife))
	if status, _, _ := reset(first, fresh); status != http.StatusBadRequest {
		t.Fatal("an old code still works:", status)
	}

	// John, 2026-12-28: by e-mail without being asked, once the e-mail settings
	// are filled in. Signed in, it can be switched off with the password.
	if status, _, _ := post("/login", url.Values{"password": {old}}); status != http.StatusSeeOther {
		t.Fatal(status)
	}
	on := url.Values{"mail-reset": {"yes"}, "password": {old}}
	if status, message, _ := post("/password-reset", on); status != http.StatusOK || passwords.snapshot().canMailReset() {
		t.Fatal("without e-mail settings:", status, message)
	}
	if err := passwords.update(t.Context(), func(v *passwordValues) {
		v.Alerts = alertSettings{To: "me@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10}
	}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := post("/password-reset", url.Values{"password": {"not the password at all, no"}}); status != http.StatusForbidden || !passwords.snapshot().canMailReset() {
		t.Fatal("switched off with a wrong password:", status)
	}

	// Now the code is e-mailed too, once however often it is asked for, and
	// the e-mail has no link.
	post("/forgot", url.Values{})
	post("/forgot", url.Values{})
	second := code()
	m := arrived()
	if second == first || m.to != "me@example.com" || !strings.Contains(m.text, second) || strings.Contains(m.text, "http") {
		t.Fatal(m)
	}
	select {
	case m := <-mails:
		t.Fatal("a second e-mail:", m.subject)
	case <-time.After(100 * time.Millisecond):
	}
	// Another address, or turning reset by e-mail off, ends a code that was
	// already sent, and the next one goes to the new address.
	if err := passwords.update(t.Context(), func(v *passwordValues) { v.Alerts.To = "new@example.com" }); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := reset(second, fresh); status != http.StatusBadRequest {
		t.Fatal("a code sent to the old address still works:", status)
	}
	post("/forgot", url.Values{})
	moved := code()
	if m := arrived(); m.to != "new@example.com" || moved == second || !strings.Contains(m.text, moved) {
		t.Fatal(m)
	}
	if status, _, _ := post("/password-reset", url.Values{"password": {old}}); status != http.StatusOK || passwords.snapshot().canMailReset() {
		t.Fatal(status)
	}
	if status, _, _ := post("/password-reset", on); status != http.StatusOK {
		t.Fatal(status)
	}
	// Turning it on again does not bring the old code back.
	if status, _, _ := reset(moved, fresh); status != http.StatusBadRequest {
		t.Fatal("a mailed code still works after reset by e-mail was turned off:", status)
	}
	post("/forgot", url.Values{})
	if second = code(); second == moved {
		t.Fatal("the ended code was sent again")
	}
	arrived()

	// Two-step verification stays, everyone is signed out, and the code is
	// spent. Spaces and small letters do not matter.
	if err := passwords.update(t.Context(), func(v *passwordValues) {
		v.MFA.Secret, v.MFAVersion = make([]byte, 20), [16]byte{1}
	}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := reset(second, fresh); status != http.StatusBadRequest {
		t.Fatal("a code from before the sign-in settings changed still works:", status)
	}
	post("/forgot", url.Values{})
	third := code()
	arrived()
	if status, _, to := reset(" "+strings.ToLower(strings.ReplaceAll(third, "-", " ")), fresh); status != http.StatusSeeOther || to != "/login?reset=1" {
		t.Fatal(status, to)
	}
	if m := arrived(); !strings.Contains(m.subject, "was reset") {
		t.Fatal(m)
	}
	if v := passwords.snapshot(); !v.matchesAdmin(fresh) || v.matchesAdmin(old) || len(v.MFA.Secret) != 20 {
		t.Fatal("the password was not replaced, or two-step verification was lost")
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the used code is still on the server")
	}
	if status, _, to := get("/"); status != http.StatusSeeOther || to != "/login" {
		t.Fatal("still signed in after the reset:", status)
	}
	if status, _, _ := post("/login", url.Values{"password": {fresh}}); status != http.StatusUnauthorized {
		t.Fatal("signed in without the second step:", status)
	}
	if status, _, _ := reset(third, old); status != http.StatusBadRequest {
		t.Fatal("a code worked twice:", status)
	}
}

// A new installation has no password to forget: the first visitor chooses it.
func TestForgottenPasswordWaitsForSetup(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswordsForSetup(t.Context(), db, "", "6001", "a random password nobody knows", "original sip password 8005", true)
	if err != nil {
		t.Fatal(err)
	}
	reset := newPasswordReset(passwords, dashboardConnection{}, time.Now)
	if err := reset.ask(); err == nil {
		t.Fatal("a code that nobody can read was reported as made")
	}
	if err := passwords.resetAdmin(passwords.currentResetRound(), "the password that is chosen now", "the password that is chosen now"); err == nil {
		t.Fatal("the setup password was reset")
	}
}

// Codex, 2026-12-28: neither ticked nor unticked, as after a new installation
// or an update, and switched off before there are any e-mail settings.
func TestResetByEmailNeedsNoTick(t *testing.T) {
	mail := alertSettings{To: "me@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10}
	for _, c := range []struct {
		saved string
		off   bool
	}{{`{}`, false}, {`{"NoMailReset":true}`, true}} {
		var values passwordValues
		if err := json.Unmarshal([]byte(c.saved), &values); err != nil {
			t.Fatal(err)
		}
		if values.canMailReset() {
			t.Error(c.saved, "sends a code without e-mail settings")
		}
		if values.Alerts = mail; values.canMailReset() == c.off {
			t.Error(c.saved, "with e-mail settings:", !c.off)
		}
	}
}
