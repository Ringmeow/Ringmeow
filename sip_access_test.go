package main

import (
	"context"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

const homeTestPassword = "a test SIP password for the home network"

func homeTestRequest(route *registrar, source netip.Addr) *sip.Request {
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "ringmeow.local"})
	req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: route.user, Host: "ringmeow.local"}})
	req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{User: route.user, Host: source.String(), Port: 5060}, Params: sip.NewParams()})
	req.SetSource(netip.AddrPortFrom(source, 5060).String())
	return req
}

// challengeFor sends an unauthenticated REGISTER and returns the challenge,
// or nil when Ringmeow did not answer.
func challengeFor(t *testing.T, route *registrar, source netip.Addr) *digest.Challenge {
	t.Helper()
	tx := new(registrarTestTx)
	route.register(homeTestRequest(route, source), tx)
	if tx.last == 0 {
		return nil
	}
	if tx.last != 401 {
		t.Fatalf("REGISTER from %s returned %d, want a challenge", source, tx.last)
	}
	challenge, err := digest.ParseChallenge(tx.response.GetHeader("WWW-Authenticate").Value())
	if err != nil {
		t.Fatal(err)
	}
	return challenge
}

func answer(t *testing.T, route *registrar, source netip.Addr, challenge *digest.Challenge, password string) int {
	t.Helper()
	req := homeTestRequest(route, source)
	credentials, err := digest.Digest(challenge, digest.Options{
		Method: "REGISTER", URI: req.Recipient.String(), Username: route.user,
		Password: password, Count: 1, Cnonce: "client-nonce",
	})
	if err != nil {
		t.Fatal(err)
	}
	req.AppendHeader(sip.NewHeader("Authorization", credentials.String()))
	tx := new(registrarTestTx)
	route.register(req, tx)
	return tx.last
}

func registerFrom(t *testing.T, route *registrar, source netip.Addr, password string) int {
	t.Helper()
	challenge := challengeFor(t, route, source)
	if challenge == nil {
		return 0
	}
	return answer(t, route, source, challenge, password)
}

func TestHomeSIPNetworkLimits(t *testing.T) {
	bind := netip.MustParseAddr("192.168.0.111")
	for _, tc := range []struct {
		network string
		ok      bool
	}{
		{"192.168.0.0/24", true},
		{"192.168.0.111/24", true}, // masked
		{"192.168.0.0/16", true},
		{"10.0.0.0/8", false},
		{"192.168.1.0/24", false},
		{"192.168.0.108/30", true},
		{"192.168.0.110/31", false},
		{"0.0.0.0/0", false},
		{"8.8.8.0/24", false},
	} {
		_, err := homeSIPNetwork(netip.MustParsePrefix(tc.network), bind)
		if (err == nil) != tc.ok {
			t.Errorf("%s: error %v, want ok=%v", tc.network, err, tc.ok)
		}
	}
	if _, err := homeSIPNetwork(netip.MustParsePrefix("127.0.0.0/8"), netip.MustParseAddr("127.0.0.1")); err == nil {
		t.Error("a loopback network was accepted as a home network")
	}
}

func TestHomeNetworkModeLearnsThePhoneAddress(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_LAB_MD5", "0")
	bind := netip.MustParseAddr("192.168.0.111")
	access := &sipAccess{home: netip.MustParsePrefix("192.168.0.0/24"), bind: bind}
	route := &registrar{access: access, user: "6001", password: homeTestPassword, protocol: "udp"}
	phone := netip.MustParseAddr("192.168.0.42")

	if !route.permitsPeer(phone) || route.permitsPeer(bind) || route.permitsPeer(netip.MustParseAddr("192.168.1.42")) {
		t.Fatal("home-network mode must admit the home network only, never Ringmeow's own address")
	}
	if code := registerFrom(t, route, netip.MustParseAddr("10.0.0.42"), homeTestPassword); code != 0 {
		t.Fatalf("a phone outside the home network got an answer: %d", code)
	}
	if code := registerFrom(t, route, phone, "the wrong password, also quite long"); code != 403 {
		t.Fatalf("a wrong password returned %d, want 403", code)
	}
	if route.device().IsValid() {
		t.Fatal("a failed login changed the line's phone")
	}
	if code := registerFrom(t, route, phone, homeTestPassword); code != 200 {
		t.Fatalf("a phone on the home network returned %d, want 200", code)
	}
	if target, ok := route.target(); !ok || target.Host != phone.String() {
		t.Fatalf("after login the line rings %q (registered %v), want %s", target.Host, ok, phone)
	}
	// The router gives the phone a new address.
	moved := netip.MustParseAddr("192.168.0.77")
	if code := registerFrom(t, route, moved, homeTestPassword); code != 200 {
		t.Fatalf("the phone at its new address returned %d, want 200", code)
	}
	if route.device() != moved {
		t.Fatalf("the line kept %s after the phone moved to %s", route.device(), moved)
	}
}

func TestStrictModeOnlyAcceptsSavedAddresses(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_LAB_MD5", "0")
	saved := netip.MustParseAddr("192.168.0.30")
	access := &sipAccess{bind: netip.MustParseAddr("192.168.0.111")}
	route := &registrar{access: access, peer: saved, user: "6001", password: homeTestPassword, protocol: "udp"}
	if code := registerFrom(t, route, netip.MustParseAddr("192.168.0.42"), homeTestPassword); code != 0 {
		t.Fatalf("strict mode answered an unsaved address: %d", code)
	}
	if code := registerFrom(t, route, saved, homeTestPassword); code != 200 {
		t.Fatalf("strict mode refused the saved address: %d", code)
	}
	if route.device() != saved {
		t.Fatal("the saved address changed")
	}
}

func TestAddAPhoneKeepsTheFirstPhoneThatLogsIn(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_LAB_MD5", "0")
	saved := netip.MustParseAddr("192.168.0.30")
	bind := netip.MustParseAddr("192.168.0.111")
	var mu sync.Mutex
	var opened []bool
	kept := make(chan netip.Addr, 2)
	access := &sipAccess{bind: bind,
		changed: func(open bool) { mu.Lock(); opened = append(opened, open); mu.Unlock() },
		learned: func(_ *registrar, addr netip.Addr) { kept <- addr },
	}
	route := &registrar{access: access, peer: saved, user: "6001", password: homeTestPassword, protocol: "udp"}

	if _, err := access.startAddPhone(netip.MustParsePrefix("192.168.1.0/24"), time.Now()); err == nil {
		t.Fatal("Add a phone opened a network that does not contain Ringmeow's address")
	}
	if _, err := access.startAddPhone(netip.MustParsePrefix("192.168.0.0/24"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if !access.addPhoneStatus(time.Now()).Active {
		t.Fatal("Add a phone is not waiting")
	}
	if route.permitsPeer(netip.MustParseAddr("192.168.0.42")) {
		t.Fatal("Add a phone must not admit calls from the whole network, only logins")
	}
	if code := registerFrom(t, route, netip.MustParseAddr("10.0.0.42"), homeTestPassword); code != 0 {
		t.Fatalf("Add a phone answered outside the home network: %d", code)
	}
	phone := netip.MustParseAddr("192.168.0.42")
	if code := registerFrom(t, route, phone, homeTestPassword); code != 200 {
		t.Fatalf("the new phone returned %d, want 200", code)
	}
	select {
	case addr := <-kept:
		if addr != phone {
			t.Fatalf("kept %s, want %s", addr, phone)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the new phone was not kept")
	}
	status := access.addPhoneStatus(time.Now())
	if status.Active || status.Found == nil || status.Found.Address != phone.String() || status.Found.User != "6001" {
		t.Fatalf("after finding the phone the status is %+v", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 2 || !opened[0] || opened[1] {
		t.Fatalf("firewall changes %v, want open then close", opened)
	}
	if code := registerFrom(t, route, netip.MustParseAddr("192.168.0.43"), homeTestPassword); code != 0 {
		t.Fatalf("a second phone was answered after the window closed: %d", code)
	}
}

func TestAddAPhoneWindowRunsOut(t *testing.T) {
	access := &sipAccess{bind: netip.MustParseAddr("192.168.0.111")}
	start := time.Now()
	if _, err := access.startAddPhone(netip.MustParsePrefix("192.168.0.0/24"), start); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := access.learning(start.Add(addPhoneWindow - time.Second)); !ok {
		t.Fatal("the window closed early")
	}
	if _, _, ok := access.learning(start.Add(addPhoneWindow)); ok {
		t.Fatal("the window stayed open after ten minutes")
	}
	access.expire(start.Add(addPhoneWindow))
	if access.addPhoneStatus(start).Active {
		t.Fatal("an expired window is still shown as waiting")
	}
}

// Opening Add a phone again as the old window runs out starts a new ten
// minutes; the old window's timer must not close it, and the firewall is
// only told to close when a window really closes.
func TestAddAPhoneRenewedWindowSurvivesOldTimer(t *testing.T) {
	var closes atomic.Int32
	access := &sipAccess{bind: netip.MustParseAddr("192.168.0.111"), changed: func(open bool) {
		if !open {
			closes.Add(1)
		}
	}}
	network := netip.MustParsePrefix("192.168.0.0/24")
	start := time.Now()
	if _, err := access.startAddPhone(network, start); err != nil {
		t.Fatal(err)
	}
	renewed := start.Add(addPhoneWindow)
	if _, err := access.startAddPhone(network, renewed); err != nil {
		t.Fatal(err)
	}
	access.expire(start.Add(addPhoneWindow + time.Second)) // the first window's timer
	if !access.addPhoneStatus(renewed.Add(time.Minute)).Active || closes.Load() != 0 {
		t.Fatalf("the old timer closed the renewed window (closes %d)", closes.Load())
	}
	access.expire(renewed.Add(addPhoneWindow + time.Second))
	if access.addPhoneStatus(renewed).Active || closes.Load() != 1 {
		t.Fatalf("the renewed window did not close once (closes %d)", closes.Load())
	}
	access.expire(renewed.Add(2 * addPhoneWindow)) // a late timer: nothing left to close
	if closes.Load() != 1 {
		t.Fatalf("a closed window was closed again (closes %d)", closes.Load())
	}
}

// Renewals racing the old timers never leave the window shown open with no
// timer to close it, nor closed while a fresh window is waiting (run with -race).
func TestAddAPhoneRenewalRace(t *testing.T) {
	access := &sipAccess{bind: netip.MustParseAddr("192.168.0.111"), changed: func(bool) {}}
	network := netip.MustParsePrefix("192.168.0.0/24")
	start := time.Now()
	for i := 0; i < 200; i++ {
		opened := start.Add(time.Duration(i) * addPhoneWindow)
		if _, err := access.startAddPhone(network, opened); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); access.expire(opened.Add(-time.Second)) }() // an older window's timer
		go func() { defer wg.Done(); access.addPhoneStatus(opened) }()
		wg.Wait()
		if !access.addPhoneStatus(opened.Add(time.Minute)).Active {
			t.Fatalf("round %d: an older timer closed the current window", i)
		}
	}
}

func TestChallengesAreKeptPerDevice(t *testing.T) {
	t.Setenv("RINGMEOW_SIP_LAB_MD5", "0")
	access := &sipAccess{home: netip.MustParsePrefix("192.168.0.0/24"), bind: netip.MustParseAddr("192.168.0.111")}
	route := &registrar{access: access, user: "6001", password: homeTestPassword, protocol: "udp"}
	phone := netip.MustParseAddr("192.168.0.42")
	other := netip.MustParseAddr("192.168.0.99")
	challenge := challengeFor(t, route, phone)
	// Another device on the network asks for its own challenge meanwhile.
	for range maxPendingNonces / 2 {
		challengeFor(t, route, other)
	}
	if code := answer(t, route, phone, challenge, homeTestPassword); code != 200 {
		t.Fatalf("another device's challenge broke the phone's login: %d", code)
	}
	// A challenge is not valid from another address.
	challenge = challengeFor(t, route, phone)
	if code := answer(t, route, other, challenge, homeTestPassword); code != 401 && code != 403 {
		t.Fatalf("a challenge was accepted from another address: %d", code)
	}
	route.mu.Lock()
	defer route.mu.Unlock()
	if len(route.nonces) > maxPendingNonces {
		t.Fatalf("%d challenges kept, at most %d allowed", len(route.nonces), maxPendingNonces)
	}
}

func TestPendingChallengesAreBounded(t *testing.T) {
	route := &registrar{}
	now := time.Now()
	for i := range maxPendingNonces * 2 {
		route.storeNonce(netip.AddrFrom4([4]byte{192, 168, byte(i / 250), byte(i%250 + 1)}), sipNonce{value: "n", expires: now.Add(time.Minute)}, now)
	}
	if len(route.nonces) != maxPendingNonces {
		t.Fatalf("%d challenges kept, want %d", len(route.nonces), maxPendingNonces)
	}
}

func TestKeepLearnedPhoneSavesTheAddress(t *testing.T) {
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
	oldPhone := netip.MustParseAddr("192.168.0.30")
	saved := &sipDevices{Bind: bind.String(), Default: oldPhone.String()}
	if err := p.update(ctx, func(v *passwordValues) { v.SIPDevices = saved }); err != nil {
		t.Fatal(err)
	}
	connection := dashboardConnection{address: bind, savedDevices: p.snapshot().SIPDevices}
	shared := &registrar{peer: oldPhone, user: "6001"}
	p.initializeRoutes(shared)

	phone := netip.MustParseAddr("192.168.0.42")
	shared.peer = phone // what register does before calling joined
	devices, err := p.keepLearnedPhone(ctx, connection, shared, shared, phone)
	if err != nil {
		t.Fatal(err)
	}
	if devices.Default != phone.String() || devices.Additional != oldPhone.String() {
		t.Fatalf("saved devices %+v, want the new phone first and the old one kept", devices)
	}
	if !shared.permitsPeer(oldPhone) || !shared.permitsPeer(phone) {
		t.Fatal("the old or new phone can no longer call")
	}
	reloaded, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.snapshot().SIPDevices; got == nil || *got != *devices {
		t.Fatalf("after a restart the devices are %+v, want %+v", got, devices)
	}
	// The saved devices are the running ones, so later settings still save.
	if p.snapshot().SIPDevices != p.runningDevices(connection) {
		t.Fatal("a kept phone made the settings look like a change waiting for restart")
	}
}

func TestHomeModeSavedDevices(t *testing.T) {
	bind := netip.MustParseAddr("192.168.0.111")
	defer func(old func(netip.Addr) (netip.Prefix, error)) { sipSubnet = old }(sipSubnet)
	sipSubnet = func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/24"), nil }
	home := sipDevices{Bind: bind.String(), Home: true}
	peer, extra, err := home.resolve(bind)
	if err != nil || peer.IsValid() || extra != nil {
		t.Fatalf("home mode without a device: %v %v %v", peer, extra, err)
	}
	if network, err := home.homeNetwork(bind); err != nil || network.String() != "192.168.0.0/24" {
		t.Fatalf("home network %v %v", network, err)
	}
	if _, err := home.homeNetwork(netip.MustParseAddr("127.0.0.1")); err == nil {
		t.Fatal("home mode was accepted while SIP is local to this PC")
	}
	sipSubnet = func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/8"), nil }
	if _, err := home.homeNetwork(bind); err == nil {
		t.Fatal("a network larger than a /16 was accepted")
	}
}
