package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow"
)

// The Dashboard signs out after 30 minutes without the admin doing anything,
// and 8 hours after signing in whatever happens. Pages refreshing themselves
// do not keep it signed in; clicks (the /activity signal), saves and page
// loads do. Signing in again goes back to the section the admin was on.
func TestDashboardSignsOutAfter30MinutesWithoutUse(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sessionNow = func() time.Time { return now }
	t.Cleanup(func() { sessionNow = time.Now })

	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a7", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	password := "independent idle test dashboard password"
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", password, "independent idle test SIP password")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	pair := &pairing{client: &whatsmeow.Client{}, restart: func() {}}
	c := dashboardConnection{localAdmin: true, mode: "both", address: netip.MustParseAddr("127.0.0.1"), ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp"}
	h := pair.dashboardHandlerWithLoginClock(passwords, callers, nil, nil, c, func() time.Time { return now })
	request := func(method, route string, body url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://192.168.50.10:8443"+route, strings.NewReader(body.Encode()))
		r.RemoteAddr = "192.168.50.11:12000"
		if method == "POST" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := request("GET", "/login", nil, nil)
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())[1]
	signIn := func(view string) (*http.Cookie, string) {
		t.Helper()
		now = now.Add(15 * time.Second) // past the sign-in rate limit
		w := request("POST", "/login", url.Values{"token": {token}, "password": {password}, "view": {view}}, nil)
		if w.Code != 303 || len(w.Result().Cookies()) != 1 {
			t.Fatalf("sign in: %d %s", w.Code, w.Body)
		}
		return w.Result().Cookies()[0], w.Header().Get("Location")
	}
	signedIn := func(cookie *http.Cookie) bool { return request("GET", "/status", nil, cookie).Code == 200 }
	wait := func(d time.Duration) { now = now.Add(d) }

	// A page left open, refreshing its status, signs out after 30 minutes.
	cookie, _ := signIn("")
	for range 29 {
		wait(time.Minute)
		if !signedIn(cookie) {
			t.Fatalf("signed out after %s of status refreshes only", now.Sub(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)))
		}
	}
	wait(time.Minute)
	if signedIn(cookie) {
		t.Fatal("still signed in after 30 minutes of status refreshes only")
	}

	// Clicking (the /activity signal), saving or loading a page each restart
	// the 30 minutes.
	cookie, _ = signIn("")
	for i, act := range []func() int{
		func() int { return request("POST", "/activity", url.Values{"token": {token}}, cookie).Code },
		func() int { return request("GET", "/", nil, cookie).Code },
		func() int {
			return request("POST", "/call-policy", url.Values{"token": {token}, "mode": {"all"}}, cookie).Code
		},
	} {
		cookie, _ = signIn("")
		wait(25 * time.Minute)
		if code := act(); code >= 400 {
			t.Fatalf("activity %d refused: %d", i, code)
		}
		wait(25 * time.Minute)
		if !signedIn(cookie) {
			t.Fatalf("signed out 25 minutes after activity %d", i)
		}
	}
	// The activity signal without the form token is refused, and does not count.
	cookie, _ = signIn("")
	wait(25 * time.Minute)
	if code := request("POST", "/activity", nil, cookie).Code; code != http.StatusForbidden {
		t.Fatalf("activity without a token: %d", code)
	}
	wait(5 * time.Minute)
	if signedIn(cookie) {
		t.Fatal("a refused activity signal kept the session")
	}

	// However busy, a session ends 8 hours after signing in.
	cookie, _ = signIn("")
	for range 8 * 4 {
		wait(15 * time.Minute)
		if request("POST", "/activity", url.Values{"token": {token}}, cookie).Code != http.StatusNoContent {
			break
		}
	}
	if signedIn(cookie) || now.Before(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)) {
		t.Fatal("a busy session outlived 8 hours")
	}

	// Signing in again goes back to the section the admin was on, and
	// nowhere else.
	for view, want := range map[string]string{"call-history": "/#call-history", "backup": "/#backup", "": "/", "//evil.example": "/", "Call": "/", "a/b": "/", strings.Repeat("a", 41): "/"} {
		if _, got := signIn(view); got != want {
			t.Fatalf("view %q led to %q, want %q", view, got, want)
		}
	}
	if body := request("GET", "/login?signedout=expired&view=webhook", nil, nil).Body.String(); !strings.Contains(body, "You were signed out to keep your Dashboard safe") {
		t.Fatal("no message after being signed out")
	}
}

// After a save the address is the section's page (such as /webhook) with
// nothing after #, so signing out must fall back to the section on screen.
// Checked in Chromium on the rendered Dashboard (Codex's case, 1.0.23).
func TestSignedOutRemembersTheSectionOnScreen(t *testing.T) {
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), `if (!valid(view)) view = document.querySelector("[data-dashboard-view]:not([hidden])")?.dataset.dashboardView;`) {
		t.Fatal("dashboard.js: signing out must fall back to the section on screen when the address has no #")
	}
}
