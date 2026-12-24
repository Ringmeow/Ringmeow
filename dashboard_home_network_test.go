package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestDashboardHomeNetworkAndAddAPhone(t *testing.T) {
	defer func(old func(netip.Addr) (netip.Prefix, error)) { sipSubnet = old }(sipSubnet)
	sipSubnet = func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.1.0/24"), nil }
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
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	bind := netip.MustParseAddr("192.168.1.80")
	saved := &sipDevices{Bind: bind.String(), Default: "192.168.1.30"}
	if err := passwords.update(t.Context(), func(v *passwordValues) { v.SIPDevices = saved }); err != nil {
		t.Fatal(err)
	}
	connection := dashboardConnection{localAdmin: true, mode: "both", address: bind, savedDevices: passwords.snapshot().SIPDevices, ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp"}
	registry := &registrar{user: "6001", peer: netip.MustParseAddr("192.168.1.30"), access: &sipAccess{bind: bind}, listenAddress: "192.168.1.80:5060", protocol: "udp"}
	handler := (&pairing{restart: func() {}}).dashboardHandler(passwords, callers, registry, nil, connection)
	const base = "https://192.168.1.80:8443"
	do := func(method, path string, values url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		var request *http.Request
		if values == nil {
			request = httptest.NewRequest(method, base+path, nil)
		} else {
			request = httptest.NewRequest(method, base+path, strings.NewReader(values.Encode()))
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
	cookies := append(page.Result().Cookies(), signin.Result().Cookies()...)
	body := do(http.MethodGet, "/", nil, cookies).Body.String()
	for _, want := range []string{"Any phone on my home network (192.168.1.0/24)", `value="exact" checked`, "Add a phone", "from any IP address on your home network (192.168.1.0/24)"} {
		if !strings.Contains(body, want) {
			t.Errorf("Dashboard lacks %q", want)
		}
	}
	form := token(body)
	addPhone := func() addPhoneStatus {
		t.Helper()
		var status struct{ AddPhone *addPhoneStatus }
		if err := json.NewDecoder(do(http.MethodGet, "/status", nil, cookies).Body).Decode(&status); err != nil || status.AddPhone == nil {
			t.Fatalf("status without Add a phone: %v", err)
		}
		return *status.AddPhone
	}
	if got := do(http.MethodPost, "/sip-devices/add-phone", url.Values{"token": {form}, "action": {"start"}}, cookies); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Waiting for a new phone until") {
		t.Fatalf("Add a phone returned %d", got.Code)
	}
	if status := addPhone(); !status.Active || status.Network != "192.168.1.0/24" {
		t.Fatalf("Add a phone status %+v", status)
	}
	if got := do(http.MethodPost, "/sip-devices/add-phone", url.Values{"token": {form}, "action": {"stop"}}, cookies); got.Code != http.StatusOK {
		t.Fatalf("stopping Add a phone returned %d", got.Code)
	}
	if addPhone().Active {
		t.Fatal("Add a phone still waiting after Stop")
	}
	// Choosing the home network needs no device address.
	fields := url.Values{"token": {form}, "sip-access": {"home"}, "default-peer": {"10.8.0.5"}, "additional-peers": {"192.168.1.31"}, "password": {password}}
	// A password manager can fill in the password and submit the form by
	// itself. Without the confirmation nothing is saved and nothing restarts.
	before := passwords.snapshot().SIPDevices
	if got := do(http.MethodPost, "/sip-devices", fields, cookies); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "did not restart") {
		t.Fatalf("unconfirmed SIP device change returned %d", got.Code)
	}
	if after := passwords.snapshot().SIPDevices; !reflect.DeepEqual(before, after) {
		t.Fatalf("unconfirmed SIP device change was saved: %+v", after)
	}
	fields.Set("restart-confirmed", "yes")
	got := do(http.MethodPost, "/sip-devices", fields, cookies)
	if got.Code != http.StatusAccepted {
		t.Fatalf("saving home-network mode returned %d: %s", got.Code, got.Body.String())
	}
	devices := passwords.snapshot().SIPDevices
	if devices == nil || !devices.Home || devices.Bind != bind.String() || devices.Default != "" || devices.Additional != "" {
		t.Fatalf("saved devices %+v, want home-network mode on %s", devices, bind)
	}
	// After the restart, home-network mode has no Add a phone.
	registry.access.home = netip.MustParsePrefix("192.168.1.0/24")
	body = do(http.MethodGet, "/", nil, cookies).Body.String()
	if strings.Contains(body, "data-add-phone") || !strings.Contains(body, `value="home" checked`) {
		t.Fatal("home-network mode still offers Add a phone")
	}
	if got := do(http.MethodPost, "/sip-devices/add-phone", url.Values{"token": {form}, "action": {"start"}}, cookies); got.Code != http.StatusConflict {
		t.Fatalf("Add a phone in home-network mode returned %d", got.Code)
	}
}
