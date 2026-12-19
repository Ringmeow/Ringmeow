package main

import (
	"bytes"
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
)

func TestDashboardFirstRunPassword(t *testing.T) {
	dir := t.TempDir()
	const code = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	const password = "new independent dashboard password"
	codePath := filepath.Join(dir, "admin-setup-code")
	if err := os.WriteFile(codePath, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, filepath.Join(dir, "credentials.json"), "6001", code, "distinct local SIP password")
	if err != nil {
		t.Fatal(err)
	}
	passwords.beginSetup(code, codePath)
	handler := (&pairing{}).dashboardHandler(passwords, nil, nil, nil, dashboardConnection{address: netip.MustParseAddr("192.168.0.10")})
	for _, asset := range []string{"login-cartoon.webp", "login-christmas.webp", "ben-plain.svg", "jerry-plain.svg", "ben-santa.svg", "jerry-santa.svg", "ringmeow-logo.svg", "ringmeow-icon.svg", "favicon.svg"} {
		image := httptest.NewRecorder()
		handler.ServeHTTP(image, httptest.NewRequest(http.MethodGet, "/"+asset, nil))
		wantImage, err := dashboardFiles.ReadFile("admin_assets/" + asset)
		mime := "image/webp"
		if strings.HasSuffix(asset, ".svg") {
			mime = "image/svg+xml"
		}
		if err != nil || image.Code != http.StatusOK || image.Header().Get("Content-Type") != mime || !bytes.Equal(wantImage, image.Body.Bytes()) {
			t.Fatalf("%s: embedded login artwork must be available before authentication", asset)
		}
	}
	protected := httptest.NewRecorder()
	handler.ServeHTTP(protected, httptest.NewRequest(http.MethodGet, "/dashboard.js", nil))
	if protected.Code != http.StatusUnauthorized {
		t.Fatal("Dashboard script unexpectedly available before authentication")
	}
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/login", nil))
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(token) != 2 || !strings.Contains(page.Body.String(), "Create the admin password") {
		t.Fatal("Dashboard did not expose initial setup")
	}
	submit := func(remote string, values url.Values, want int) {
		t.Helper()
		values.Set("token", token[1])
		request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(values.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.RemoteAddr = remote
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Fatalf("status %d, want %d", recorder.Code, want)
		}
	}
	valid := url.Values{"setup-code": {code}, "replacement": {password}, "confirmation": {password}}
	submit("192.168.0.11:1234", valid, http.StatusForbidden)
	submit("192.168.0.10:1234", url.Values{"setup-code": {"invalid"}, "replacement": {password}, "confirmation": {password}}, http.StatusBadRequest)
	submit("192.168.0.10:1234", valid, http.StatusSeeOther)
	if passwords.setupPending() {
		t.Fatal("Dashboard remained in setup mode")
	}
	if _, err := os.Stat(codePath); !os.IsNotExist(err) {
		t.Fatal("used setup code was not removed")
	}
	submit("192.168.0.10:1234", url.Values{"password": {code}}, http.StatusUnauthorized)
	submit("192.168.0.10:1234", url.Values{"password": {password}}, http.StatusSeeOther)
}

func TestDebianDashboardFirstRunPassword(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scheme string
		remote string
	}{
		{"LAN over HTTP", "http", "192.168.1.12:1234"},
		{"LAN over HTTPS", "https", "192.168.1.12:1234"},
		{"VPN over HTTPS", "https", "100.102.1.12:1234"},
		{"Public network over HTTP", "http", "203.0.113.12:1234"}, // refused below: plain HTTP setup is only for the local network
		{"Public network over HTTPS", "https", "203.0.113.12:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			path := filepath.Join(dir, "credentials.json")
			passwords, err := loadAdminPasswordsForSetup(t.Context(), db, path, "6001", "disposable initial admin password", "distinct initial SIP password", true)
			if err != nil {
				t.Fatal(err)
			}
			handler := (&pairing{}).dashboardHandler(passwords, nil, nil, nil, dashboardConnection{localAdmin: true, mode: "both"})
			login := tc.scheme + "://192.168.1.80:8443/login"
			page := httptest.NewRecorder()
			get := httptest.NewRequest(http.MethodGet, login, nil)
			get.RemoteAddr = tc.remote
			handler.ServeHTTP(page, get)
			token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
			if len(token) != 2 || strings.Contains(page.Body.String(), `name="setup-code"`) ||
				!strings.Contains(page.Body.String(), `id="setup-submit">`) {
				t.Fatal("Dashboard did not expose code-free initial setup")
			}

			const password = "new independent dashboard password"
			submit := func(remote string, values url.Values, want int) {
				t.Helper()
				values.Set("token", token[1])
				request := httptest.NewRequest(http.MethodPost, login, strings.NewReader(values.Encode()))
				request.RemoteAddr = remote
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, request)
				if recorder.Code != want {
					t.Fatalf("status %d, want %d", recorder.Code, want)
				}
			}
			setup := url.Values{"replacement": {password}, "confirmation": {password}}
			if tc.scheme == "http" && strings.HasPrefix(tc.remote, "203.") {
				submit(tc.remote, setup, http.StatusForbidden)
				if !passwords.setupPending() {
					t.Fatal("plain HTTP setup from a public address created the admin password")
				}
				return
			}
			submit(tc.remote, setup, http.StatusSeeOther)
			submit(tc.remote, setup, http.StatusUnauthorized)
			submit(tc.remote, url.Values{"password": {password}}, http.StatusSeeOther)

			reloaded, err := loadAdminPasswordsForSetup(t.Context(), db, path, "6001", "disposable initial admin password", "distinct initial SIP password", true)
			if err != nil {
				t.Fatal(err)
			}
			if !reloaded.snapshot().GuidePending || !reloaded.snapshot().SharedSIPDisabled || !reloaded.snapshot().OutgoingCalls {
				t.Fatal("unexpected first run defaults")
			}
			if err := reloaded.finishGuide(t.Context()); err != nil {
				t.Fatal(err)
			}
			reloaded, err = loadAdminPasswordsForSetup(t.Context(), db, path, "6001", "disposable initial admin password", "distinct initial SIP password", true)
			if err != nil || reloaded.snapshot().GuidePending {
				t.Fatal("guide dismissal did not persist")
			}
			if reloaded.setupPending() || !reloaded.snapshot().matchesAdmin(password) {
				t.Fatal("Dashboard did not persist completed setup")
			}
		})
	}
}

func TestChristmasThemeMonth(t *testing.T) {
	for month := time.January; month <= time.December; month++ {
		if christmasTheme(time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)) != (month == time.December) {
			t.Fatalf("unexpected seasonal theme in %s", month)
		}
	}
}
