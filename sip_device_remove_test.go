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
	"time"
)

// removePhoneDashboard signs in to a Dashboard whose shared line uses
// registry, and returns a request helper, the session cookies and a form
// token.
func removePhoneDashboard(t *testing.T, saved *sipDevices, registry *registrar, restart func()) (*adminPasswords, func(string, url.Values) *httptest.ResponseRecorder, string) {
	t.Helper()
	old := sipSubnet
	t.Cleanup(func() { sipSubnet = old })
	sipSubnet = func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.1.0/24"), nil }
	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	passwords, err := loadAdminPasswordsForSetup(t.Context(), db, filepath.Join(dir, "credentials.json"), "6001", "disposable initial admin password", "distinct initial SIP password", true)
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := passwords.update(t.Context(), func(v *passwordValues) {
		v.SIPDevices = saved
		v.SIPDeviceNames = map[string]string{"192.168.1.31": "Kitchen phone", "192.168.1.40": "Hall phone"}
	}); err != nil {
		t.Fatal(err)
	}
	bind := netip.MustParseAddr("192.168.1.80")
	connection := dashboardConnection{localAdmin: true, mode: "both", address: bind, savedDevices: passwords.snapshot().SIPDevices, ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp"}
	handler := (&pairing{restart: restart}).dashboardHandler(passwords, callers, registry, nil, connection)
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
	tokenPattern := regexp.MustCompile(`name="token" value="([^"]+)"`)
	token := func(body string) string {
		t.Helper()
		match := tokenPattern.FindStringSubmatch(body)
		if len(match) != 2 {
			t.Fatal("form token missing")
		}
		return match[1]
	}
	page := do("/login", nil)
	cookies = page.Result().Cookies()
	if got := do("/login", url.Values{"token": {token(page.Body.String())}, "replacement": {removePhonePassword}, "confirmation": {removePhonePassword}}); got.Code != http.StatusSeeOther {
		t.Fatalf("setup status %d", got.Code)
	}
	page = do("/login", nil)
	cookies = page.Result().Cookies()
	signin := do("/login", url.Values{"token": {token(page.Body.String())}, "password": {removePhonePassword}})
	cookies = append(cookies, signin.Result().Cookies()...)
	return passwords, do, token(do("/", nil).Body.String())
}

const removePhonePassword = "new independent dashboard password"

func TestRemovePhoneOnlyTheseAddresses(t *testing.T) {
	restarted := make(chan struct{}, 1)
	bind := netip.MustParseAddr("192.168.1.80")
	saved := &sipDevices{Bind: bind.String(), Default: "192.168.1.30", Additional: "192.168.1.31"}
	registry := &registrar{user: "6001", peer: netip.MustParseAddr("192.168.1.30"), approvedPeers: []netip.Addr{netip.MustParseAddr("192.168.1.31")}, access: &sipAccess{bind: bind}, listenAddress: "192.168.1.80:5060", protocol: "udp"}
	passwords, do, form := removePhoneDashboard(t, saved, registry, func() { restarted <- struct{}{} })
	body := do("/", nil).Body.String()
	if !strings.Contains(body, `action="/sip-devices/remove"`) || !strings.Contains(body, "Remove phone and restart") {
		t.Fatal("Phones has no Remove button")
	}
	remove := url.Values{"token": {form}, "device": {"192.168.1.31"}, "password": {removePhonePassword}}
	// A password manager can submit the form by itself: without the
	// confirmation nothing changes.
	if got := do("/sip-devices/remove", remove); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "did not restart") {
		t.Fatalf("unconfirmed remove returned %d", got.Code)
	}
	if passwords.snapshot().SIPDevices.Additional != "192.168.1.31" {
		t.Fatal("unconfirmed remove changed the saved phones")
	}
	remove.Set("restart-confirmed", "yes")
	remove.Set("password", "wrong password")
	if got := do("/sip-devices/remove", remove); got.Code != http.StatusBadRequest || passwords.snapshot().SIPDevices.Additional != "192.168.1.31" {
		t.Fatalf("remove with a wrong password returned %d", got.Code)
	}
	remove.Set("password", removePhonePassword)
	if got := do("/sip-devices/remove", remove); got.Code != http.StatusAccepted || !strings.Contains(got.Body.String(), "Phone removed") {
		t.Fatalf("remove returned %d: %s", got.Code, got.Body.String())
	}
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("remove did not restart Ringmeow")
	}
	after := passwords.snapshot()
	if after.SIPDevices.Default != "192.168.1.30" || after.SIPDevices.Additional != "" {
		t.Fatalf("saved phones after remove: %+v", after.SIPDevices)
	}
	if _, ok := after.SIPDeviceNames["192.168.1.31"]; ok {
		t.Fatal("the removed phone kept its name")
	}
}

func TestDevicesWithout(t *testing.T) {
	bind := netip.MustParseAddr("192.168.1.80")
	main, kitchen, hall := netip.MustParseAddr("192.168.1.30"), netip.MustParseAddr("192.168.1.31"), netip.MustParseAddr("192.168.1.32")
	line := &registrar{peer: main, approvedPeers: []netip.Addr{kitchen, hall}}
	if got, err := devicesWithout(line, bind, main); err != nil || got.Default != "192.168.1.31" || got.Additional != "192.168.1.32" {
		t.Fatalf("removing the main phone: %+v, %v", got, err)
	}
	if got, err := devicesWithout(line, bind, kitchen); err != nil || got.Default != "192.168.1.30" || got.Additional != "192.168.1.32" {
		t.Fatalf("removing an additional phone: %+v, %v", got, err)
	}
	if _, err := devicesWithout(line, bind, netip.MustParseAddr("192.168.1.99")); err != errPhoneNotListed {
		t.Fatalf("removing an unknown phone: %v", err)
	}
	if _, err := devicesWithout(&registrar{peer: main}, bind, main); err == nil || !strings.Contains(err.Error(), "only phone") {
		t.Fatalf("removing the only phone: %v", err)
	}
}

func TestRemovePhoneHomeNetwork(t *testing.T) {
	bind := netip.MustParseAddr("192.168.1.80")
	hall := netip.MustParseAddr("192.168.1.40")
	saved := &sipDevices{Bind: bind.String(), Home: true}
	registry := &registrar{user: "6001", peer: hall, address: netip.AddrPortFrom(hall, 5060), bindingExpiry: time.Now().Add(time.Hour), access: &sipAccess{bind: bind, home: netip.MustParsePrefix("192.168.1.0/24")}, listenAddress: "192.168.1.80:5060", protocol: "udp"}
	restarted := false
	passwords, do, form := removePhoneDashboard(t, saved, registry, func() { restarted = true })
	body := do("/", nil).Body.String()
	if !strings.Contains(body, "Remove this phone from the list?") || strings.Contains(body, "Remove phone and restart") {
		t.Fatal("home-network mode should offer Remove without a restart")
	}
	if got := do("/sip-devices/remove", url.Values{"token": {form}, "device": {"192.168.1.40"}}); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "comes back the next time it logs in") {
		t.Fatalf("remove returned %d", got.Code)
	}
	for _, row := range passwords.sipDeviceStatuses(registry) {
		if row.IP == "192.168.1.40" {
			t.Fatal("the removed phone is still listed")
		}
	}
	if _, state := registry.registrationStatus(); state == "Registered" {
		t.Fatal("the removed phone still counts as registered")
	}
	if _, ok := passwords.snapshot().SIPDeviceNames["192.168.1.40"]; ok {
		t.Fatal("the removed phone kept its name")
	}
	if got := do("/sip-devices/remove", url.Values{"token": {form}, "device": {"192.168.1.40"}}); got.Code != http.StatusBadRequest {
		t.Fatalf("removing it again returned %d", got.Code)
	}
	if restarted {
		t.Fatal("home-network remove restarted Ringmeow")
	}
}
