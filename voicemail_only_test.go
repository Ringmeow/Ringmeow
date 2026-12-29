package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow/types"
	"github.com/purpshell/meowcaller"
)

func TestVoicemailOnly(t *testing.T) {
	ready := &registrar{user: "6001", peer: netip.MustParseAddr("192.0.2.5"), address: netip.MustParseAddrPort("192.0.2.5:5060"), bindingExpiry: time.Now().Add(time.Hour)}
	if _, ok := ready.target(); !ok {
		t.Fatal("the test's phone is not online")
	}
	route, quiet, box := ready, false, voicemailTestBox(t)
	b := &bridge{route: func() *registrar { return route }, silence: func(caller) bool { return quiet }, voicemail: box}
	set := func(s voicemailSettings) { box.settings.Store(&s) }
	expect := func(want string, who caller) {
		t.Helper()
		if got := b.withheldReason(who); got != want {
			t.Fatalf("%q, want %q", got, want)
		}
	}
	mum := caller{Phone: "441", Important: true}
	set(voicemailSettings{On: true})
	expect("", mum)
	expect("", caller{})
	quiet = true
	expect(callSilenced, caller{})
	expect("", mum)
	// A phone that is set up but offline is named. With no phone at all there
	// is nothing to blame, unless voicemail does not take the call either.
	quiet, route = false, &registrar{}
	phone := true
	b.phoneSetUp, b.account = func() bool { return phone }, func() string { return "440" }
	expect(callNoPhone, mum)
	phone = false
	expect(callNotAnswered, mum)
	set(voicemailSettings{On: true, Off: map[string]bool{"440": true}})
	expect(callNoPhone, mum)
	set(voicemailSettings{})
	expect(callNoPhone, mum)
	b.voicemail = nil
	expect(callNoPhone, caller{})
}

// Callers who are not on the allow list can go to voicemail; blocked ones,
// and everyone while a list cannot be trusted, never do.
func TestUnlistedCallersGoToVoicemail(t *testing.T) {
	box := voicemailTestBox(t)
	box.settings.Store(&voicemailSettings{On: true})
	listed, stranger, blocked := types.NewJID("447700900001", types.DefaultUserServer), types.NewJID("447700900002", types.DefaultUserServer), types.NewJID("447700900003", types.DefaultUserServer)
	entry := func(j types.JID) map[string]caller { return map[string]caller{j.String(): {Phone: "+" + j.User}} }
	lists := &allowedCallers{entries: entry(listed), blocked: &allowedCallers{entries: entry(blocked)}}
	policy, allowAll, on := accountCallerPolicy{}, false, true
	b := &bridge{allow: lists, voicemail: box, accountPolicy: func() (accountCallerPolicy, bool) { return policy, allowAll }, unlisted: func() bool { return on }}
	expect := func(when string, who types.JID, want verdict, voicemail bool) {
		t.Helper()
		identity, got := b.judge(t.Context(), who)
		if got != want || b.toVoicemail(got, false) != voicemail || b.toVoicemail(got, true) {
			t.Fatalf("%s: verdict %d, want %d; voicemail %v", when, got, want, b.toVoicemail(got, false))
		}
		if got != callerRefused && identity.Phone != "+"+who.User {
			t.Fatalf("%s: named %q", when, identity.Phone)
		}
		if _, rings := b.identify(t.Context(), who); rings != (want == callerAllowed) {
			t.Fatalf("%s: rings the phones: %v", when, rings)
		}
	}
	expect("listed", listed, callerAllowed, false)
	expect("not listed", stranger, callerUnlisted, true)
	expect("blocked", blocked, callerRefused, false)
	policy = accountCallerPolicy{Mode: "allow-list", Allow: []caller{{Phone: "+" + stranger.User}}, Block: []caller{{Phone: "+" + listed.User}}}
	expect("on the account's own list", stranger, callerAllowed, false)
	expect("blocked for the account", listed, callerRefused, false)
	policy = accountCallerPolicy{Mode: "allow-list"}
	expect("the account's own empty list", listed, callerUnlisted, true)
	policy = accountCallerPolicy{Mode: "unknown"}
	expect("a policy that makes no sense", stranger, callerRefused, false)
	policy, allowAll = accountCallerPolicy{}, true
	expect("all allowed", stranger, callerAllowed, false)
	allowAll, on = false, false
	expect("turned off", stranger, callerUnlisted, false)
	if b.wanted(callBlocked) || !b.wanted(callSilenced) || !b.wanted(callNoPhone) {
		t.Fatal("turned off while it rang: only the caller who is not listed is turned away")
	}
	on = true
	box.settings.Store(&voicemailSettings{})
	expect("voicemail off", stranger, callerUnlisted, false)
	box.settings.Store(&voicemailSettings{On: true})
	lists.blocked.invalid = true
	expect("a block list that cannot be read", stranger, callerRefused, false)
	lists.blocked.invalid, lists.invalid = false, true
	expect("an allow list that cannot be read", stranger, callerRefused, false)
}

// Voicemail can be turned off for one WhatsApp account.
func TestVoicemailForSomeAccounts(t *testing.T) {
	box, account := voicemailTestBox(t), "440"
	b := &bridge{voicemail: box, account: func() string { return account }}
	for _, c := range []struct {
		settings voicemailSettings
		account  string
		want     bool
	}{
		{voicemailSettings{}, "440", false},
		{voicemailSettings{On: true}, "440", true},
		{voicemailSettings{On: true, Off: map[string]bool{"440": true}}, "440", false},
		{voicemailSettings{On: true, Off: map[string]bool{"440": true}}, "441", true},
		{voicemailSettings{Off: map[string]bool{"440": true}}, "441", false},
	} {
		box.settings.Store(&c.settings)
		account = c.account
		if got := b.takesMessages(); got != c.want {
			t.Errorf("%+v for %s: %v", c.settings, c.account, got)
		}
	}
}

// Whether a home phone was set up, not whether it is online, decides if
// anything asks for one. A new installation lists its own address.
func TestPhoneSetUp(t *testing.T) {
	passwords := &adminPasswords{}
	for _, c := range []struct {
		shared *registrar
		names  map[string]string
		want   bool
	}{
		{nil, nil, false},
		{&registrar{}, nil, false},
		{&registrar{peer: netip.MustParseAddr("127.0.0.1")}, nil, false},
		{&registrar{peer: netip.MustParseAddr("::1")}, nil, false},
		{&registrar{peer: netip.MustParseAddr("127.0.0.1")}, map[string]string{"127.0.0.1": "Softphone"}, true},
		{&registrar{peer: netip.MustParseAddr("192.0.2.5")}, nil, true},
		{&registrar{peer: netip.MustParseAddr("127.0.0.1"), approvedPeers: []netip.Addr{netip.MustParseAddr("192.0.2.6")}}, nil, true},
	} {
		passwords.callNow.Store(&callState{values: passwordValues{SIPDeviceNames: c.names}})
		if got := passwords.phoneSetUp(c.shared); got != c.want {
			t.Errorf("%+v, names %v: %v", c.shared, c.names, got)
		}
	}
	// On the home network, with a phone on one account's own line only.
	own := &registrar{}
	passwords.callNow.Store(&callState{routes: map[string]*registrar{"441": own, "442": nil}})
	if passwords.phoneSetUp(&registrar{}) {
		t.Error("a line without a phone")
	}
	own.peer = netip.MustParseAddr("192.0.2.7")
	if !passwords.phoneSetUp(&registrar{}) {
		t.Error("a phone on an account's own line")
	}
	// CodeRabbit, PR #32: a call asks this, so it must not wait for a phone
	// that is signing in and holds a line's lock.
	asked := func(shared *registrar) bool {
		t.Helper()
		answer := make(chan bool, 1)
		go func() { answer <- passwords.phoneSetUp(shared) }()
		select {
		case set := <-answer:
			return set
		case <-time.After(10 * time.Second):
			t.Fatal("waited for a line's lock")
			return false
		}
	}
	idle, busy := &registrar{}, &registrar{}
	passwords.callNow.Store(&callState{routes: map[string]*registrar{"441": busy}})
	if asked(idle) {
		t.Error("two lines without a phone")
	}
	busy.mu.Lock()
	if asked(idle) {
		t.Error("what was seen last is that there is none")
	}
	busy.mu.Unlock()
	fresh := &registrar{}
	fresh.mu.Lock()
	defer fresh.mu.Unlock()
	if !asked(fresh) {
		t.Error("a line that is busy signing a phone in has one")
	}
}

func TestVoicemailOnlyNeedsNoPhone(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for voicemail only", "shared SIP password for voicemail")
	if err != nil {
		t.Fatal(err)
	}
	if err := passwords.update(t.Context(), func(v *passwordValues) { v.Voicemail = voicemailSettings{After: 15, Keep: 90} }); err != nil {
		t.Fatal(err)
	}
	box := voicemailTestBox(t)
	mux := http.NewServeMux()
	voicemailRoutes(mux, box, passwords, func() []voicemailAccount { return nil }, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/voicemail/on", nil))
	saved := passwords.snapshot().Voicemail
	if w.Code != http.StatusNoContent || !box.on() || saved.After != 15 || saved.Keep != 90 {
		t.Fatal(w.Code, saved)
	}
	view := dashboardView{SIPAddress: "192.0.2.1:5060", MissingBind: "192.0.2.9", Accounts: []accountStatus{}}
	if items := healthItems(view); len(items) != 3 {
		t.Fatal("expected the address, WhatsApp and the phone:", items)
	}
	view.VoicemailOnly = true
	if items := healthItems(view); len(items) != 1 || !strings.Contains(items[0].Text, "WhatsApp") {
		t.Fatal("still asks for a phone:", items)
	}
}

// A call answered or declined on the mobile is neither hung up nor missed.
func TestCallsEndedOnAnotherDevice(t *testing.T) {
	alerts := alertSettings{Missed: true, MissedSilenced: true}
	for reason, want := range map[string]struct {
		outcome string
		missed  bool
	}{"accepted_elsewhere": {callElsewhere, false}, "rejected_elsewhere": {callDeclined, false}, "": {callHungUp, true}, "timeout": {callHungUp, true}} {
		if got := endedOutcome(reason); got != want.outcome || alerts.missedCall(callLogEntry{Outcome: got}) != want.missed {
			t.Errorf("%q: %q", reason, got)
		}
	}
}

// endingCall is a call whose end the test decides.
type endingCall struct{ fn func(string) }

func (c *endingCall) OnEnd(fn func(string)) { c.fn = fn }

// Codex, 2026-12-28: the mobile can take a call before the worker for the
// home phones has started. How it ended must not be lost.
func TestHowACallEndedIsNeverLost(t *testing.T) {
	box := voicemailTestBox(t)
	box.settings.Store(&voicemailSettings{On: true})
	for reason, want := range map[string]string{"accepted_elsewhere": callElsewhere, "rejected_elsewhere": callDeclined, "": callHungUp} {
		entries := make(chan string, 1) // Call history is written in the background
		logged := func() string {
			select {
			case outcome := <-entries:
				return outcome
			case <-time.After(5 * time.Second):
				return "nothing"
			}
		}
		b := &bridge{route: func() *registrar { return &registrar{} }, voicemail: box, logCall: func(_ string, _ caller, outcome string, _ int, _ bool, _ time.Time) { entries <- outcome }}
		early := func() *callEnd { // ended before any worker runs
			call := &endingCall{}
			ended := watchEnd(call)
			call.fn(reason)
			return ended
		}
		// A zero Call is not ringing, as one that has ended.
		b.forward(t.Context(), &meowcaller.Call{}, early(), "id", caller{}, []*registrar{{}}, nil, func() {}, nil, false)
		if got := logged(); got != want {
			t.Errorf("%q, home phones: %q, want %q", reason, got, want)
		}
		// The line is free for the next caller before the reason is known, and
		// call history still has the reason.
		late := &endingCall{}
		waiting := watchEnd(late)
		b.forward(t.Context(), &meowcaller.Call{}, waiting, "id", caller{}, []*registrar{{}}, nil, func() { time.AfterFunc(20*time.Millisecond, func() { late.fn(reason) }) }, nil, false)
		if got := logged(); got != want {
			t.Errorf("%q, told after the line was freed: %q, want %q", reason, got, want)
		}
		b.withheldCall(t.Context(), &meowcaller.Call{}, early(), &admittedCall{withheld: callNotAnswered}, &registrar{}, nil)
		if got := logged(); got != want {
			t.Errorf("%q, voicemail only: %q, want %q", reason, got, want)
		}
		// Marked as ended a moment before the library says how.
		call := &endingCall{}
		ended := watchEnd(call)
		time.AfterFunc(20*time.Millisecond, func() { call.fn(reason) })
		if got := ended.outcome(); got != want {
			t.Errorf("%q, told late: %q, want %q", reason, got, want)
		}
	}
	// Told once, and at once to whoever asks afterwards.
	call, told := &endingCall{}, 0
	ended := watchEnd(call)
	ended.whenEnded(func() { told++ })
	call.fn("accepted_elsewhere")
	call.fn("")
	ended.whenEnded(func() { told++ })
	if told != 2 || ended.outcome() != callElsewhere {
		t.Fatal(told, ended.outcome())
	}
}

// John, 2026-12-28: WhatsApp on a mobile in night mode declines a call, which
// ends it here too. Do Not Disturb has nothing to do with it.
func TestVoicemailWhileTheMobileIsInNightMode(t *testing.T) {
	const account, other = "447700900123@s.whatsapp.net", "447700900124@s.whatsapp.net"
	at := func(clock string) time.Time {
		moment, err := time.ParseInLocation("15:04", clock, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return moment
	}
	over, err := voicemailSettings{On: true, NightFrom: "22:00", NightTo: "07:00", NightOff: map[string]bool{other: true}}.validate()
	if err != nil {
		t.Fatal(err)
	}
	day := voicemailSettings{NightFrom: "13:00", NightTo: "14:30"}
	for clock, want := range map[string][2]bool{"21:59": {}, "22:00": {true}, "00:00": {true}, "06:59": {true}, "07:00": {}, "13:00": {false, true}, "14:29": {false, true}, "14:30": {}} {
		if got := [2]bool{over.night(account, at(clock)), day.night(account, at(clock))}; got != want {
			t.Errorf("%s: %v, want %v", clock, got, want)
		}
	}
	if over.night(other, at("23:00")) || (voicemailSettings{On: true}).night(account, at("23:00")) {
		t.Error("not for this account, or not set")
	}
	for _, bad := range [][2]string{{"22:00", ""}, {"", "07:00"}, {"25:00", "07:00"}, {"ten", "07:00"}, {"08:00", "08:00"}} {
		if _, err := (voicemailSettings{NightFrom: bad[0], NightTo: bad[1]}).validate(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}

	box := voicemailTestBox(t)
	b := &bridge{voicemail: box, account: func() string { return account }}
	box.settings.Store(&over)
	if !b.nightMode(at("23:30")) || b.nightMode(at("12:00")) {
		t.Error("night mode is not followed")
	}
	off := over
	off.Off = map[string]bool{account: true}
	box.settings.Store(&off)
	if b.nightMode(at("23:30")) {
		t.Error("voicemail does not answer for this account: its phones must ring")
	}
	start := time.Now()
	if box.settings.Store(&over); !b.untilVoicemail(t.Context(), ringingCall{meowcaller.CallPhaseRinging}, start, 0) || time.Since(start) > time.Second {
		t.Error("it did not answer at once")
	}
}
