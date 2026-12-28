package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	// Voicemail only: no phone rings, however important the caller is.
	set(voicemailSettings{On: true, Only: true})
	expect(callNotAnswered, mum)
	expect(callNotAnswered, caller{})
	// With voicemail itself off, the box alone must not silence the phones.
	set(voicemailSettings{Only: true})
	quiet = false
	expect("", caller{})
	route = &registrar{}
	expect(callNoPhone, caller{})
	b.voicemail = nil
	expect(callNoPhone, caller{})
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
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/voicemail/only", nil))
	saved := passwords.snapshot().Voicemail
	if w.Code != http.StatusNoContent || !box.only() || !saved.noPhones() || saved.After != 15 || saved.Keep != 90 {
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
