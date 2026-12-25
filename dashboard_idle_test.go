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

	// However busy, a session lasts until 8 hours after signing in, and
	// ends then.
	cookie, _ = signIn("")
	signedInAt := now
	for now.Add(15 * time.Minute).Before(signedInAt.Add(8 * time.Hour)) {
		wait(15 * time.Minute)
		if code := request("POST", "/activity", url.Values{"token": {token}}, cookie).Code; code != http.StatusNoContent {
			t.Fatalf("a busy session ended %v after signing in: %d", now.Sub(signedInAt), code)
		}
	}
	wait(signedInAt.Add(8 * time.Hour).Sub(now))
	if request("POST", "/activity", url.Values{"token": {token}}, cookie).Code == http.StatusNoContent || signedIn(cookie) {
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
	// An update page left open polls /status every few seconds. Without the
	// admin's own input it is signed out 30 minutes after their last use;
	// with it, it stays signed in until the 8-hour limit.
	cookie, _ = signIn("")
	lastUse := now
	for now.Add(30 * time.Second).Before(lastUse.Add(30 * time.Minute)) {
		wait(30 * time.Second)
		if !signedIn(cookie) {
			t.Fatalf("update page signed out %v after the last use", now.Sub(lastUse))
		}
	}
	wait(lastUse.Add(30 * time.Minute).Sub(now))
	if signedIn(cookie) {
		t.Fatal("polling from an update page kept the session past 30 minutes without use")
	}
	cookie, _ = signIn("")
	signedInAt = now
	for now.Add(10 * time.Minute).Before(signedInAt.Add(8 * time.Hour)) {
		wait(10 * time.Minute)
		if !signedIn(cookie) {
			t.Fatalf("update page with the admin's input signed out after %v", now.Sub(signedInAt))
		}
		if code := request("POST", "/activity", url.Values{"token": {token}}, cookie).Code; code != http.StatusNoContent {
			t.Fatalf("the admin's input refused after %v: %d", now.Sub(signedInAt), code)
		}
	}
	wait(signedInAt.Add(8 * time.Hour).Sub(now))
	if signedIn(cookie) {
		t.Fatal("an update page with the admin's input outlived 8 hours")
	}
	if body := request("GET", "/login?signedout=update&view=updates", nil, nil).Body.String(); !strings.Contains(body, "Sign in to see how the update went.") || strings.Contains(body, "has restarted") {
		t.Fatal("signing in after an update page was signed out: wrong message")
	}

	// The activity signal arriving as the 30 minutes run out answers signed
	// out and revives nothing (CodeRabbit, PR #18): the clock moves on
	// between the sign-in check and the refresh.
	cookie, _ = signIn("")
	wait(29*time.Minute + 59*time.Second)
	calls := 0
	sessionNow = func() time.Time {
		calls++
		if calls > 1 {
			return now.Add(2 * time.Second)
		}
		return now
	}
	code := request("POST", "/activity", url.Values{"token": {token}}, cookie).Code
	sessionNow = func() time.Time { return now }
	if calls < 2 || code != http.StatusUnauthorized {
		t.Fatalf("activity at the expiry instant: %d after %d clock reads, want 401", code, calls)
	}
	wait(2 * time.Second)
	if signedIn(cookie) {
		t.Fatal("activity at the expiry instant revived the session")
	}

	// Input made within a minute of the last activity signal is sent when
	// the minute is up, with how long ago it happened, and the 30 minutes
	// run from that input, not from when it arrived (CodeRabbit, PR #18).
	activity := func(ago string) int {
		t.Helper()
		body := url.Values{"token": {token}}
		if ago != "-" {
			body.Set("ago", ago)
		}
		return request("POST", "/activity", body, cookie).Code
	}
	cookie, _ = signIn("")
	wait(10 * time.Minute)
	if code := activity("45000"); code != http.StatusNoContent {
		t.Fatalf("activity sent 45 seconds after the input: %d", code)
	}
	wait(30*time.Minute - 45*time.Second - time.Second)
	if !signedIn(cookie) {
		t.Fatal("signed out before 30 minutes after the last input")
	}
	wait(time.Second)
	if signedIn(cookie) {
		t.Fatal("still signed in 30 minutes after the last input")
	}
	// A missing, malformed or negative "ago" counts as now; one longer than
	// the idle limit can never move the last use back past what Ringmeow
	// already knows, so it neither stretches nor shortens the session.
	for _, ago := range []string{"-", "", "soon", "-5000", "0", "1e3", "9223372036854775807", "99999999999999999999"} {
		cookie, _ = signIn("")
		wait(10 * time.Minute)
		if code := activity(ago); code != http.StatusNoContent {
			t.Fatalf("activity with ago %q: %d", ago, code)
		}
		want := 30 * time.Minute
		if ago == "9223372036854775807" {
			want = 20 * time.Minute // capped at the idle limit: back to the sign-in, no earlier
		}
		wait(want - time.Second)
		if !signedIn(cookie) {
			t.Fatalf("ago %q: signed out %s early", ago, time.Second)
		}
		wait(time.Second)
		if signedIn(cookie) {
			t.Fatalf("ago %q: still signed in after %s", ago, want)
		}
	}

	// A wrong password keeps the section to go back to (CodeRabbit, PR #18),
	// and only a checked section name.
	for view, want := range map[string]string{"webhook": `name="view" type="hidden" value="webhook"`, `"><script>`: `name="view" type="hidden" value=""`, "": `name="view" type="hidden" value=""`} {
		now = now.Add(15 * time.Second)
		w := request("POST", "/login", url.Values{"token": {token}, "password": {"not the password"}, "view": {view}}, nil)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("wrong password with view %q: %d, want %s", view, w.Code, want)
		}
	}
	now = now.Add(15 * time.Second)
	if _, got := signIn("webhook"); got != "/#webhook" {
		t.Fatalf("signing in after a wrong password led to %q", got)
	}
}

// The update progress page only polls /status, which never counts as use
// (Codex HOLD at a6bc8c0): no automatic activity, and a signed-out answer
// sends the admin to sign in and check Software updates without claiming
// Ringmeow restarted or the update finished.
func TestUpdateProgressNeverKeepsTheSessionByItself(t *testing.T) {
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	watch := string(js)[strings.Index(string(js), "function watchUpdate("):]
	watch = watch[:strings.Index(watch, "\n}\n")]
	signedOut := watch[strings.Index(watch, "response.status === 401"):]
	signedOut = signedOut[:strings.Index(signedOut, "return;")]
	switch {
	case strings.Contains(watch, "/activity"):
		t.Fatal("dashboard.js: the update progress page must not tell Ringmeow the admin is here by itself")
	case strings.Contains(signedOut, "finish(") || strings.Contains(signedOut, "has restarted"):
		t.Fatal("dashboard.js: a signed-out answer must not claim Ringmeow restarted or the update finished")
	case !strings.Contains(signedOut, `"/login?signedout=update&view=updates"`):
		t.Fatal("dashboard.js: a signed-out answer must send the admin to sign in and see Software updates")
	}
	// Every other request that finds the admin signed out (such as the
	// activity signal) takes the same way while an update is watched: the
	// update branch comes first and returns, so the general sign-in below
	// cannot replace it (CodeRabbit, PR #18).
	general := string(js)[strings.Index(string(js), "function signedOut() {"):]
	general = general[:strings.Index(general, "\n}\n")]
	update := regexp.MustCompile(`(?s)^function signedOut\(\) \{\s*(?://[^\n]*\s*)*if \(document\.getElementById\("update-progress"\)\) \{\s*window\.location\.replace\("/login\?signedout=update&view=updates"\);\s*return;\s*\}`)
	if !update.MatchString(general) {
		t.Fatal("dashboard.js: signedOut must first send the admin to the update sign-in, and return, while an update is watched")
	}
	if strings.Count(general, "window.location.replace(") != 2 || strings.Index(general, "signedout=expired") < strings.Index(general, "return;") {
		t.Fatal("dashboard.js: signedOut's general sign-in must come after the update branch")
	}
	// The activity signal answering signed out goes through signedOut, so
	// it takes the update branch too.
	activity := string(js)[strings.Index(string(js), "// The Dashboard signs out after 30 minutes without use."):]
	activity = activity[:strings.Index(activity, "\n})();\n")]
	if !strings.Contains(activity, `fetch("/activity"`) || !regexp.MustCompile(`if \(response\.status === 401\) signedOut\(\);`).MatchString(activity) || strings.Contains(activity, "window.location") {
		t.Fatal("dashboard.js: a signed-out answer to the activity signal must call signedOut")
	}
}

// Input within a minute of the last activity signal is not dropped: it is
// sent when the minute is up, with how long ago it happened, and only from
// real input, never from a timer by itself (CodeRabbit, PR #18).
func TestActivityInBetweenIsSentWithItsTime(t *testing.T) {
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	activity := string(js)[strings.Index(string(js), "// The Dashboard signs out after 30 minutes without use."):]
	activity = activity[:strings.Index(activity, "\n})();\n")]
	for _, want := range []string{
		"ago: String(ago)", // says how long ago the input was
		"const ago = Math.max(0, Date.now() - input);",
		"sent = input;",                    // the next minute runs from the input reported (PR #19)
		"input = Date.now();",              // every input is remembered
		"later = setTimeout(send, wait);",  // and sent when the minute is up
		"} else if (!later || retrying) {", // with at most one waiting
		"clearTimeout(later);",
	} {
		if !strings.Contains(activity, want) {
			t.Fatalf("dashboard.js activity signal: missing %q", want)
		}
	}
	// One timer waits out the minute after input; the other retries a report
	// that failed (CodeRabbit, PR #20), and only while that input is under 30
	// minutes old, so no timer runs without input.
	if strings.Contains(activity, "setInterval") || strings.Count(activity, "setTimeout(") != 2 ||
		!strings.Contains(activity, "if (reported !== inputs || later || Date.now() + 60000 - input >= 1800000) return;") {
		t.Fatal("dashboard.js: the activity signal must only follow real input, never a repeating timer")
	}
	// A report held up while the tab slept must not restart the minute from
	// when it was sent, or fresh input could wait past the 30 minutes.
	sendFn := activity[strings.Index(activity, "const send = async (leaving = false) => {"):]
	sendFn = sendFn[:strings.Index(sendFn, "\n  };\n")]
	if strings.Contains(sendFn, "sent = Date.now()") {
		t.Fatal("dashboard.js: send must time the next minute from the input it reports, not from when it ran")
	}
	// Only input schedules a signal: the one setTimeout is inside stillHere,
	// which only the input events call.
	still := activity[strings.Index(activity, "const stillHere = () => {"):]
	still = still[:strings.Index(still, "\n  };\n")]
	if !strings.Contains(still, "setTimeout(send") || !strings.Contains(activity, `for (const kind of ["pointerdown", "keydown", "wheel", "touchstart"])`) {
		t.Fatal("dashboard.js: only clicking, typing or scrolling may schedule the activity signal")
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

// Ringmeow's SIP usernames are 1-20 digits, so the FRITZ!Box tip puts the
// letter in the login of an IP phone set up on the FRITZ!Box itself, never
// in Ringmeow's username (Codex HOLD at 8e5f5da).
func TestFRITZBoxTipKeepsRingmeowUsernameDigits(t *testing.T) {
	for _, name := range []string{"docs/SETUP.md", "admin_assets/dashboard.html", "calls.go", ".github/workflows/unix-installers.yml"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if strings.Contains(text, "ringmeow-home") || regexp.MustCompile(`(?i)SIP username with (at least one|a) letter`).MatchString(text) {
			t.Errorf("%s tells people to put a letter in Ringmeow's SIP username, which only takes digits", name)
		}
		if !strings.Contains(text, "IP phone") || !strings.Contains(text, "letter in it") {
			t.Errorf("%s: the FRITZ!Box tip must name the IP phone's login on the FRITZ!Box", name)
		}
	}
}
