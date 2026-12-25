package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every element with the hidden attribute stays hidden, whatever its own
// display rule says (buttons such as Use shared line and Fix).
func TestHiddenElementsStayHidden(t *testing.T) {
	css, err := os.ReadFile("admin_assets/dashboard.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains("\n"+string(css), "\n[hidden] { display: none !important; }\n") {
		t.Fatal("dashboard.css lost its rule that keeps hidden elements hidden")
	}
}

// On a tall screen a short page starts right under the top bar: the spare
// height goes to the pages' row, not to the top bar's (which pushed every
// short page down by up to a few hundred pixels).
func TestDashboardSpareHeightGoesBelowThePages(t *testing.T) {
	css, err := os.ReadFile("admin_assets/dashboard.css")
	if err != nil {
		t.Fatal(err)
	}
	rule := "\n.dashboard-page { display: grid; grid-template-columns: 220px minmax(0, 1fr); grid-template-rows: auto 1fr; align-items: start; min-height: 100vh; }\n"
	if !strings.Contains("\n"+string(css), rule) {
		t.Fatal("dashboard.css: the Dashboard grid needs rows auto 1fr, or short pages are pushed down on tall screens")
	}
	// The top bar's logo matches the website's (44px tall on computers).
	if !strings.Contains("\n"+string(css), "\n.brand-image { display: block; width: auto; height: 44px; max-width: 100%; }\n") {
		t.Fatal("dashboard.css: the top bar logo should be 44px tall, as on www.ringmeow.com")
	}
	// A message on a settings page (such as "Webhook saved") is as wide as
	// the settings card below it, not the whole page.
	if !strings.Contains(string(css), "\n.settings-view { max-width: 1100px; }\n") || !strings.Contains(string(css), "\n.notice[data-notice-view]:not([data-notice-view=\"overview\"]) { max-width: 1100px; }\n") {
		t.Fatal("dashboard.css: settings-page messages should be as wide as the settings card")
	}
}

// An update that skips releases still shows their notes, such as the
// warning that older backups no longer restore.
func TestWhatsNewSinceKeepsSkippedNotes(t *testing.T) {
	note := whatsNewSince("1.0.4-1", "1.0.7-1")
	for _, want := range []string{"without saving first", "Only these addresses", "backups from before 1.0.5"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note from 1.0.4 to 1.0.7 lacks %q: %q", want, note)
		}
	}
	if note := whatsNewSince("1.0.6-1", "1.0.7-1"); note != whatsNew("1.0.7-1") {
		t.Fatalf("note from 1.0.6: %q", note)
	}
	if note := whatsNewSince("", "1.0.7-1"); note != whatsNew("1.0.7-1") {
		t.Fatalf("note for a new installation: %q", note)
	}
	// Skipping more than three releases still shows every note (CodeRabbit,
	// PR #19): from 1.0.20 to 1.0.24 that includes 1.0.21.
	note = whatsNewSince("1.0.20-1", "1.0.24-1")
	for _, v := range []string{"1.0.24", "1.0.23", "1.0.22", "1.0.21"} {
		if !strings.Contains(note, whatsNew(v+"-1")) {
			t.Fatalf("note from 1.0.20 to 1.0.24 lacks the %s note", v)
		}
	}
	if strings.Contains(note, whatsNew("1.0.20-1")) {
		t.Fatal("note from 1.0.20 repeats the 1.0.20 note")
	}
	// From 1.0.0 to the newest version, every later note shows.
	note = whatsNewSince("1.0.0-1", noteVersions[0]+"-1")
	for _, v := range noteVersions[:len(noteVersions)-1] {
		if !strings.Contains(note, whatsNew(v+"-1")) {
			t.Fatalf("note from 1.0.0 to the newest lacks the %s note", v)
		}
	}
	if compareVersions("1.0.10", "1.0.9") <= 0 || compareVersions("1.0.5", "1.0.5") != 0 {
		t.Fatal("versions compare as text")
	}
}

// Add a phone never takes a login away from a phone that is using it.
func TestAddAPhoneNeverTakesALoginInUse(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_LAB_MD5", "0")
	deskPhone := netip.MustParseAddr("192.168.0.30")
	access := &sipAccess{bind: netip.MustParseAddr("192.168.0.111")}
	route := &registrar{access: access, peer: deskPhone, user: "6001", password: homeTestPassword, protocol: "udp",
		address: netip.AddrPortFrom(deskPhone, 5060), bindingExpiry: time.Now().Add(time.Hour)}
	if _, err := access.startAddPhone(netip.MustParsePrefix("192.168.0.0/24"), time.Now()); err != nil {
		t.Fatal(err)
	}
	softphone := netip.MustParseAddr("192.168.0.60")
	if code := registerFrom(t, route, softphone, homeTestPassword); code == 200 || route.device() != deskPhone {
		t.Fatalf("a second phone took over the login in use (%d, device %s)", code, route.device())
	}
	// Once the desk phone's login has run out, the login is free.
	route.mu.Lock()
	route.bindingExpiry = time.Now().Add(-time.Second)
	route.mu.Unlock()
	if code := registerFrom(t, route, softphone, homeTestPassword); code != 200 || route.device() != softphone {
		t.Fatalf("a free login was refused (%d, device %s)", code, route.device())
	}
}

// When challenges are full, the one that runs out first makes room.
func TestOldestChallengeMakesRoom(t *testing.T) {
	route := &registrar{}
	now := time.Now()
	first := netip.MustParseAddr("192.168.0.1")
	for i := range maxPendingNonces {
		route.storeNonce(netip.AddrFrom4([4]byte{192, 168, 0, byte(i + 1)}), sipNonce{value: "n", expires: now.Add(time.Minute + time.Duration(i)*time.Second)}, now)
	}
	route.storeNonce(netip.MustParseAddr("192.168.1.1"), sipNonce{value: "n", expires: now.Add(2 * time.Minute)}, now)
	if _, kept := route.nonces[first]; kept || len(route.nonces) != maxPendingNonces {
		t.Fatalf("the oldest challenge was not the one removed (%d kept)", len(route.nonces))
	}
}

// Dedicated logins that used the old default device stay with it when Add a
// phone gives the shared line a new phone.
func TestAddAPhoneKeepsAccountsOnTheirDevice(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	p, err := loadAdminPasswords(ctx, db, "", "6001", "admin password for the home network test", "shared SIP password for the home network test")
	if err != nil {
		t.Fatal(err)
	}
	defer func(old func(netip.Addr) (netip.Prefix, error)) { sipSubnet = old }(sipSubnet)
	sipSubnet = func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/24"), nil }
	bind := netip.MustParseAddr("192.168.0.111")
	fritz := netip.MustParseAddr("192.168.0.30")
	if err := p.update(ctx, func(v *passwordValues) {
		v.SIPDevices = &sipDevices{Bind: bind.String(), Default: fritz.String()}
		v.AccountSIP = map[string]accountSIP{"second": {User: "6002", SHA256: "x", Fingerprint: [32]byte{1}}}
	}); err != nil {
		t.Fatal(err)
	}
	connection := dashboardConnection{address: bind, savedDevices: p.snapshot().SIPDevices}
	shared := &registrar{peer: fritz, user: "6001"}
	p.initializeRoutes(shared)
	phone := netip.MustParseAddr("192.168.0.42")
	shared.peer = phone
	if _, err := p.keepLearnedPhone(ctx, connection, shared, shared, phone); err != nil {
		t.Fatal(err)
	}
	if got := p.snapshot().AccountSIP["second"].PeerIP; got != fritz.String() {
		t.Fatalf("the dedicated login moved to %q, want it kept on %s", got, fritz)
	}
}
