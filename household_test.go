package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow"
)

// Every request the Dashboard answers is either given a page or named here as
// the admin's, so that a new one cannot be forgotten.
func TestEveryRequestHasAnOwner(t *testing.T) {
	adminsOnly := []string{"GET /mfa", "GET /mfa/qr", "POST /mfa", "POST /menu", "POST /guide/finish", "POST /whats-new", "POST /voicemail/on"}
	public := []string{"GET /login", "POST /login", "GET /forgot", "POST /forgot", "POST /reset"}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{"GET /": true, "GET /dashboard.js": true}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`HandleFunc\("([A-Z]+ /[^"]*)"`).FindAllStringSubmatch(string(source), -1) {
			route := m[1]
			if route == "GET /{$}" || route == "GET /" {
				continue
			}
			seen[route] = true
			_, known := routePages[route]
			if known == (slices.Contains(adminsOnly, route) || slices.Contains(public, route)) && route != "POST /dnd" {
				t.Errorf("%s: give it a page in routePages, or name it here as the admin's", route)
			}
		}
	}
	names := []string{""}
	for _, page := range menuPages {
		names = append(names, page.ID)
	}
	for route, page := range routePages {
		if !seen[route] || !slices.Contains(names, page) {
			t.Errorf("%s, page %q: no such request or page", route, page)
		}
	}
}

func TestHouseholdPassword(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sessionNow = func() time.Time { return now }
	t.Cleanup(func() { sessionNow = time.Now })
	const admin, shared = "the admin password for the household test", "three little words"
	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a7", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "the SIP password for the household test")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	restarts := 0
	pair := &pairing{client: &whatsmeow.Client{}, restart: func() { restarts++ }}
	c := dashboardConnection{localAdmin: true, mode: "both", address: netip.MustParseAddr("127.0.0.1"), ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp", backup: &backupManager{state: filepath.Join(dir, "session.db")}}
	h := pair.dashboardHandlerWithLoginClock(passwords, callers, nil, nil, c, func() time.Time { return now })
	token := ""
	request := func(method, route string, body url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		if body == nil {
			body = url.Values{}
		}
		body.Set("token", token)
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
	token = regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(request("GET", "/login", nil, nil).Body.String())[1]
	signIn := func(password string) *http.Cookie {
		t.Helper()
		now = now.Add(15 * time.Second) // past the sign-in rate limit
		w := request("POST", "/login", url.Values{"password": {password}}, nil)
		if w.Code != http.StatusSeeOther {
			return nil
		}
		return w.Result().Cookies()[0]
	}
	signedIn := func(cookie *http.Cookie) bool {
		return cookie != nil && request("GET", "/status", nil, cookie).Code == http.StatusOK
	}
	owner := signIn(admin)
	if !signedIn(owner) || signIn(shared) != nil || signIn("") != nil {
		t.Fatal("before it is set, only the admin password signs in")
	}
	set := func(fields url.Values) int { return request("POST", "/household", fields, owner).Code }
	for name, fields := range map[string]url.Values{
		"wrong admin password": {"password": {"wrong"}, "household": {shared}, "confirm-household": {shared}},
		"not the same":         {"password": {admin}, "household": {shared}, "confirm-household": {shared + "x"}},
		"short":                {"password": {admin}, "household": {"short"}, "confirm-household": {"short"}},
		"the admin's":          {"password": {admin}, "household": {admin}, "confirm-household": {admin}},
	} {
		if got := set(fields); got != http.StatusBadRequest || passwords.snapshot().Household.set() {
			t.Errorf("%s: %d", name, got)
		}
	}
	if got := set(url.Values{"password": {admin}, "household": {shared}, "confirm-household": {shared}}); got != http.StatusOK {
		t.Fatal(got)
	}
	// Two-step verification is the admin's; the household needs no code.
	if err := passwords.update(t.Context(), func(v *passwordValues) { v.MFA.Secret = []byte("12345678901234567890") }); err != nil {
		t.Fatal(err)
	}
	family, other := signIn(shared), signIn(shared)
	if !signedIn(family) || !signedIn(other) || !signedIn(owner) || signIn(admin) != nil || signIn("three little wordz") != nil {
		t.Fatal("signing in with the household password")
	}

	page := request("GET", "/", nil, family).Body.String()
	for _, view := range menuPages {
		section := strings.Contains(page, `data-dashboard-view="`+view.ID+`"`)
		wanted := slices.Contains(usualMenuPages, view.ID)
		if section != wanted {
			t.Errorf("page %s sent to the household: %v", view.ID, section)
		}
	}
	for _, word := range []string{`action="/menu"`, `action="/factory-reset"`, `action="/backup"`, `action="/household"`, `id="setup-guide"`, `action="/whats-new"`} {
		if strings.Contains(page, word) {
			t.Error("sent to the household:", word)
		}
	}
	// Each request is refused unless its page is ticked. The admin's cookie
	// shows that it is the household that is refused, not the form.
	tick := func(pages ...string) {
		t.Helper()
		if err := passwords.update(t.Context(), func(v *passwordValues) { v.Menu = menuSettings{Chosen: true, Pages: pages} }); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	for route, view := range routePages {
		method, path, _ := strings.Cut(route, " ")
		if view == "" {
			continue
		}
		if got := request(method, path, nil, other).Code; got != http.StatusForbidden {
			t.Errorf("%s with nothing ticked: %d", route, got)
		}
	}
	for _, route := range []string{"GET /mfa", "GET /mfa/qr", "POST /mfa", "POST /menu", "POST /guide/finish", "POST /whats-new", "POST /voicemail/on", "POST /dnd", "GET /nothing", "PUT /", "HEAD /qr"} {
		method, path, _ := strings.Cut(route, " ")
		if got := request(method, path, url.Values{"id": {"all"}}, family).Code; got != http.StatusForbidden {
			t.Errorf("%s: %d", route, got)
		}
	}
	if restarts != 0 || passwords.snapshot().Menu.Simple {
		t.Fatal("a refused request did something")
	}
	policy := url.Values{"mode": {"allow-list"}, "unlisted-voicemail": {"yes"}}
	if request("POST", "/call-policy", policy, family); passwords.snapshot().UnlistedVoicemail {
		t.Fatal("the call policy was changed without its page")
	}
	tick("callers", "dnd-all")
	if got := request("POST", "/call-policy", policy, family).Code; got != http.StatusSeeOther || !passwords.snapshot().UnlistedVoicemail {
		t.Fatal("a ticked page must work:", got)
	}
	if menu := passwords.snapshot().Menu; !menu.opens("POST", "/dnd", "all") || menu.opens("POST", "/dnd", "account-1") || menu.opens("POST", "/dnd", "") {
		t.Fatal("Do Not Disturb of one account belongs to WhatsApp accounts")
	}

	// Logging out: the household only itself, the admin everyone.
	if request("POST", "/logout", nil, other); signedIn(other) || !signedIn(family) || !signedIn(owner) {
		t.Fatal("one of the household logged out")
	}
	if got := set(url.Values{"password": {admin}, "household": {"other little words"}, "confirm-household": {"other little words"}}); got != http.StatusOK || signedIn(family) || !signedIn(owner) {
		t.Fatal("a new household password must sign the household out, and nobody else:", got)
	}
	family = signIn("other little words")
	// Guessing the admin password on a page that asks for it is as slow as at
	// the sign-in (CodeRabbit, PR #32).
	tick("passwords")
	guess := func(password string) int {
		return request("POST", "/household", url.Values{"password": {password}, "household": {"four little new words"}, "confirm-household": {"four little new words"}}, family).Code
	}
	now = now.Add(5 * time.Minute) // the sign-ins above count too
	var answers []int
	for range 6 {
		answers = append(answers, guess("a guess"))
	}
	if !slices.Equal(answers, []int{400, 400, 400, 400, 400, 429}) || guess(admin) != http.StatusTooManyRequests || !passwords.snapshot().Household.matches("other little words") {
		t.Fatal("the household can guess the admin password")
	}
	if got := set(url.Values{"password": {admin}, "action": {"off"}}); got != http.StatusOK || signedIn(family) || signIn("other little words") != nil {
		t.Fatal("turned off, it must not work any more:", got)
	}
	if set(url.Values{"password": {admin}, "household": {shared}, "confirm-household": {shared}}); signedIn(family) {
		t.Fatal("turned on again, an old sign-in came back")
	}
	family = signIn(shared)
	if request("POST", "/logout", nil, owner); signedIn(owner) || signedIn(family) {
		t.Fatal("the admin's Log out must sign everyone out")
	}
}
