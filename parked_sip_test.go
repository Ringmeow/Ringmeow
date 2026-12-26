package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store"
)

// Linked devices: two pairings of number A, and one of B.
const (
	devA  = "447700900100:11@s.whatsapp.net"
	devA2 = "447700900100:12@s.whatsapp.net"
	devA3 = "447700900100:13@s.whatsapp.net"
	devB  = "447700900200:11@s.whatsapp.net"
	devB2 = "447700900200:12@s.whatsapp.net"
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
	if _, err := p.parkAccountSIP(ctx, a, devA, now); err != nil {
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
	if _, err := p.parkAccountSIP(ctx, a, devA, now.Add(time.Hour)); err != nil || !p.snapshot().AccountSIP[a].ParkedAt.Equal(now) {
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
	if err := p.activatePairedSIP(ctx, b, devB2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(b, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("another number must not get or wake the parked login")
	}

	// The same number pairing again brings it back, unchanged.
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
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
		if _, err := p.parkAccountSIP(ctx, a, devA, parkedAt); err != nil {
			t.Fatal(err)
		}
		if err := p.activatePairedSIP(ctx, a, devA2, shared, parkedAt.Add(tc.age)); err != nil {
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
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now().Add(10*parkedSIPKeep)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("a restored login must come back at any age")
	}
}

func TestParkedLineIsDroppedAfterThirtyDays(t *testing.T) {
	ctx, p, _, _, a, _, _, _ := parkedSIPFixture(t)
	parkedAt := time.Now()
	if _, err := p.parkAccountSIP(ctx, a, devA, parkedAt); err != nil {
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
	if _, err := p.parkAccountSIP(ctx, a, devA, first); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, devA); err != nil || p.snapshot().AccountSIP[a].User != "6002" {
		t.Fatalf("removing an old slot must not delete a line in use again: %v", err)
	}
	// Paired in another slot, then unlinked there too: the first slot's
	// removal must not delete the login that the second slot parked.
	second := first.Add(time.Hour)
	if _, err := p.parkAccountSIP(ctx, a, devA2, second); err != nil {
		t.Fatal(err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, devA); err != nil || !p.snapshot().AccountSIP[a].parked() {
		t.Fatalf("an old slot must not delete a login parked later by another slot: %v", err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, devA2); err != nil {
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
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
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
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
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
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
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

// After a restart that happened before WhatsApp's saved device was deleted,
// the revoked device is still listed: startup must leave the login parked.
// It comes back only when the link is shown to be live (PairSuccess, or
// WhatsApp accepting the connection).
func TestRestartWithTheOldDeviceKeepsTheLoginParked(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	now := time.Now()
	if _, err := p.parkAccountSIP(ctx, a, devA, now); err != nil {
		t.Fatal(err)
	}
	p = reload()
	if err := p.pruneOrphanSIP(ctx, map[string]bool{a: true}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	p.initializeRoutes(shared)
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("a restart with the revoked device still saved must not turn the login on")
	}
	// The slot rebuilt from that device parks again when WhatsApp reports
	// the link ended; it learns the original parked time.
	if stored, err := p.parkAccountSIP(ctx, a, devA, now.Add(time.Hour)); err != nil || !stored.Equal(now) {
		t.Fatalf("parking again must report the original time: %v %v", stored, err)
	}
	// A live link (PairSuccess or Connected) turns it on.
	if err := p.activatePairedSIP(ctx, a, devA2, shared, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("a live link did not turn the login back on")
	}
}

// A first own login saved for a number on the shared line, after the page
// checked the pairing but after the link ended (or was unpaired), must not
// create a working line.
func TestFirstOwnLoginCannotBeSavedAfterTheLinkEnded(t *testing.T) {
	ctx, p, shared, admin, _, b, _, _ := parkedSIPFixture(t)
	other := "dedicated SIP password number two"
	for name, end := range map[string]func() error{
		"WhatsApp ended it": func() error { _, err := p.parkAccountSIP(ctx, b, devB, time.Now()); return err },
		"unpaired":          func() error { return p.removeAccountSIP(ctx, b) },
	} {
		if err := end(); err != nil {
			t.Fatal(err)
		}
		if err := p.changeAccountSIP(ctx, shared, b, admin, "6003", other, other, "", false); err == nil {
			t.Fatalf("%s: a first own login was saved for an unlinked number", name)
		}
		if _, ok := p.snapshot().AccountSIP[b]; ok {
			t.Fatalf("%s: credentials were stored", name)
		}
		if _, user := p.accountRoute(b, shared); user != "" {
			t.Fatalf("%s: a route was installed", name)
		}
		// Paired again: saving works.
		if err := p.activatePairedSIP(ctx, b, devB2, shared, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := p.changeAccountSIP(ctx, shared, b, admin, "6003", other, other, "", false); err != nil {
			t.Fatalf("%s: saving after pairing again failed: %v", name, err)
		}
		if err := p.changeAccountSIP(ctx, shared, b, admin, "", "", "", "", true); err != nil {
			t.Fatal(err)
		}
	}
}

// WhatsApp accepting the connection is the live-link signal that turns a
// waiting login on; startup no longer does it on its own.
func TestConnectedTurnsAWaitingLoginOn(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	connected := text[strings.Index(text, "case *events.Connected:"):]
	connected = connected[:strings.Index(connected, "case *events.Disconnected:")]
	if !strings.Contains(connected, "passwords.resumeLinkedSIP(ctx, account, device, registry, time.Now())") {
		t.Fatal("Connected must turn a waiting login on")
	}
	if !strings.Contains(connected, "go passwords.keepActivating(pair.root, account, device, registry, 30*time.Second)") {
		t.Fatal("Connected must keep trying when turning the login on fails")
	}
	if strings.Contains(text, "activateLinkedSIP") {
		t.Fatal("startup must not turn waiting logins on from saved devices")
	}
}

// A parked login never blocks the shared line's or the admin's password.
func TestParkedLoginGivesWayToTheSharedLine(t *testing.T) {
	ctx, p, shared, admin, a, _, password, _ := parkedSIPFixture(t)
	if err := p.change(admin, password, password, "", shared); err == nil {
		t.Fatal("a login in use must still be protected")
	}
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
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

// The whole journey with real account slots: WhatsApp ends the link, the slot
// is replaced, a restart rebuilds a slot from the stale device, and removing
// the replacement slot deletes the parked login. A second number shows that
// pairing the same number again brings its login back.
func TestParkedLoginJourneyThroughAccountSlots(t *testing.T) {
	ctx, p, shared, admin, a, b, _, reload := parkedSIPFixture(t)
	other := "dedicated SIP password number two"
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6003", other, other, "", false); err != nil {
		t.Fatal(err)
	}
	newClient := func() *whatsmeow.Client { return whatsmeow.NewClient(&store.Device{}, nil) }
	slot := func(identity string) *pairing {
		s := &pairing{id: rand.Text(), client: newClient(), root: t.Context(), restart: func() {}}
		if identity != "" {
			s.identity, s.name, s.paired = identity, "+"+strings.Split(identity, "@")[0], true
			s.device = strings.Replace(identity, "@", ":11@", 1)
		}
		s.useSIPStore(p)
		return s
	}
	accounts := &whatsappAccounts{create: func() *pairing { return slot("") }}
	unlink := func(s *pairing) *pairing {
		t.Helper()
		var once sync.Once
		s.reset = func() {
			once.Do(func() {
				if err := s.releaseSIP(ctx); err != nil {
					t.Fatal(err)
				}
				accounts.replace(s)
			})
		}
		s.phoneUnpaired(func(context.Context) bool { return true })
		return accounts.list()[0] // one slot at a time in this test
	}

	// Number A: WhatsApp ends the link.
	first := slot(a)
	accounts.entries = []*pairing{first}
	unlink(first)
	freshA := accounts.list()[0]
	if freshA == first || freshA.unlinkedID != a {
		t.Fatal("the slot was not replaced with one naming the parked login")
	}
	parkedAt := p.snapshot().AccountSIP[a].ParkedAt
	if !p.snapshot().AccountSIP[a].parked() || !freshA.unlinkedAt.Equal(parkedAt) {
		t.Fatalf("parked %+v, slot records %v", p.snapshot().AccountSIP[a], freshA.unlinkedAt)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("the parked line still routes")
	}

	// Restart before the device was deleted: a slot rebuilt from the stale
	// device gets LoggedOut again and keeps the original parked time.
	p = reload()
	stale := slot(a)
	stale.useSIPStore(p)
	accounts.entries = []*pairing{stale}
	unlink(stale)
	rebuilt := accounts.list()[0]
	if !rebuilt.unlinkedAt.Equal(parkedAt) || !p.snapshot().AccountSIP[a].ParkedAt.Equal(parkedAt) {
		t.Fatalf("the rebuilt slot lost the original parking: slot %v stored %v", rebuilt.unlinkedAt, p.snapshot().AccountSIP[a].ParkedAt)
	}

	// Removing that slot (Remove on the warning) deletes the parked login.
	rebuilt.forgetLocal = func(context.Context) error { return nil }
	if err := rebuilt.forgetDisconnected(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("removing the slot did not delete the parked login")
	}

	// Number B: WhatsApp ends the link, then the same number pairs again.
	second := slot(b)
	accounts.entries = []*pairing{second}
	unlink(second)
	if _, user := p.accountRoute(b, shared); user != "" {
		t.Fatal("B's parked line still routes")
	}
	if err := p.activatePairedSIP(ctx, b, devB2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(b, shared); user != "6003" {
		t.Fatal("pairing B again did not bring its login back")
	}
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6003", "", "", "", false); err != nil {
		t.Fatalf("B's settings cannot be saved after pairing again: %v", err)
	}
}

// A parked login is not listed as needing its password entered again.
func TestParkedLoginIsNotListedForAPasswordRefresh(t *testing.T) {
	values := passwordValues{AccountSIP: map[string]accountSIP{
		"1@s.whatsapp.net": {User: "6002", SHA256: "x", Realm: "old", PendingPair: true, ParkedAt: time.Now()},
		"2@s.whatsapp.net": {User: "6003", SHA256: "x", Realm: "old"},
	}}
	if stale := values.staleSIPLogins(); !slices.Equal(stale, []string{"6003"}) {
		t.Fatalf("stale logins %v", stale)
	}
}

// The 30-day limit holds at startup even when WhatsApp's revoked device is
// still saved, so the number is listed as linked.
func TestParkedLoginExpiresEvenWithTheOldDeviceSaved(t *testing.T) {
	ctx, p, _, _, a, _, _, _ := parkedSIPFixture(t)
	now := time.Now()
	if _, err := p.parkAccountSIP(ctx, a, devA, now.Add(-parkedSIPKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := p.pruneOrphanSIP(ctx, map[string]bool{a: true}, now); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.snapshot().AccountSIP[a]; ok {
		t.Fatal("a login parked over 30 days ago was kept because the old device is still saved")
	}
}

// If the parking cannot be saved, the line is switched off all the same:
// REGISTER and outgoing calls are refused. The next attempt saves it, and a
// new pairing turns the line back on.
func TestLineIsSwitchedOffWhenTheParkingCannotBeSaved(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	failing, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.parkAccountSIP(failing, a, devA, time.Now()); err == nil {
		t.Fatal("the failed save was not reported")
	}
	if p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("the unsaved parking was recorded as if saved")
	}
	if _, user := p.accountRoute(a, shared); user != "" || p.outgoingRegistrar("6002", shared) != nil {
		t.Fatal("the line still works after a failed parking")
	}
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "ringmeow.local"})
	req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: "6002", Host: "ringmeow.local"}})
	req.SetSource(netip.AddrPortFrom(netip.MustParseAddr("192.168.0.254"), 5060).String())
	tx := new(registrarTestTx)
	p.register(shared, req, tx)
	if tx.last != 403 {
		t.Fatalf("REGISTER for the switched-off login returned %d, want 403", tx.last)
	}
	// A new pairing turns the line back on.
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("pairing again did not turn the line back on")
	}
	// Otherwise the next attempt saves the parking.
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !reload().snapshot().AccountSIP[a].parked() {
		t.Fatal("the retried parking was not saved")
	}
}

// A slot kept after WhatsApp ended its link (the old device could not be
// deleted) still has the number. Removing it once the same number is paired
// in another slot must leave that slot's login working and saveable.
func TestRemovingAStaleSlotKeepsTheNumbersNewPairing(t *testing.T) {
	ctx, p, shared, admin, a, _, _, _ := parkedSIPFixture(t)
	stale := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	stale.identity, stale.device, stale.name, stale.paired = a, devA, "+447700900100", true
	stale.useSIPStore(p)
	// Device deletion is never confirmed, so the slot stays as it is.
	timeout, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	stale.root = timeout
	stale.phoneUnpaired(func(context.Context) bool { return false })
	if !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the login was not parked")
	}
	// The same number pairs in a new slot.
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	stale.forgetLocal = func(context.Context) error { return nil }
	if err := stale.forgetDisconnected(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("removing the stale slot deleted the new pairing's login")
	}
	if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", "", "", "", false); err != nil {
		t.Fatalf("removing the stale slot blocked the new pairing's settings: %v", err)
	}
}

// A connection reported just before WhatsApp's logout cannot undo the
// parking; a new pairing still brings the login back.
func TestConnectionCannotUndoAParking(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("a connection undid the parking")
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("pairing again did not bring the login back")
	}
	// After a restart (no parking in this run), a connection turns a
	// waiting login on, as for a restored backup.
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	fresh := reload()
	if err := fresh.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := fresh.accountRoute(a, shared); user != "6002" {
		t.Fatal("a connection after a restart did not turn the waiting login on")
	}
}

// Changing only the admin password never deletes a parked login.
func TestAdminPasswordChangeKeepsAParkedLogin(t *testing.T) {
	ctx, p, _, admin, a, _, password, _ := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.change(admin, password, password, "", nil); err == nil {
		t.Fatal("the admin password took a parked login's password")
	}
	if !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("changing the admin password deleted the parked login")
	}
}

// While a number's own login is switched off, its calls do not ring the
// shared line's phones.
func TestSwitchedOffLoginDoesNotFallBackToTheSharedLine(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Pairing again, but turning the login back on cannot be saved.
	failing, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(failing, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the failed save was not reported")
	}
	route, user := p.accountRoute(a, shared)
	if route == shared || user != "" {
		t.Fatal("a number with its own login fell back to the shared line")
	}
	if _, ok := route.target(); ok {
		t.Fatal("the switched-off login reports a phone")
	}
	// A number without its own login still uses the shared line.
	if route, _ := p.accountRoute("447700900999@s.whatsapp.net", shared); route != shared {
		t.Fatal("a number on the shared line lost it")
	}
}

// After a pairing whose save failed, retries count the 30 days to the
// pairing, and keepActivating turns the line on once saving works.
func TestRetryAfterAFailedPairingSaveCountsFromThePairing(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	start := time.Now().Add(-parkedSIPKeep + time.Hour)
	if _, err := p.parkAccountSIP(ctx, a, devA, start); err != nil {
		t.Fatal(err)
	}
	failing, cancel := context.WithCancel(ctx)
	cancel()
	// Paired within the 30 days, but the save fails.
	if err := p.activatePairedSIP(failing, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the failed save was not reported")
	}
	// The retry comes after the 30 days; the login is still brought back.
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" || p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("a pairing made in time lost the login because the retry came later")
	}
	// keepActivating: park, fail the pairing save, then let it retry.
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(failing, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the failed save was not reported")
	}
	done := make(chan struct{})
	go func() { p.keepActivating(ctx, a, devA2, shared, time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("keepActivating did not finish")
	}
	if route, _ := p.accountRoute(a, shared); route == nil || p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("keepActivating did not turn the login on")
	}
	if _, ok := p.snapshot().AccountSIP[a]; !ok {
		t.Fatal("keepActivating deleted the login")
	}
}

// A slot whose link ended finishes its clean-up (parking again once the old
// device is deleted) after the same number has paired in another slot: the
// new pairing's login stays on and can be saved.
func TestOldSlotCannotParkANewerPairingOfTheSameNumber(t *testing.T) {
	ctx, p, shared, admin, a, _, _, _ := parkedSIPFixture(t)
	unlinkedAt := time.Now()
	if _, err := p.parkAccountSIP(ctx, a, devA, unlinkedAt); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, unlinkedAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if stored, err := p.parkAccountSIP(ctx, a, devA, unlinkedAt); err != nil || !stored.IsZero() {
		t.Fatalf("the old slot's clean-up reported a parking: %v %v", stored, err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" || p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("the old slot's clean-up switched off the new pairing's login")
	}
	if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", "", "", "", false); err != nil {
		t.Fatalf("the old slot's clean-up blocked the new pairing's settings: %v", err)
	}
	// The new pairing's own link ending later still parks it.
	if _, err := p.parkAccountSIP(ctx, a, devA2, unlinkedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the new pairing's own logout did not park its login")
	}
}

// After a restart, a slot rebuilt from the old device gets LoggedOut again.
// If the same number is linked in another slot, that slot's login is left on.
func TestStaleSlotDoesNotParkANumberLinkedInAnotherSlot(t *testing.T) {
	ctx, p, shared, admin, a, _, _, _ := parkedSIPFixture(t)
	accounts := &whatsappAccounts{}
	slot := func(device string) *pairing {
		s := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
		s.identity, s.device, s.name, s.paired = a, device, "+447700900100", true
		s.useSIPStore(p)
		s.linkedElsewhere = func() bool { return accounts.linkedElsewhere(s) }
		return s
	}
	live, stale := slot(devA2), slot(devA)
	accounts.entries = []*pairing{live, stale}
	timeout, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	stale.root = timeout
	stale.phoneUnpaired(func(context.Context) bool { return false })
	if err := stale.releaseSIP(ctx); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" || p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("the stale slot switched off the live slot's login")
	}
	if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", "", "", "", false); err != nil {
		t.Fatalf("the stale slot blocked the live slot's settings: %v", err)
	}
	// With no live slot for the number, the logout parks as before.
	accounts.entries = []*pairing{stale}
	if err := stale.releaseSIP(ctx); err != nil {
		t.Fatal(err)
	}
	if !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the logout did not park the login once no slot held the number")
	}
}

// Removing a slot kept after its link ended (the old device could not be
// deleted) deletes the login even if switching it off could not be saved,
// unless the number has paired since.
func TestRemovingAStaleSlotDeletesALoginWhoseParkingWasNotSaved(t *testing.T) {
	for _, pairedAgain := range []bool{false, true} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		stale := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), restart: func() {}}
		stale.identity, stale.device, stale.name, stale.paired = a, devA, "+447700900100", true
		stale.useSIPStore(p)
		// The parking's save fails (its context has ended), and the device
		// deletion is never confirmed.
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		stale.root = ended
		stale.phoneUnpaired(func(context.Context) bool { return false })
		if p.snapshot().AccountSIP[a].PendingPair {
			t.Fatal("the parking was saved; the test needs it to fail")
		}
		if pairedAgain {
			if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		stale.forgetLocal = func(context.Context) error { return nil }
		if err := stale.forgetDisconnected(ctx, false); err != nil {
			t.Fatal(err)
		}
		_, kept := reload().snapshot().AccountSIP[a]
		if kept != pairedAgain {
			t.Fatalf("paired again %v: login kept %v", pairedAgain, kept)
		}
	}
}

// Only one retry runs per linked device, however often WhatsApp connects.
func TestOneActivationRetryPerDevice(t *testing.T) {
	_, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	p.mu.Lock()
	p.activating = map[string]bool{devA2: true}
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		p.keepActivating(t.Context(), a, devA2, shared, time.Hour)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a second retry started for the same number")
	}
}

// Slot A's link ended; the number paired in slot B and B's link ended too,
// all before A finished its clean-up. A must not take over B's parking (saved
// or not), so removing A leaves B's login for B's slot.
func TestOldSlotDoesNotTakeOverALaterParking(t *testing.T) {
	for _, saved := range []bool{true, false} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		older := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
		unlinkedAt := time.Now().Add(-time.Hour)
		older.identity, older.device, older.name, older.revoked = a, devA, "+447700900100", true
		older.unlinkedID, older.unlinkedDevice, older.unlinkedAt = a, devA, unlinkedAt
		older.useSIPStore(p)
		if _, err := p.parkAccountSIP(ctx, a, devA, unlinkedAt); err != nil {
			t.Fatal(err)
		}
		// Slot B pairs, then its link ends.
		if err := p.activatePairedSIP(ctx, a, devA2, shared, unlinkedAt.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		laterCtx := ctx
		if !saved {
			ended, cancel := context.WithCancel(ctx)
			cancel()
			laterCtx = ended
		}
		laterAt := unlinkedAt.Add(2 * time.Minute)
		if _, err := p.parkAccountSIP(laterCtx, a, devA2, laterAt); (err == nil) != saved {
			t.Fatalf("saved %v: parking B returned %v", saved, err)
		}
		// A finishes its clean-up, then the admin removes A.
		if err := older.releaseSIP(ctx); err != nil {
			t.Fatal(err)
		}
		if !older.unlinkedAt.Equal(unlinkedAt) {
			t.Fatalf("saved %v: slot A took over B's parking time %v", saved, older.unlinkedAt)
		}
		if got := p.snapshot().AccountSIP[a]; saved && !got.ParkedAt.Equal(laterAt) || !saved && got.PendingPair {
			t.Fatalf("saved %v: slot A changed B's parking: %+v", saved, got)
		}
		older.forgetLocal = func(context.Context) error { return nil }
		if err := older.forgetDisconnected(ctx, false); err != nil {
			t.Fatal(err)
		}
		if _, kept := reload().snapshot().AccountSIP[a]; !kept {
			t.Fatalf("saved %v: removing slot A deleted B's login", saved)
		}
	}
}

// Slot A's link ended and parked the login; the number paired in slot B but
// turning the login on could not be saved. Removing A must keep the login for
// B. If B's link then ends, B owns the parking (saved or not): removing A
// still keeps it, and removing B deletes it.
func TestNewerPairingOwnsTheLoginEvenIfTurningItOnWasNotSaved(t *testing.T) {
	for _, bParkSaved := range []bool{true, false} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		unlinkedAt := time.Now().Add(-time.Hour)
		if _, err := p.parkAccountSIP(ctx, a, devA, unlinkedAt); err != nil {
			t.Fatal(err)
		}
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if err := p.activatePairedSIP(ended, a, devA2, shared, unlinkedAt.Add(time.Minute)); err == nil {
			t.Fatal("the test needs turning the login on to fail")
		}
		if err := p.forgetAccountSIP(ctx, "", a, devA); err != nil {
			t.Fatal(err)
		}
		if _, kept := p.snapshot().AccountSIP[a]; !kept {
			t.Fatalf("B park saved %v: removing slot A deleted the login of B's pairing", bParkSaved)
		}
		parkCtx := ctx
		if !bParkSaved {
			parkCtx = ended
		}
		if _, err := p.parkAccountSIP(parkCtx, a, devA2, unlinkedAt.Add(2*time.Minute)); (err == nil) != bParkSaved {
			t.Fatalf("B park saved %v: parking returned %v", bParkSaved, err)
		}
		if err := p.forgetAccountSIP(ctx, "", a, devA); err != nil {
			t.Fatal(err)
		}
		if _, kept := p.snapshot().AccountSIP[a]; !kept {
			t.Fatalf("B park saved %v: removing slot A deleted the login B parked", bParkSaved)
		}
		if err := p.forgetAccountSIP(ctx, "", a, devA2); err != nil {
			t.Fatal(err)
		}
		if _, kept := reload().snapshot().AccountSIP[a]; kept {
			t.Fatalf("B park saved %v: removing slot B kept its parked login", bParkSaved)
		}
	}
}

// After a restart, a slot rebuilt from an old device WhatsApp could not
// delete gets LoggedOut again. If a later pairing of the number (another
// device) parked the login, the old slot does not adopt that parking, and
// removing the old slot keeps it. Its own parking is still adopted.
func TestRebuiltOldDeviceDoesNotAdoptAnotherDevicesParking(t *testing.T) {
	ctx, p, _, _, a, _, _, reload := parkedSIPFixture(t)
	parkedAt := time.Now().Add(-time.Hour)
	if _, err := p.parkAccountSIP(ctx, a, devA2, parkedAt); err != nil {
		t.Fatal(err)
	}
	p = reload()
	if stored, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil || !stored.IsZero() {
		t.Fatalf("the old device adopted another device's parking: %v %v", stored, err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, devA); err != nil {
		t.Fatal(err)
	}
	if got, kept := p.snapshot().AccountSIP[a]; !kept || got.ParkedBy != devA2 || !got.ParkedAt.Equal(parkedAt) {
		t.Fatalf("removing the old device's slot changed the parking: %+v (kept %v)", got, kept)
	}
	if stored, err := p.parkAccountSIP(ctx, a, devA2, time.Now()); err != nil || !stored.Equal(parkedAt) {
		t.Fatalf("the parking device did not adopt its own parking: %v %v", stored, err)
	}
}

// A retry for an old pairing (a running one, or one whose request starts
// only after its slot ended) must not stop the retry of the number's newer
// pairing: each linked device has its own, and the newer one turns the login
// on once saving works.
func TestNewerPairingKeepsItsOwnActivationRetry(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	// The old pairing's retry is running.
	oldSlot, stopOld := context.WithCancel(ctx)
	oldDone := make(chan struct{})
	go func() { p.keepActivating(oldSlot, a, devA, shared, time.Hour); close(oldDone) }()
	for running := false; !running; time.Sleep(time.Millisecond) {
		p.mu.RLock()
		running = len(p.activating) > 0
		p.mu.RUnlock()
	}
	// The newer pairing's retry runs and finishes while the old one runs.
	done := make(chan struct{})
	go func() { p.keepActivating(ctx, a, devA2, shared, time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the newer pairing's retry did not finish")
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("the old pairing's retry blocked the newer one: the login stays off")
	}
	// The old slot ends; a late request from it changes nothing.
	stopOld()
	p.keepActivating(oldSlot, a, devA, shared, time.Millisecond)
	<-oldDone
	if _, user := p.accountRoute(a, shared); user != "6002" || p.snapshot().AccountSIP[a].PendingPair {
		t.Fatal("the newer pairing's retry was dropped: the login stays off")
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.activating) != 0 {
		t.Fatalf("finished retries still recorded: %v", p.activating)
	}
}

// WhatsApp reports a logout on its own goroutine, so it can arrive while the
// pairing handler runs. Turning the login on with the pairing time must not
// undo a parking made by a later logout, and the handler gives the slot its
// identity (and checks it is not revoked) before turning the login on.
func TestPairingCannotUndoALaterLogout(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	pairedAt := time.Now()
	if _, err := p.parkAccountSIP(ctx, a, devA, pairedAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, pairedAt); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the pairing turned on a login its own later logout parked")
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("a connection turned the parked login back on")
	}

	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	paired := text[strings.Index(text, "case *events.PairSuccess:"):]
	paired = paired[:strings.Index(paired, "case *events.Connected:")]
	identity := strings.Index(paired, "pair.identity, pair.device = account, event.ID.String()")
	revoked := strings.Index(paired, "revoked := pair.revoked")
	at := strings.Index(paired, "pairedAt := time.Now()")
	unlock := strings.Index(paired, "pair.mu.Unlock()")
	activate := strings.Index(paired, "passwords.activatePairedSIP(")
	if strings.Count(paired, "passwords.activatePairedSIP(") != 1 || !strings.HasPrefix(paired[activate:], "passwords.activatePairedSIP(ctx, account, event.ID.String(), registry, pairedAt)") {
		t.Fatal("PairSuccess must turn the login on once, with the pairing time taken under pair.mu")
	}
	if identity < 0 || revoked < 0 || at < 0 || !(identity < unlock && revoked < unlock && at < unlock && unlock < activate) {
		t.Fatal("PairSuccess must set the identity, read revoked and take the pairing time under pair.mu before turning the login on")
	}
	if !strings.Contains(paired, "if !revoked {\n\t\t\t\t\tif err := passwords.activatePairedSIP(ctx, account, event.ID.String(), registry, pairedAt)") {
		t.Fatal("PairSuccess must not turn the login on for a slot already revoked")
	}
}

// Slot A parked the login. The number pairs in slot B and B's link ends
// before B's pairing handler turns the login on: B's logout skips (A owns the
// parking), and B's late activation must not turn on the revoked line, nor a
// connection or retry of B's device.
func TestLateActivationOfAnEndedLinkLeavesAnEarlierParking(t *testing.T) {
	ctx, p, shared, _, a, _, _, _ := parkedSIPFixture(t)
	parkedAt := time.Now().Add(-time.Hour)
	if _, err := p.parkAccountSIP(ctx, a, devA, parkedAt); err != nil {
		t.Fatal(err)
	}
	pairedAt := time.Now()
	if stored, err := p.parkAccountSIP(ctx, a, devA2, pairedAt.Add(time.Millisecond)); err != nil || !stored.IsZero() {
		t.Fatalf("B's logout took A's parking: %v %v", stored, err)
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, pairedAt); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the late activation of an ended link turned the login on")
	}
	// A later pairing (a new device) still brings it back.
	if err := p.activatePairedSIP(ctx, a, devA3, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("a new pairing did not bring the login back")
	}
}

// Paired again after the 30 days, but deleting the expired login could not be
// saved; the new link then ends. It must not take the parking over (restarting
// the 30 days): the next pairing still drops the login.
func TestLatePairingCannotRestartTheThirtyDays(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	now := time.Now()
	parkedAt := now.Add(-parkedSIPKeep - time.Hour)
	if _, err := p.parkAccountSIP(ctx, a, devA, parkedAt); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(ended, a, devA2, shared, now); err == nil {
		t.Fatal("the test needs deleting the expired login to fail")
	}
	if _, err := p.parkAccountSIP(ctx, a, devA2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := p.snapshot().AccountSIP[a]; got.ParkedBy != devA || !got.ParkedAt.Equal(parkedAt) {
		t.Fatalf("a pairing after the 30 days took the parking over: %+v", got)
	}
	if err := p.activatePairedSIP(ctx, a, devA3, shared, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("an expired login came back")
	}
	if _, kept := reload().snapshot().AccountSIP[a]; kept {
		t.Fatal("the expired login was kept")
	}

	// Without a later pairing, B's retry (still running for B's slot) still
	// deletes the expired login once saving works.
	ctx, p, shared, _, a, _, _, reload = parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, parkedAt); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ended, a, devA2, shared, now); err == nil {
		t.Fatal("the test needs deleting the expired login to fail")
	}
	if _, err := p.parkAccountSIP(ctx, a, devA2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, kept := reload().snapshot().AccountSIP[a]; kept {
		t.Fatal("the retry did not delete the expired login")
	}
}

// A parked the login; B paired but turning it on could not be saved; then a
// restart (no PairSuccess after it), so nothing in memory says B paired. B's
// Connected is delayed past B's logout, which leaves A's parking alone: the
// delayed Connected and B's retry must not turn the revoked line on.
func TestEndedDeviceCannotTurnTheLoginOnAfterARestart(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	fresh := reload()
	if stored, err := fresh.parkAccountSIP(ctx, a, devA2, time.Now()); err != nil || !stored.IsZero() {
		t.Fatalf("B's logout after the restart took A's parking: %v %v", stored, err)
	}
	if err := fresh.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { fresh.keepActivating(ctx, a, devA2, shared, time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("B's retry kept running")
	}
	if _, user := fresh.accountRoute(a, shared); user != "" || !fresh.snapshot().AccountSIP[a].parked() {
		t.Fatal("an ended device turned the login on after a restart")
	}
	if !reload().snapshot().AccountSIP[a].parked() {
		t.Fatal("the saved login is no longer parked")
	}
}

// A parking whose save failed leaves the saved login looking active. A
// pairing more than 30 days later must not turn it back on.
func TestUnsavedParkingStillExpires(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	parkedAt := time.Now().Add(-parkedSIPKeep - time.Hour)
	if _, err := p.parkAccountSIP(ended, a, devA, parkedAt); err == nil {
		t.Fatal("the test needs the parking's save to fail")
	}
	if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("a pairing after the 30 days turned the login back on")
	}
	if _, kept := reload().snapshot().AccountSIP[a]; kept {
		t.Fatal("the expired login was kept")
	}
}

// A device whose link ends while the same number is linked in another slot
// leaves that slot's login alone, but its link end is still recorded: its own
// pending activation or retry never turns the login on later.
func TestLinkEndIsRecordedWhenAnotherSlotHoldsTheNumber(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// After a restart nothing in memory says the number's link ended.
	p = reload()
	ended := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	ended.identity, ended.device, ended.revoked = a, devA2, true
	ended.unlinkedID, ended.unlinkedDevice, ended.unlinkedAt = a, devA2, time.Now()
	ended.useSIPStore(p)
	ended.linkedElsewhere = func() bool { return true }
	if err := ended.parkSIP(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "" || !p.snapshot().AccountSIP[a].parked() {
		t.Fatal("the ended device's retry turned the login on")
	}
}

// After a restart, a slot rebuilt from an old device is listed (not yet told
// its link ended). Removing it must not delete a login that a later pairing
// (another device) parked; its own parking is still deleted.
func TestRemovingARebuiltOldSlotKeepsAnotherDevicesParking(t *testing.T) {
	for _, own := range []bool{false, true} {
		ctx, p, _, _, a, _, _, reload := parkedSIPFixture(t)
		parker := devA2
		if own {
			parker = devA
		}
		if _, err := p.parkAccountSIP(ctx, a, parker, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		p = reload()
		rebuilt := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
		rebuilt.identity, rebuilt.device, rebuilt.paired = a, devA, true
		rebuilt.useSIPStore(p)
		rebuilt.forgetLocal = func(context.Context) error { return nil }
		if err := rebuilt.forgetDisconnected(ctx, false); err != nil {
			t.Fatal(err)
		}
		if _, kept := reload().snapshot().AccountSIP[a]; kept == own {
			t.Fatalf("own parking %v: login kept %v", own, kept)
		}
	}
}

// Saving another line (another number's own line, or the shared line) with
// the same username or password replaces a parked login, but not once its
// number has paired again and turning the login back on waits for a save.
func TestAnotherLinesSaveKeepsALoginClaimedByANewPairing(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		for _, shared := range []bool{false, true} {
			ctx, p, sharedLine, admin, a, b, password, _ := parkedSIPFixture(t)
			if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
				t.Fatal(err)
			}
			if claimed {
				ended, cancel := context.WithCancel(ctx)
				cancel()
				if err := p.activatePairedSIP(ended, a, devA2, sharedLine, time.Now()); err == nil {
					t.Fatal("the test needs turning the login on to fail")
				}
			}
			var err error
			if shared {
				err = p.change(admin, password, password, "6002", sharedLine)
			} else {
				if err := p.activatePairedSIP(ctx, b, devB, sharedLine, time.Now()); err != nil {
					t.Fatal(err)
				}
				err = p.changeAccountSIP(ctx, sharedLine, b, admin, "6002", password, password, "", false)
			}
			_, kept := p.snapshot().AccountSIP[a]
			if claimed && (err == nil || !kept) || !claimed && (err != nil || kept) {
				t.Fatalf("claimed %v, shared line %v: save error %v, login kept %v", claimed, shared, err, kept)
			}
		}
	}
}

// After a restart the number is live in slot B, and an old device's slot A is
// rebuilt and listed (not yet told its link ended). Removing A must leave B's
// login routing (or, while B's turning it on waits for a save, B's retry
// able to turn it on).
func TestRemovingAnOldSlotKeepsTheLiveSlotsLogin(t *testing.T) {
	for _, pending := range []bool{false, true} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		if pending {
			if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		p = reload()
		accounts := &whatsappAccounts{}
		slot := func(device string) *pairing {
			s := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
			s.identity, s.device, s.name, s.paired = a, device, "+447700900100", true
			s.useSIPStore(p)
			s.linkedElsewhere = func() bool { return accounts.linkedElsewhere(s) }
			s.forgetLocal = func(context.Context) error { return nil }
			return s
		}
		live, old := slot(devA2), slot(devA)
		accounts.entries = []*pairing{live, old}
		if pending {
			// B's Connected after the restart cannot save turning it on.
			ended, cancel := context.WithCancel(ctx)
			cancel()
			if err := p.resumeLinkedSIP(ended, a, devA2, shared, time.Now()); err == nil {
				t.Fatal("the test needs turning the login on to fail")
			}
		}
		if err := old.forgetDisconnected(ctx, false); err != nil {
			t.Fatal(err)
		}
		if _, kept := p.snapshot().AccountSIP[a]; !kept {
			t.Fatalf("pending %v: removing the old slot deleted the live slot's login", pending)
		}
		if pending {
			if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if _, user := p.accountRoute(a, shared); user != "6002" {
			t.Fatalf("pending %v: the live slot's login does not route after removing the old slot", pending)
		}
	}
}

// After a restart, a live connection whose turning the login on could not be
// saved claims the login while it retries: saving another number's own line,
// or the shared line, with the same username must not take it. The claim ends
// with the link.
func TestRetryingConnectionClaimsItsLogin(t *testing.T) {
	for _, sharedLine := range []bool{false, true} {
		ctx, p, shared, admin, a, b, password, reload := parkedSIPFixture(t)
		if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		p = reload()
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if err := p.resumeLinkedSIP(ended, a, devA2, shared, time.Now()); err == nil {
			t.Fatal("the test needs turning the login on to fail")
		}
		if err := p.activatePairedSIP(ctx, b, devB, shared, time.Now()); err != nil {
			t.Fatal(err)
		}
		save := func() error {
			if sharedLine {
				return p.change(admin, password, password, "6002", shared)
			}
			return p.changeAccountSIP(ctx, shared, b, admin, "6002", password, password, "", false)
		}
		if err := save(); err == nil {
			t.Fatalf("shared line %v: another line took a login its live link is retrying", sharedLine)
		}
		if _, kept := p.snapshot().AccountSIP[a]; !kept {
			t.Fatalf("shared line %v: the retrying login was deleted", sharedLine)
		}
		// The link ends: the parked login gives way again.
		if _, err := p.parkAccountSIP(ctx, a, devA2, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatalf("shared line %v: the claim outlived the link: %v", sharedLine, err)
		}
	}
}

// A pairing's claim ends with its own link, even when its logout leaves the
// parking to the device that owns it: another line's save can then replace
// the parked login.
func TestPairingClaimEndsWithItsLink(t *testing.T) {
	ctx, p, shared, admin, a, b, password, _ := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-parkedSIPKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs deleting the expired login to fail")
	}
	// The pairing's link ends; the parking is not its own.
	if _, err := p.parkAccountSIP(ctx, a, devA2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, b, devB, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6002", password, password, "", false); err != nil {
		t.Fatalf("the ended pairing still claims the login: %v", err)
	}
}

// Each live device of a number keeps its own claim: one device's link ending
// does not end another's while its retry still runs.
func TestEachRetryingDeviceKeepsItsClaim(t *testing.T) {
	ctx, p, shared, admin, a, b, password, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for _, device := range []string{devA2, devA3} {
		if err := p.resumeLinkedSIP(ended, a, device, shared, time.Now()); err == nil {
			t.Fatal("the test needs turning the login on to fail")
		}
	}
	p.endLink(devA3, time.Now())
	if err := p.activatePairedSIP(ctx, b, devB, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6002", password, password, "", false); err == nil {
		t.Fatal("another line took the login while a live device still retries it")
	}
	if _, kept := p.snapshot().AccountSIP[a]; !kept {
		t.Fatal("the login was deleted")
	}
}

// After a failed parking and a late pairing whose deletion of the expired
// login failed, the admin saves new SIP details for the number. The pending
// retry must not delete that new login by the old parking's date.
func TestAdminSaveOutlivesAnOldFailedParking(t *testing.T) {
	ctx, p, shared, admin, a, _, _, _ := parkedSIPFixture(t)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.parkAccountSIP(ended, a, devA, time.Now().Add(-parkedSIPKeep-time.Hour)); err == nil {
		t.Fatal("the test needs the parking's save to fail")
	}
	if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs deleting the expired login to fail")
	}
	const fresh = "a-brand-new-sip-password-0001"
	if err := p.changeAccountSIP(ctx, shared, a, admin, "6010", fresh, fresh, "", false); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6010" {
		t.Fatal("the retry deleted the admin's new login")
	}
}

// Removing a slot deletes its linked device, so the claim that device held on
// the number's login (a connection whose turning it on was not saved) ends:
// another line's save can then replace the parked login.
func TestRemovedSlotsClaimEnds(t *testing.T) {
	ctx, p, shared, admin, a, b, password, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.resumeLinkedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	slot.identity, slot.device, slot.paired = a, devA2, true
	slot.useSIPStore(p)
	slot.forgetLocal = func(context.Context) error { return nil }
	if err := slot.forgetDisconnected(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := p.activatePairedSIP(ctx, b, devB, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.changeAccountSIP(ctx, shared, b, admin, "6002", password, password, "", false); err != nil {
		t.Fatalf("the removed slot's device still claims the login: %v", err)
	}
}

// A live device whose turning the login on waits for a save keeps retrying
// even if another device's logout marks the number unlinked meanwhile.
func TestLiveClaimSurvivesAnotherDevicesLogout(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.resumeLinkedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	// devA's logout is reported again (the parking stays devA's).
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.resumeLinkedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, user := p.accountRoute(a, shared); user != "6002" {
		t.Fatal("the live device's retry was abandoned: the login stays off")
	}
}

// Fix deletes the slot's linked device too: its claim ends, so removing the
// number's later slot still deletes the login that slot parked.
func TestFixEndsTheDevicesClaim(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.resumeLinkedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	fixed := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	fixed.identity, fixed.device, fixed.name, fixed.paired = a, devA2, "+447700900100", true
	fixed.useSIPStore(p)
	fixed.forgetLocal = func(context.Context) error { return nil }
	if err := fixed.forgetDisconnected(ctx, true); err != nil {
		t.Fatal(err)
	}
	// The later slot (devA3) pairs, logs out and parks; then it is removed.
	if err := p.activatePairedSIP(ctx, a, devA3, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.parkAccountSIP(ctx, a, devA3, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.forgetAccountSIP(ctx, "", a, devA3); err != nil {
		t.Fatal(err)
	}
	if _, kept := p.snapshot().AccountSIP[a]; kept {
		t.Fatal("the Fixed slot's old claim kept a login Remove should delete")
	}
}

// An expired parked login that cannot be deleted at startup does not stop
// Ringmeow from starting; it stays switched off.
func TestExpiredLoginDeletionFailureDoesNotStopStartup(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-parkedSIPKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p = reload()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.pruneOrphanSIP(ended, nil, time.Now()); err != nil {
		t.Fatalf("startup stopped: %v", err)
	}
	if _, user := p.accountRoute(a, shared); user != "" {
		t.Fatal("the expired login routes")
	}
}

// Unpairing on the Dashboard logs the device out without a LoggedOut event:
// its claim on the number's login still ends, so a later Remove of another
// slot of the number deletes that slot's parked login.
func TestUnpairEndsTheDevicesClaim(t *testing.T) {
	ctx, p, shared, _, _, b, _, _ := parkedSIPFixture(t)
	// b uses the shared line (no own login): pairing it claims b's login.
	if err := p.activatePairedSIP(ctx, b, devB, shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	slot.identity, slot.device, slot.paired = b, devB, true
	slot.useSIPStore(p)
	if err := slot.releaseSIP(ctx); err != nil {
		t.Fatal(err)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.claimedLocked(b) {
		t.Fatal("the unpaired device still claims the number's login")
	}
}

// Unpairing a number on the Dashboard deletes its login even while an earlier
// device of the number still owns the parking: the number paired again on a
// new device whose turning the login on could not be saved yet, and the admin
// unpaired that device. The same number pairing later must not restore it.
func TestUnpairDeletesALoginAnEarlierDeviceParked(t *testing.T) {
	ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
	if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
		t.Fatal("the test needs turning the login on to fail")
	}
	slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	slot.identity, slot.device, slot.paired = a, devA2, true
	slot.useSIPStore(p)
	if err := slot.releaseSIP(ctx); err != nil {
		t.Fatal(err)
	}
	if _, kept := reload().snapshot().AccountSIP[a]; kept {
		t.Fatal("the unpaired number's login was kept for the earlier device's parking")
	}
}

// Unpair switches the number's own login off for good before WhatsApp is
// logged out, even one an earlier device parked: its password is replaced, it
// never rings the shared line's phones (during the logout, if the logout
// fails, after a restart, or when the still-linked device reconnects), and it
// is deleted once the logout is confirmed. If that cannot be saved, the login
// is kept as it was and Unpair stops before logging out.
func TestUnpairRevokesTheLoginBeforeLoggingOut(t *testing.T) {
	for _, saves := range []bool{true, false} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		before := p.snapshot().AccountSIP[a]
		if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if err := p.activatePairedSIP(ended, a, devA2, shared, time.Now()); err == nil {
			t.Fatal("the test needs turning the login on to fail")
		}
		slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
		slot.identity, slot.device, slot.paired = a, devA2, true
		slot.useSIPStore(p)
		use := ctx
		if !saves {
			use = ended
		}
		err := slot.revokeSIP(use)
		if saves != (err == nil) {
			t.Fatalf("saves %v: revoke error %v", saves, err)
		}
		saved := reload().snapshot().AccountSIP[a]
		if !saves {
			if saved.Revoked || saved.SHA256 != before.SHA256 {
				t.Fatal("a failed revoke changed the login")
			}
			continue
		}
		if !saved.Revoked || saved.SHA256 == before.SHA256 || saved.Fingerprint == before.Fingerprint || !saved.valid() {
			t.Fatalf("revoked login keeps its password or is not valid: %+v", saved)
		}
		for name, q := range map[string]*adminPasswords{"now": p, "after a restart": reload()} {
			if route, _ := q.accountRoute(a, shared); route == shared || !route.disabled {
				t.Fatalf("%s: a revoked login falls back to the shared line", name)
			}
		}
		// The device is still linked if the logout failed: reconnecting
		// must not turn the line back on.
		if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
			t.Fatal(err)
		}
		if route, _ := p.accountRoute(a, shared); route == shared || !route.disabled {
			t.Fatal("reconnecting turned a revoked login back on")
		}
		// The logout is confirmed: the login is deleted.
		if err := slot.releaseSIP(ctx); err != nil {
			t.Fatal(err)
		}
		if _, kept := reload().snapshot().AccountSIP[a]; kept {
			t.Fatal("a confirmed Unpair kept the revoked login")
		}
	}
}

// A revoked login left by a failed clean-up is deleted at the next start once
// its number is no longer linked, and kept switched off while it still is.
// The admin can give the number a new line.
func TestRevokedLoginAtStartAndAfterTheAdminsChoice(t *testing.T) {
	for _, linked := range []bool{false, true} {
		ctx, p, shared, admin, a, _, _, reload := parkedSIPFixture(t)
		if err := p.revokeAccountSIP(ctx, a, devA); err != nil {
			t.Fatal(err)
		}
		p = reload()
		if err := p.pruneOrphanSIP(ctx, map[string]bool{a: linked}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, kept := reload().snapshot().AccountSIP[a]; kept != linked {
			t.Fatalf("linked %v: revoked login kept %v", linked, kept)
		}
		if !linked {
			continue
		}
		if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", "", "", "", false); err == nil {
			t.Fatal("kept the unknown password of a revoked login")
		}
		password := "a brand new dedicated SIP password"
		if err := p.changeAccountSIP(ctx, shared, a, admin, "6002", password, password, "", false); err != nil {
			t.Fatal(err)
		}
		if saved := reload().snapshot().AccountSIP[a]; saved.Revoked || saved.PendingPair {
			t.Fatalf("the admin's new login is still revoked: %+v", saved)
		}
		if route, user := p.accountRoute(a, shared); route == shared || route.disabled || user != "6002" {
			t.Fatal("the admin's new login is not on")
		}
	}
}

// A slot that is not connected cannot be unpaired, and trying does not delete
// its number's login.
func TestUnpairOfADisconnectedSlotKeepsTheLogin(t *testing.T) {
	ctx, p, _, _, a, _, _, reload := parkedSIPFixture(t)
	slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
	slot.identity, slot.device, slot.paired = a, devA, true
	slot.useSIPStore(p)
	if err := slot.unpair(ctx); err == nil {
		t.Fatal("unpaired a slot that is not connected")
	}
	if _, kept := reload().snapshot().AccountSIP[a]; !kept {
		t.Fatal("a refused Unpair deleted the login")
	}
}

// While a number is linked, its own login (on, waiting to be turned on, or
// revoked by an Unpair whose logout failed) is never deleted, and its calls
// never fall back to the shared line, by anything but the admin's choice for
// that number: not by another number's or the shared line's settings, a
// restart (before it reconnects), a reconnect, or another slot of the number.
// Every ordered pair of events is tried from each state, and all of them in a
// row, forwards and backwards. A revoked login is never turned back on.
func TestALinkedNumbersLoginOnlyGoesByTheAdminsChoiceForIt(t *testing.T) {
	const devA0 = "447700900100:10@s.whatsapp.net"
	type fixture struct {
		ctx                           context.Context
		p                             *adminPasswords
		shared                        *registrar
		admin, a, b, password, device string
		reload                        func() *adminPasswords
		now, start                    time.Time
	}
	states := map[string]func(t *testing.T, f *fixture){
		"on": func(t *testing.T, f *fixture) { f.device = devA },
		"waiting": func(t *testing.T, f *fixture) {
			if _, err := f.p.parkAccountSIP(f.ctx, f.a, devA, time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			ended, cancel := context.WithCancel(f.ctx)
			cancel()
			if err := f.p.activatePairedSIP(ended, f.a, devA2, f.shared, time.Now()); err == nil {
				t.Fatal("the test needs turning the login on to fail")
			}
			f.device = devA2
		},
		// Paired again just before its 30 days ran out.
		"waiting near the limit": func(t *testing.T, f *fixture) {
			if _, err := f.p.parkAccountSIP(f.ctx, f.a, devA, time.Now().Add(-parkedSIPKeep+time.Hour)); err != nil {
				t.Fatal(err)
			}
			ended, cancel := context.WithCancel(f.ctx)
			cancel()
			if err := f.p.activatePairedSIP(ended, f.a, devA2, f.shared, time.Now()); err == nil {
				t.Fatal("the test needs turning the login on to fail")
			}
			f.device = devA2
		},
		"revoked": func(t *testing.T, f *fixture) {
			if err := f.p.revokeAccountSIP(f.ctx, f.a, devA); err != nil {
				t.Fatal(err)
			}
			f.device = devA
		},
	}
	oldSlot := func(t *testing.T, f *fixture) *pairing {
		slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
		slot.identity, slot.device, slot.paired = f.a, devA0, true
		slot.linkedElsewhere = func() bool { return true }
		slot.useSIPStore(f.p)
		return slot
	}
	events := []struct {
		name string
		do   func(t *testing.T, f *fixture)
	}{
		{"another number takes its username", func(t *testing.T, f *fixture) {
			other := "another dedicated SIP password here"
			_ = f.p.changeAccountSIP(f.ctx, f.shared, f.b, f.admin, "6002", other, other, "", false)
		}},
		{"another number takes its password", func(t *testing.T, f *fixture) {
			_ = f.p.changeAccountSIP(f.ctx, f.shared, f.b, f.admin, "6003", f.password, f.password, "", false)
		}},
		{"the shared line takes its username", func(t *testing.T, f *fixture) {
			other := "a new shared SIP password, long enough"
			_ = f.p.change(f.admin, other, other, "6002", f.shared)
		}},
		{"the shared line takes its password", func(t *testing.T, f *fixture) {
			_ = f.p.change(f.admin, f.password, f.password, "", f.shared)
		}},
		{"restart", func(t *testing.T, f *fixture) {
			f.p = f.reload()
			// As main does: the number's linked device is saved here.
			f.p.rememberSavedLinks(map[string]string{f.device: f.a})
			if err := f.p.pruneOrphanSIP(f.ctx, map[string]bool{f.a: true}, f.now); err != nil {
				t.Fatal(err)
			}
		}},
		{"two days pass", func(t *testing.T, f *fixture) { f.now = f.now.Add(48 * time.Hour) }},
		{"reconnect", func(t *testing.T, f *fixture) {
			_ = f.p.resumeLinkedSIP(f.ctx, f.a, f.device, f.shared, f.now)
		}},
		{"an old slot of the number is removed", func(t *testing.T, f *fixture) {
			if err := oldSlot(t, f).forgetSIP(f.ctx); err != nil {
				t.Fatal(err)
			}
		}},
		{"an old slot of the number is unpaired", func(t *testing.T, f *fixture) {
			slot := oldSlot(t, f)
			if err := slot.revokeSIP(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err := slot.unpairSIP(f.ctx); err != nil {
				t.Fatal(err)
			}
		}},
	}
	check := func(t *testing.T, f *fixture, state, after string) {
		t.Helper()
		for name, q := range map[string]*adminPasswords{"now": f.p, "after a restart": f.reload()} {
			saved, ok := q.snapshot().AccountSIP[f.a]
			if !ok {
				t.Fatalf("%s, after %s (%s): the linked number's login was deleted", state, after, name)
			}
			route, _ := q.accountRoute(f.a, f.shared)
			if route == f.shared {
				t.Fatalf("%s, after %s (%s): the linked number's calls ring the shared line", state, after, name)
			}
			if state == "revoked" && (!saved.Revoked || !route.disabled) {
				t.Fatalf("revoked, after %s (%s): the login was turned back on", after, name)
			}
			if saved.Revoked && !route.disabled {
				t.Fatalf("%s, after %s (%s): a revoked login is on", state, after, name)
			}
			// Past its 30 days with the pairing time lost to a restart, the
			// login is switched off for good, not deleted.
			if state != "revoked" && saved.Revoked && (state != "waiting near the limit" || !f.now.After(f.start)) {
				t.Fatalf("%s, after %s (%s): the login was revoked", state, after, name)
			}
			if state == "on" && (route.disabled || saved.PendingPair) {
				t.Fatalf("on, after %s (%s): the login was switched off", after, name)
			}
		}
	}
	setup := func(t *testing.T, state string) *fixture {
		f := &fixture{}
		f.ctx, f.p, f.shared, f.admin, f.a, f.b, f.password, f.reload = parkedSIPFixture(t)
		f.password = "dedicated SIP password number one"
		f.now = time.Now()
		f.start = f.now
		states[state](t, f)
		return f
	}
	// Each state and first event runs as its own parallel subtest (each has
	// its own database), so the whole check stays quick on slower machines.
	for state := range states {
		for _, first := range events {
			t.Run(state+"/"+first.name, func(t *testing.T) {
				t.Parallel()
				for _, second := range events {
					f := setup(t, state)
					first.do(t, f)
					check(t, f, state, first.name)
					second.do(t, f)
					check(t, f, state, first.name+", then "+second.name)
				}
			})
		}
		for _, backwards := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/all events, backwards %v", state, backwards), func(t *testing.T) {
				t.Parallel()
				f := setup(t, state)
				for i := range events {
					event := events[i]
					if backwards {
						event = events[len(events)-1-i]
					}
					event.do(t, f)
					check(t, f, state, fmt.Sprintf("all events (backwards %v) up to %s", backwards, event.name))
				}
			})
		}
	}
}

// A login the admin removed (Unpair with its logout confirmed, or Remove),
// parked or not, never comes back: not after a restart, a reconnect or the
// same number pairing again within the 30 days.
func TestALoginTheAdminRemovedNeverComesBack(t *testing.T) {
	for _, parked := range []bool{false, true} {
		for _, how := range []string{"unpair", "remove"} {
			ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
			if parked {
				if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
			slot.identity, slot.device, slot.paired = a, devA2, true
			slot.useSIPStore(p)
			if how == "unpair" {
				if err := slot.revokeSIP(ctx); err != nil {
					t.Fatal(err)
				}
				if err := slot.releaseSIP(ctx); err != nil {
					t.Fatal(err)
				}
			} else if err := slot.forgetSIP(ctx); err != nil {
				t.Fatal(err)
			}
			if _, kept := p.snapshot().AccountSIP[a]; kept {
				t.Fatalf("parked %v, %s: the login was not deleted", parked, how)
			}
			const devA3 = "447700900100:13@s.whatsapp.net"
			for _, step := range []func(){
				func() { p = reload(); _ = p.pruneOrphanSIP(ctx, map[string]bool{}, time.Now()) },
				func() { _ = p.activatePairedSIP(ctx, a, devA3, shared, time.Now()) },
				func() { _ = p.resumeLinkedSIP(ctx, a, devA3, shared, time.Now()) },
				func() { p = reload(); _ = p.pruneOrphanSIP(ctx, map[string]bool{a: true}, time.Now()) },
			} {
				step()
				for name, q := range map[string]*adminPasswords{"now": p, "after a restart": reload()} {
					if _, kept := q.snapshot().AccountSIP[a]; kept {
						t.Fatalf("parked %v, %s, %s: the removed login came back", parked, how, name)
					}
				}
			}
		}
	}
}

// An Unpair overtaken by its own link ending, or by another device of the
// number pairing, leaves the login to that link: the check shares the
// revoking write's lock.
func TestAStaleUnpairLeavesTheNewLinksLogin(t *testing.T) {
	for _, c := range []struct {
		name          string
		ended, paired bool
	}{{"its link ended", true, false}, {"its link ended and the number paired again", true, true}, {"another device paired", false, true}} {
		ctx, p, shared, _, a, _, _, reload := parkedSIPFixture(t)
		if c.ended {
			// devA's link ended (parked by its logout).
			if _, err := p.parkAccountSIP(ctx, a, devA, time.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		if c.paired {
			if err := p.activatePairedSIP(ctx, a, devA2, shared, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		before := p.snapshot().AccountSIP[a]
		if err := p.revokeAccountSIP(ctx, a, devA); err != nil {
			t.Fatal(err)
		}
		if saved := reload().snapshot().AccountSIP[a]; saved.Revoked || saved.SHA256 != before.SHA256 || saved.PendingPair != before.PendingPair || !saved.ParkedAt.Equal(before.ParkedAt) || saved.ParkedBy != before.ParkedBy {
			t.Fatalf("%s: a stale Unpair changed the login", c.name)
		}
		if route, user := p.accountRoute(a, shared); c.paired && (route.disabled || user != "6002") {
			t.Fatalf("%s: the new link's line is off", c.name)
		}
	}
}

// An Unpair that read revoked as false just before WhatsApp's logout of the
// same device leaves the login alone, even when it reaches the store before
// the logout has parked the login.
func TestAnUnpairOvertakenByTheLogoutLeavesTheLogin(t *testing.T) {
	_, p, _, _, a, _, _, reload := parkedSIPFixture(t)
	slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}, reset: func() {}}
	slot.identity, slot.device = a, devA
	slot.useSIPStore(p)
	park := slot.parkSIP
	slot.parkSIP = func(ctx context.Context) error {
		// The stale Unpair lands between the logout being noticed and the
		// login being parked.
		if err := p.revokeAccountSIP(ctx, a, devA); err != nil {
			t.Fatal(err)
		}
		return park(ctx)
	}
	slot.phoneUnpaired(func(context.Context) bool { return true })
	saved := reload().snapshot().AccountSIP[a]
	if saved.Revoked || !saved.parked() || saved.ParkedBy != devA {
		t.Fatalf("an Unpair overtaken by the logout switched the login off for good: %+v", saved)
	}
}

// A revoked login is deleted once its number's last link ends (its username
// is free again at once), and kept while another link holds the number.
// Deleting it at startup when its number is no longer linked never stops
// startup, even if that cannot be saved.
func TestARevokedLoginGoesWithItsLastLink(t *testing.T) {
	for _, other := range []bool{false, true} {
		ctx, p, _, _, a, _, _, reload := parkedSIPFixture(t)
		links := map[string]string{devA: a}
		if other {
			links[devA2] = a
		}
		p.rememberSavedLinks(links)
		if err := p.revokeAccountSIP(ctx, a, devA); err != nil {
			t.Fatal(err)
		}
		if _, err := p.parkAccountSIP(ctx, a, devA, time.Now()); err != nil {
			t.Fatal(err)
		}
		saved, kept := reload().snapshot().AccountSIP[a]
		if kept != other || (kept && !saved.Revoked) {
			t.Fatalf("another link %v: revoked login kept %v (%+v)", other, kept, saved)
		}
		// Removing the slot of the device whose link ended also deletes it
		// once no link holds the number.
		if other {
			slot := &pairing{id: rand.Text(), client: whatsmeow.NewClient(&store.Device{}, nil), root: t.Context(), restart: func() {}}
			slot.identity, slot.device, slot.revoked = a, devA2, true
			slot.unlinkedID, slot.unlinkedDevice = a, devA2
			slot.useSIPStore(p)
			slot.endDevice()
			if err := slot.forgetSIP(ctx); err != nil {
				t.Fatal(err)
			}
			if _, kept := reload().snapshot().AccountSIP[a]; kept {
				t.Fatal("removing the last slot kept the revoked login")
			}
		}
	}
	ctx, p, _, _, a, _, _, _ := parkedSIPFixture(t)
	if err := p.revokeAccountSIP(ctx, a, devA); err != nil {
		t.Fatal(err)
	}
	failed, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.pruneOrphanSIP(failed, map[string]bool{}, time.Now()); err != nil {
		t.Fatalf("a failed delete of a revoked login stopped startup: %v", err)
	}
	if saved := p.snapshot().AccountSIP[a]; !saved.Revoked {
		t.Fatal("the revoked login changed")
	}
}
