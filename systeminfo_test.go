package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSystemInfoParsing(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if got := osPrettyName(write("os-release", "NAME=Debian\nPRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\n")); got != "Debian GNU/Linux 12 (bookworm)" {
		t.Fatalf("os name %q", got)
	}
	route := write("route", "Iface\tDestination\tGateway\tFlags\n"+
		"eth0\t0001A8C0\t00000000\t0001\n"+
		"eth0\t00000000\t0101A8C0\t0003\n")
	if iface, gateway := defaultRoute(route); iface != "eth0" || gateway != "192.168.1.1" {
		t.Fatalf("route %q %q", iface, gateway)
	}
	if iface, gateway := defaultRoute(write("noroute", "Iface\tDestination\n")); iface != "" || gateway != "" {
		t.Fatal("expected no default route")
	}
	if got := memoryUsage(write("meminfo", "MemTotal:       4194304 kB\nMemFree: 1 kB\nMemAvailable:   1048576 kB\n")); got != "3.0 GB of 4.0 GB used (75%)" {
		t.Fatalf("memory %q", got)
	}
	if got := memoryUsage(write("badmem", "MemTotal: 0 kB\n")); got != "" {
		t.Fatalf("memory %q", got)
	}
	if got := formatUptime(26*3600e9 + 5*60e9); got != "1 day, 2 hours" {
		t.Fatalf("uptime %q", got)
	}
	info := readSystemInfo()
	if info.Architecture == "" {
		t.Fatal("architecture missing")
	}
}

func TestMachinePowerRequiresExactWord(t *testing.T) {
	var requested []string
	available := true
	oldAvailable, oldRequest := powerAvailable, powerRequest
	powerAvailable = func() bool { return available }
	powerRequest = func(action string) error { requested = append(requested, action); return nil }
	t.Cleanup(func() { powerAvailable, powerRequest = oldAvailable, oldRequest })

	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswordsForSetup(t.Context(), db, filepath.Join(dir, "credentials.json"), "6001", "disposable initial admin password", "distinct initial SIP password", true)
	if err != nil {
		t.Fatal(err)
	}
	callers := &allowedCallers{path: filepath.Join(dir, "allowlist.json"), blocked: &allowedCallers{path: filepath.Join(dir, "blocklist.json")}}
	registry := &registrar{user: "6001"}
	handler := (&pairing{}).dashboardHandler(passwords, callers, registry, nil, dashboardConnection{localAdmin: true, mode: "both"})
	const base = "https://192.168.1.80:8443"
	const remote = "192.168.1.12:1234"
	do := func(method, path string, values url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		var request *http.Request
		if values == nil {
			request = httptest.NewRequest(method, base+path, nil)
		} else {
			request = httptest.NewRequest(method, base+path, strings.NewReader(values.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		request.RemoteAddr = remote
		request.Header.Set("Origin", base)
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	tokenPattern := regexp.MustCompile(`name="token" value="([^"]+)"`)
	token := func(body string) string {
		match := tokenPattern.FindStringSubmatch(body)
		if len(match) != 2 {
			t.Fatal("form token missing")
		}
		return match[1]
	}
	const password = "new independent dashboard password"
	page := do(http.MethodGet, "/login", nil, nil)
	if got := do(http.MethodPost, "/login", url.Values{"token": {token(page.Body.String())}, "replacement": {password}, "confirmation": {password}}, page.Result().Cookies()); got.Code != http.StatusSeeOther {
		t.Fatalf("setup status %d", got.Code)
	}
	page = do(http.MethodGet, "/login", nil, nil)
	signin := do(http.MethodPost, "/login", url.Values{"token": {token(page.Body.String())}, "password": {password}}, page.Result().Cookies())
	if signin.Code != http.StatusSeeOther {
		t.Fatalf("sign-in status %d", signin.Code)
	}
	cookies := append(page.Result().Cookies(), signin.Result().Cookies()...)
	dashboard := do(http.MethodGet, "/", nil, cookies)
	body := dashboard.Body.String()
	if !strings.Contains(body, "System information") || !strings.Contains(body, `action="/system/power"`) {
		t.Fatal("System page lacks information or power controls")
	}
	form := token(body)
	for _, tc := range []struct {
		action, word string
		want         int
	}{
		{"shutdown", "", 400}, {"shutdown", "yes", 400}, {"shutdown", "shutdown", 400}, {"shutdown", "SHUTDOWN ", 400},
		{"shutdown", "RESTART", 400}, {"reboot", "SHUTDOWN", 400}, {"halt", "SHUTDOWN", 400},
		{"shutdown", "SHUTDOWN", 202}, {"reboot", "RESTART", 202},
	} {
		got := do(http.MethodPost, "/system/power", url.Values{"token": {form}, "action": {tc.action}, "confirmation": {tc.word}}, cookies)
		if got.Code != tc.want {
			t.Fatalf("%s %q: status %d, want %d", tc.action, tc.word, got.Code, tc.want)
		}
	}
	if strings.Join(requested, ",") != "shutdown,reboot" {
		t.Fatalf("requests %v", requested)
	}
	if got := do(http.MethodPost, "/system/power", url.Values{"token": {"invalid"}, "action": {"shutdown"}, "confirmation": {"SHUTDOWN"}}, cookies); got.Code != http.StatusForbidden {
		t.Fatalf("bad token status %d", got.Code)
	}
	if got := do(http.MethodPost, "/system/power", url.Values{"token": {form}, "action": {"shutdown"}, "confirmation": {"SHUTDOWN"}}, nil); got.Code == http.StatusAccepted {
		t.Fatal("power request accepted without a session")
	}
	available = false
	if got := do(http.MethodPost, "/system/power", url.Values{"token": {form}, "action": {"shutdown"}, "confirmation": {"SHUTDOWN"}}, cookies); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable status %d", got.Code)
	}
	if strings.Contains(do(http.MethodGet, "/", nil, cookies).Body.String(), `action="/system/power"`) {
		t.Fatal("power controls shown where unavailable")
	}
	if len(requested) != 2 {
		t.Fatalf("unexpected extra requests %v", requested)
	}
}

func TestPowerRequestIsExactAndPrivate(t *testing.T) {
	old := powerRequestPath
	powerRequestPath = filepath.Join(t.TempDir(), "power-request")
	t.Cleanup(func() { powerRequestPath = old })
	if err := requestPower("reboot"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(powerRequestPath)
	if err != nil || string(data) != "reboot\n" {
		t.Fatalf("request = %q, %v; power-action accepts only an exact word and newline", data, err)
	}
	info, err := os.Lstat(powerRequestPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		t.Fatalf("request mode = %v, %v", info.Mode(), err)
	}
	if old != "/run/ringmeow/power-request" {
		t.Fatalf("power requests must live in the runtime folder, got %s", old)
	}
}
