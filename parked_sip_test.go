package main

import (
	"context"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
)

// parkedSIPFixture gives number A its own line (6002) and B nothing yet.
func parkedSIPFixture(t *testing.T) (ctx context.Context, p *adminPasswords, shared *registrar, admin, a, b, password string, reload func() *adminPasswords) {
	t.Helper()
	ctx = t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	admin = "test admin password long enough"
	p, err = loadAdminPasswords(ctx, db, "", "6001", admin, "test shared SIP password long enough")
	if err != nil {
		t.Fatal(err)
	}
	shared = &registrar{peer: netip.MustParseAddr("192.168.0.254"), protocol: "udp"}
	shared.applyPassword(p.snapshot())
	p.initializeRoutes(shared)
	a, b = "447700900100@s.whatsapp.net", "447700900200@s.whatsapp.net"
	password = "dedicated SIP password number one"
	if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", password, password, "", false); err != nil {
		t.Fatal(err)
	}
	reload = func() *adminPasswords {
		t.Helper()
		next, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
		if err != nil {
			t.Fatal(err)
		}
		next.initializeRoutes(shared)
		return next
	}
	return
}

// WhatsApp ending a link (expiry, or removed on the phone) parks the number's
// own line: switched off at once, kept through a restart, and back with the
// same username and password when the same number is paired again.
func TestOwnLineIsParkedAndComesBackForTheSameNumber(t *testing.T) {
	ctx, p, shared, _, a, b, _, reload := parkedSIPFixture(t)
	route, user := p.accountRoute(a, shared)
	if user != "6002" {
		t.Fatalf("own line not set up: %q", user)
	}
	route.bindingExpiry = time.Now().Add(time.Hour)
	sha := p.snapshot().AccountSIP[a].SHA256
	now := time.Now()
	if err := p.parkAccountSIP(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if _, ok := route.target(); ok || p.outgoingRegistrar("6002", shared) != nil {
		t.Fatal("a parked line must stop working at once")
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("a parked line must not route calls")
	}
	saved := p.snapshot().AccountSIP[a]
	if !saved.PendingPair || !saved.ParkedAt.Equal(now) || saved.User != "6002" {
		t.Fatalf("login not parked: %+v", saved)
	}
	// Parking twice keeps the first time.
	if err := p.parkAccountSIP(ctx, a, now.Add(time.Hour)); err != nil || !p.snapshot().AccountSIP[a].ParkedAt.Equal(now) {
		t.Fatalf("parking again changed the parked time: %v", err)
	}

	// A restart (the 3am update) keeps it parked and switched off.
	p = reload()
	if err := p.pruneOrphanSIP(ctx, nil, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("a restart must keep the login parked and switched off")
	}

	// Another number pairing does not get it.
	if err := p.activatePairedSIP(ctx, b, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(b, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("another number must not get or wake the parked login")
	}

	// The same number pairing again brings it back, unchanged.
	if err := p.activatePairedSIP(ctx, a, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("the same number did not get its own line back")
	}
	saved = p.snapshot().AccountSIP[a]
	if saved.PendingPair || !saved.ParkedAt.IsZero() || saved.SHA256 != sha {
		t.Fatalf("the login came back changed: %+v", saved)
	}
	if p = reload(); p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("the restored line must stay on after a restart")
	}
}

// The 30-day limit also applies when the number pairs again without a
// restart in between; a restored login (undated) still comes back at any age.
func TestParkedLineExpiresWithoutARestart(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		back bool
	}{{parkedSIPKeep, true}, {parkedSIPKeep + time.Minute, false}} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		parkedAt := time.Now()
		if err := p.parkAccountSIP(ctx, a, parkedAt); err != nil {
			t.Fatal(err)
		}
		if err := p.activatePairedSIP(ctx, a, shared, parkedAt.Add(tc.age)); err != nil {
			t.Fatal(err)
		}
		if _, user := p.accountRoute(a, shared); (user == "6002") != tc.back {
			t.Fatalf("paired again after %v: line back = %v, want %v", tc.age, user == "6002", tc.back)
		}
		saved, ok := reload().snapshot().AccountSIP[a]
		if tc.back && (!ok || saved.PendingPair) || !tc.back && ok {
			t.Fatalf("paired again after %v: stored %+v (present %v)", tc.age, saved, ok)
		}
	}
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	next := p.values
	entry := next.AccountSIP[a]
	entry.PendingPair = true
	next.AccountSIP = map[string]accountSIP{a: entry}
	if err := p.persist(ctx, next); err != nil {
		t.Fatal(err)
	}
	p.values = next
	if err := p.activatePairedSIP(ctx, a, shared, time.Now().Add(10*parkedSIPKeep)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("a restored login must come back at any age")
	}
}

func TestParkedLineIsDroppedAfterThirtyDays(t *testing.T) {
	ctx, p, _, _, a, _, _, _ := parkedSIPFixture(t)
	parkedAt := time.Now()
	if err := p.parkAccountSIP(ctx, a, parkedAt); err != nil {
		t.Fatal(err)
	}
	if err := p.pruneOrphanSIP(ctx, nil, parkedAt.Add(parkedSIPKeep)); err != nil || p.snapshot().AccountSIP[a].User != "6002" {
		t.Fatalf("a parked login must wait 30 days: %v", err)
	}
	if err := p.pruneOrphanSIP(ctx, nil, parkedAt.Add(parkedSIPKeep+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("a parked login must be dropped after 30 days")
	}
}

// A login from a backup restored on another installation stays waiting with
// no time limit, as before.
func TestRestoredLoginIsNotDroppedByTheParkingTimeLimit(t *testing.T) {
	ctx, p, _, _, a, _, _, _ := parkedSIPFixture(t)
	next := p.values
	entry := next.AccountSIP[a]
	entry.PendingPair = true
	next.AccountSIP = map[string]accountSIP{a: entry}
	if err := p.persist(ctx, next); err != nil {
		t.Fatal(err)
	}
	p.values = next
	if err := p.pruneOrphanSIP(ctx, nil, time.Now().Add(10*parkedSIPKeep)); err != nil || !p.snapshot().AccountSIP[a].PendingPair {
		t.Fatalf("a restored login must keep waiting: %v", err)
	}
}

// Removing the slot of a number WhatsApp unlinked deletes its parked login,
// but not once that number has been paired again elsewhere.
func TestRemovingTheUnlinkedSlotDeletesOnlyAParkedLogin(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	first := time.Now()
	if err := p.parkAccountSIP(ctx, a, first); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, a, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, first); err != nil || p.snapshot().AccountSIP[a].User != "6002" {
		t.Fatalf("removing an old slot must not delete a line in use again: %v", err)
	}
	// Paired in another slot, then unlinked there too: the first slot's
	// removal must not delete the login that the second slot parked.
	second := first.Add(time.Hour)
	if err := p.parkAccountSIP(ctx, a, second); err != nil {
		t.Fatal(err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, first); err != nil || !p.snapshot().AccountSIP[a].parked() {
		t.Fatalf("an old slot must not delete a login parked later by another slot: %v", err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, second); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("removing the unlinked slot must delete its parked login")
	}
}

// Giving a parked login's username to another number drops the parked one;
// a clash with a line in use is still refused.
func TestNewLoginReplacesAParkedOneWithTheSameUsername(t *testing.T) {
	ctx, p, shared, admin, a, b, password, _ := parkedSIPFixture(t)
	other := "dedicated SIP password number two"
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6002", other, other, "", false); err == nil {
		t.Fatal("a username in use must be refused")
	}
	if err := p.parkAccountSIP(ctx, a, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6002", password, password, "", false); err != nil {
		t.Fatalf("a parked login must give way: %v", err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("the parked login must be dropped")
	}
	if _, user := p.accountRoute(b, shared); user != "6002" {
		t.Fatal("the new number did not get the login")
	}
	if err := p.activatePairedSIP(ctx, a, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("the old number must not come back with a login now in use")
	}
}

// The link ending on the phone or at WhatsApp parks the login; the admin
// unpairing deletes it.
func TestReleaseParksOnlyWhenWhatsAppEndedTheLink(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		parked, forgot := false, false
		pair := &pairing{client: &whatsmeow.Client{}, revoked: revoked,
			parkSIP:   func(context.Context) error { parked = true; return nil },
			forgetSIP: func(context.Context) error { forgot = true; return nil }}
		if err := pair.releaseSIP(t.Context()); err != nil {
			t.Fatal(err)
		}
		if parked != revoked || forgot == revoked {
			t.Fatalf("revoked=%v: parked=%v forgot=%v", revoked, parked, forgot)
		}
	}
}

// A settings save that passed the page's pairing check before WhatsApp ended
// the link must not turn the parked login back on.
func TestStaleSaveCannotWakeAParkedLogin(t *testing.T) {
	ctx, p, shared, admin, a, _, password, _ := parkedSIPFixture(t)
	if err := p.parkAccountSIP(ctx, a, time.Now()); err != nil {
		t.Fatal(err)
	}
	other := "dedicated SIP password number three"
	for _, tc := range []struct{ user, pass string }{{"6002", ""}, {"6002", other}, {"6009", password}} {
		if err := p.changeAccountSIP(ctx, shared, a, admin, tc.user, tc.pass, tc.pass, "", false); err == nil {
			t.Fatalf("save %+v reached a parked login", tc)
		}
		if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
			t.Fatalf("save %+v woke the parked login", tc)
		}
	}
	// Moving the number to the shared line is still allowed and deletes it.
	if err := p.changeAccountSIP(ctx, shared, a, admin, "", "", "", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("choosing the shared line must delete the parked login")
	}
}

// At startup a waiting login whose number has a saved link here is turned on
// (pairing succeeded but turning it on did not); an expired one is dropped.
func TestStartupTurnsOnTheLoginOfALinkedNumber(t *testing.T) {
	ctx, p, shared, admin, a, b, _, reload := parkedSIPFixture(t)
	other := "dedicated SIP password number two"
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6003", other, other, "", false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := p.parkAccountSIP(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if err := p.parkAccountSIP(ctx, b, now.Add(-parkedSIPKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	if err := p.activateLinkedSIP(ctx, map[string]bool{a: true, b: true}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	p.initializeRoutes(shared)
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("the login of a linked number was not turned on at startup")
	}
	if _, ok := p.snapshot().AccountSIP[b]; ok {
		t.Fatal("an expired parked login must be dropped at startup")
	}
	if p = reload(); p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("turning the login on was not saved")
	}
	// A number without a saved link stays parked.
	if err := p.parkAccountSIP(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if err := p.activateLinkedSIP(ctx, nil, now); err != nil || !p.snapshot().AccountSIP[a].parked() {
		t.Fatalf("an unlinked number's login must stay parked: %v", err)
	}
}

// A parked login never blocks the shared line's or the admin's password.
func TestParkedLoginGivesWayToTheSharedLine(t *testing.T) {
	ctx, p, shared, admin, a, _, password, _ := parkedSIPFixture(t)
	if err := p.change(admin, password, password, "", shared); err == nil {
		t.Fatal("a login in use must still be protected")
	}
	if err := p.parkAccountSIP(ctx, a, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.change(admin, password, password, "6002", shared); err != nil {
		t.Fatalf("the shared line must be able to take a parked login's details: %v", err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok || p.snapshot().SIPUser != "6002" {
		t.Fatal("the parked login was not replaced by the shared line")
	}
}

// The login is parked as soon as WhatsApp reports the link ended, before
// waiting for its saved device to be deleted.
func TestLoginIsParkedBeforeTheDeviceIsDeleted(t *testing.T) {
	var parkedAt time.Time
	pair := &pairing{client: &whatsmeow.Client{}, root: t.Context(), paired: true, restart: func() {}, identity: "447700900100@s.whatsapp.net"}
	pair.parkSIP = func(context.Context) error { parkedAt = pair.unlinkedAt; return nil }
	pair.phoneUnpaired(func(context.Context) bool {
		if parkedAt.IsZero() {
			t.Fatal("the login must be parked before the device is deleted")
		}
		return true
	})
	if !parkedAt.Equal(pair.unlinkedAt) || pair.unlinkedID != "447700900100@s.whatsapp.net" {
		t.Fatalf("parked at %v, slot records %v for %q", parkedAt, pair.unlinkedAt, pair.unlinkedID)
	}
}
