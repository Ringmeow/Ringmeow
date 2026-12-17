package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/polymorfa/hypermeow"
)

func TestDashboardStandardCompanionPorts(t *testing.T) {
	for _, tc := range []struct {
		port  int
		mode  string
		local bool
		want  int
	}{
		{8443, "both", true, 0}, {443, "both", true, 80}, {80, "both", true, 443},
		{443, "https", true, 0}, {80, "https", true, 443}, {80, "http", true, 0}, {443, "both", false, 0},
	} {
		c := dashboardConnection{localAdmin: tc.local, mode: tc.mode, ports: servicePorts{Web: tc.port}}
		if got := c.companionPort(); got != tc.want {
			t.Fatalf("%+v: got %d", tc, got)
		}
	}
}
func TestDashboardHTTPDisableRequiresAuthenticatedHTTPS(t *testing.T) {
	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	password := "independent test dashboard password"
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", password, "independent test SIP password")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	pair := &pairing{client: &whatsmeow.Client{}, restart: func() {}}
	c := dashboardConnection{localAdmin: true, httpConfigurable: true, mode: "both", address: netip.MustParseAddr("127.0.0.1"), ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp"}
	h := pair.dashboardHandler(passwords, callers, nil, nil, c)
	request := func(scheme, method, route string, body url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, scheme+"://192.168.50.10:8443"+route, strings.NewReader(body.Encode()))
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
	login := func(scheme string) (string, *http.Cookie) {
		page := request(scheme, "GET", "/login", nil, nil)
		token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())[1]
		w := request(scheme, "POST", "/login", url.Values{"token": {token}, "password": {password}}, nil)
		if w.Code != 303 || len(w.Result().Cookies()) != 1 {
			t.Fatalf("login: %d", w.Code)
		}
		return token, w.Result().Cookies()[0]
	}
	token, cookie := login("http")
	fields := url.Values{"token": {token}, "password": {password}, "web": {"8443"}, "sip": {"5060"}, "http-setting": {"1"}, "restart-confirmed": {"yes"}}
	refused := request("http", "POST", "/ports", fields, cookie)
	if refused.Code != 400 || !strings.Contains(refused.Body.String(), "sign in over HTTPS first") || passwords.snapshot().HTTPDisabled {
		t.Fatal("HTTP was disabled from an insecure session")
	}
	token, cookie = login("https")
	fields.Set("token", token)
	accepted := request("https", "POST", "/ports", fields, cookie)
	if accepted.Code != 202 || !passwords.snapshot().HTTPDisabled || !strings.Contains(accepted.Body.String(), "https://192.168.50.10:8443/") {
		t.Fatalf("secure request did not persist disabled HTTP: %d", accepted.Code)
	}
	reloaded, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil || !reloaded.snapshot().HTTPDisabled {
		t.Fatal("HTTP setting did not survive reload")
	}
}
