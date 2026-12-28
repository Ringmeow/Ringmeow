package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockSettingsWrites makes every save of the settings fail until the
// returned function is called.
func blockSettingsWrites(t *testing.T, p *adminPasswords) func() {
	t.Helper()
	if _, err := p.db.ExecContext(t.Context(), `CREATE TRIGGER test_no_write BEFORE UPDATE ON ringmeow_credentials BEGIN SELECT RAISE(ABORT, 'disk away'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := p.db.ExecContext(context.Background(), `DROP TRIGGER test_no_write`); err != nil {
			t.Error(err)
		}
	}
}

func testPasswords(t *testing.T) (*adminPasswords, string) {
	t.Helper()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	admin := "admin password for review test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for review test")
	if err != nil {
		t.Fatal(err)
	}
	return p, admin
}

func TestCallMailerCountsDroppedMails(t *testing.T) {
	m := &callMailer{queue: make(chan callMail, 1)}
	for range 3 {
		m.add(callMail{subject: "missed"})
	}
	if n := m.dropped.Load(); n != 2 {
		t.Fatalf("dropped %d, want 2", n)
	}
	m.reportDropped()
	if n := m.dropped.Load(); n != 0 {
		t.Fatal("the count was not reset once logged")
	}
}

func TestCallMailerUsesTheSettingsSavedNow(t *testing.T) {
	var mu sync.Mutex
	current := mailOK
	current.Missed = true
	var sentTo []string
	m := &callMailer{queue: make(chan callMail, 4),
		current: func() alertSettings { mu.Lock(); defer mu.Unlock(); return current },
		send: func(_ context.Context, s alertSettings, _, _ string) error {
			mu.Lock()
			defer mu.Unlock()
			sentTo = append(sentTo, s.To)
			return nil
		}}
	old := current
	// The address changed after the call: the e-mail goes to the new one.
	mu.Lock()
	current.To = "new@example.com"
	mu.Unlock()
	if wanted, err := m.try(t.Context(), callMail{settings: old, entry: callLogEntry{Outcome: callNotAnswered}, subject: "missed"}); !wanted || err != nil {
		t.Fatal(wanted, err)
	}
	// Unticked after the call: nothing is sent.
	mu.Lock()
	current.Missed = false
	mu.Unlock()
	if wanted, _ := m.try(t.Context(), callMail{settings: old, entry: callLogEntry{Outcome: callNotAnswered}, subject: "missed"}); wanted {
		t.Fatal("an unticked e-mail was still sent")
	}
	// Unticking only "Also calls silenced by Do Not Disturb" stops a
	// silenced call's e-mail, while other missed calls still send.
	mu.Lock()
	current.Missed, current.MissedSilenced = true, true
	mu.Unlock()
	silenced := callMail{settings: old, entry: callLogEntry{Outcome: callSilenced}, subject: "silenced"}
	unanswered := callMail{settings: old, entry: callLogEntry{Outcome: callNotAnswered}, subject: "missed"}
	if wanted, _ := m.try(t.Context(), silenced); !wanted {
		t.Fatal("a silenced call was not sent with its box ticked")
	}
	mu.Lock()
	current.MissedSilenced = false
	mu.Unlock()
	if wanted, _ := m.try(t.Context(), silenced); wanted {
		t.Fatal("a silenced call was sent after its box was unticked")
	}
	if wanted, _ := m.try(t.Context(), unanswered); !wanted {
		t.Fatal("an unanswered call was not sent")
	}
	mu.Lock()
	current.Missed = false
	mu.Unlock()
	// A blocked-call e-mail needs Blocked callers ticked.
	if wanted, _ := m.try(t.Context(), callMail{settings: old, blocked: true, subject: "blocked"}); wanted {
		t.Fatal("a blocked-call e-mail was sent without its box ticked")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sentTo) != 3 || sentTo[0] != "new@example.com" {
		t.Fatalf("sent to %v", sentTo)
	}
}

func TestCallListSentButNotNotedIsNotSentAgain(t *testing.T) {
	p, admin := testPasswords(t)
	s := mailOK
	s.Daily, s.DailyAt, s.QuietDays = true, "08:00", true
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	sent := 0
	send := func(context.Context, alertSettings, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		sent++
		return nil
	}
	now := time.Date(2026, 12, 27, 8, 0, 0, 0, time.Local)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	tick := make(chan time.Time)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unblock := blockSettingsWrites(t, p)
	go sendCallLists(ctx, p, func(passwordValues, string) string { return "Home" }, nil, send, clock, tick)
	step := func(at time.Time) {
		mu.Lock()
		now = at
		mu.Unlock()
		tick <- at
		tick <- at
	}
	step(now)
	step(now.Add(16 * time.Minute))
	if mu.Lock(); sent != 1 {
		mu.Unlock()
		t.Fatalf("sent %d times while it could not be noted", sent)
	}
	mu.Unlock()
	if p.snapshot().CallListsSent.Daily != "" {
		t.Fatal("noted while saving failed")
	}
	unblock()
	step(now.Add(32 * time.Minute))
	mu.Lock()
	defer mu.Unlock()
	if sent != 1 || p.snapshot().CallListsSent.Daily != "2026-12-27" {
		t.Fatalf("sent %d, noted %q", sent, p.snapshot().CallListsSent.Daily)
	}
}

func TestPhoneBackMailIsTriedAgain(t *testing.T) {
	var sent []string
	fail := false
	w := &phoneWatch{zone: time.UTC, send: func(_ context.Context, _ alertSettings, subject, _ string) error {
		if fail {
			return errors.New("mail server away")
		}
		sent = append(sent, subject)
		return nil
	}}
	s := mailOK
	s.PhoneOffline = true
	box := func(state string) []sipDeviceStatus {
		return []sipDeviceStatus{{IP: "192.168.1.1", Name: "FRITZ!Box", State: state}}
	}
	start := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	ctx := t.Context()
	w.check(ctx, s, box("Registered"), at(0))
	w.check(ctx, s, box("Waiting for registration"), at(1))
	w.check(ctx, s, box("Waiting for registration"), at(12))
	fail = true
	w.check(ctx, s, box("Registered"), at(13))
	fail = false
	w.check(ctx, s, box("Registered"), at(14))
	w.check(ctx, s, box("Registered"), at(15))
	if len(sent) != 2 || !strings.HasSuffix(sent[1], "is back online") {
		t.Fatalf("sent %q", sent)
	}
	// It gives up after alertMailTries failures.
	w.check(ctx, s, box("Waiting for registration"), at(20))
	w.check(ctx, s, box("Waiting for registration"), at(31))
	fail = true
	for i := range alertMailTries + 2 {
		w.check(ctx, s, box("Registered"), at(32+i))
	}
	if st := w.state["192.168.1.1"]; st == nil || st.emailed {
		t.Fatalf("kept trying after alertMailTries: %+v", st)
	}
}

func TestUpdateMailNotedAgainWithoutSendingAgain(t *testing.T) {
	p, admin := testPasswords(t)
	s := mailOK
	s.Updates = true
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	if err := p.noteUpdateMailVersion(t.Context(), "1.0.34-1"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	sent := 0
	unblock := blockSettingsWrites(t, p)
	send := func(context.Context, alertSettings, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		sent++
		go func() { time.Sleep(50 * time.Millisecond); unblock() }()
		return nil
	}
	sendUpdateMail(t.Context(), p, "1.0.35-1", send, 0, []time.Duration{20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, time.Second})
	mu.Lock()
	defer mu.Unlock()
	if sent != 1 || p.snapshot().UpdateMailVersion != "1.0.35-1" {
		t.Fatalf("sent %d, noted %q", sent, p.snapshot().UpdateMailVersion)
	}
}

func TestUpdateMailStopsWhenUnticked(t *testing.T) {
	p, admin := testPasswords(t)
	s := mailOK
	s.Updates = true
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	if err := p.noteUpdateMailVersion(t.Context(), "1.0.34-1"); err != nil {
		t.Fatal(err)
	}
	tries := 0
	send := func(context.Context, alertSettings, string, string) error {
		tries++
		s.Updates = false
		if err := p.saveAlerts(t.Context(), s, admin); err != nil {
			t.Error(err)
		}
		return errors.New("mail server away")
	}
	sendUpdateMail(t.Context(), p, "1.0.35-1", send, 0, []time.Duration{time.Millisecond, time.Millisecond})
	if tries != 1 || p.snapshot().UpdateMailVersion != "1.0.35-1" {
		t.Fatalf("tries %d, noted %q", tries, p.snapshot().UpdateMailVersion)
	}
}

func TestAppPasswordNoteOnlyForAppPasswordProviders(t *testing.T) {
	want := map[string]bool{"gmail": true, "icloud": true, "yahoo": true, "aol": true}
	for _, provider := range mailProviders {
		if provider.AppPassword != want[provider.ID] {
			t.Errorf("%s: AppPassword %v", provider.ID, provider.AppPassword)
		}
	}
}

func TestLineTitlesByAccountNeverWait(t *testing.T) {
	l := &lineTitles{accounts: &whatsappAccounts{}, settings: func() passwordValues { return passwordValues{} }}
	if got := l.forAccount("nobody"); got != "Removed account" {
		t.Fatal(got)
	}
	l.refresh()
	if got := l.forAccount("nobody"); got != "Removed account" {
		t.Fatal(got)
	}
}

func TestLineTitleForAccountKeepsTheFirstMatch(t *testing.T) {
	// A revoked account still listed shares its number with the account
	// that paired it again; the line is the first one, as callLineTitle
	// gives it.
	id := "447700900123@s.whatsapp.net"
	accounts := &whatsappAccounts{entries: []*pairing{{identity: id}, {identity: id}}}
	l := &lineTitles{accounts: accounts, settings: func() passwordValues { return passwordValues{} }}
	l.refresh()
	if got, want := l.forAccount(id), callLineTitle(accounts, passwordValues{}, id); got != want {
		t.Fatalf("forAccount %q, callLineTitle %q", got, want)
	}
}

func TestPhoneBackMailIsAboutThePhoneThatWentOffline(t *testing.T) {
	var sent []string
	fail := false
	w := &phoneWatch{zone: time.UTC, send: func(_ context.Context, _ alertSettings, subject, text string) error {
		if fail {
			return errors.New("mail server away")
		}
		sent = append(sent, subject+"\n"+text)
		return nil
	}}
	s := mailOK
	s.PhoneOffline = true
	row := func(state string, exts ...sipExtensionStatus) []sipDeviceStatus {
		return []sipDeviceStatus{{IP: "192.168.1.50", State: state, Extensions: exts}}
	}
	start := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	ctx := t.Context()
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(0))
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(1))
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(12))
	if len(sent) != 1 {
		t.Fatalf("offline e-mail: %q", sent)
	}
	// Another phone takes the address and logs in with its own login.
	other := row("Registered", sipExtensionStatus{"6001", "Waiting for registration"}, sipExtensionStatus{"6002", "Registered"})
	w.check(ctx, s, other, at(13))
	if len(sent) != 1 {
		t.Fatalf("another phone confirmed this one: %q", sent)
	}
	// It comes back at 14, the e-mail fails, and goes again before a retry.
	fail = true
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(14))
	fail = false
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(15))
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(16))
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(17))
	if len(sent) != 2 || !strings.Contains(sent[1], "again at 20:16") || !strings.Contains(sent[1], "offline since 20:15") {
		t.Fatalf("new time offline: %q", sent)
	}
	// A retry gives the time it first came back.
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(20))
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(31))
	fail = true
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(32))
	fail = false
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(33))
	if len(sent) != 4 || !strings.Contains(sent[3], "again at 20:32") {
		t.Fatalf("retry: %q", sent)
	}
	// The same while another phone keeps the address logged in.
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(40))
	w.check(ctx, s, row("Waiting for registration", sipExtensionStatus{"6001", "Waiting for registration"}), at(51))
	fail = true
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}), at(52))
	fail = false
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Waiting for registration"}, sipExtensionStatus{"6002", "Registered"}), at(53))
	w.check(ctx, s, row("Registered", sipExtensionStatus{"6001", "Registered"}, sipExtensionStatus{"6002", "Registered"}), at(54))
	if len(sent) != 6 || !strings.Contains(sent[5], "again at 20:54") || !strings.Contains(sent[5], "offline since 20:53") {
		t.Fatalf("mixed address: %q", sent)
	}
}

func TestPhoneMailsFollowTheLoginsThatWereOnline(t *testing.T) {
	var sent []string
	w := &phoneWatch{zone: time.UTC, send: func(_ context.Context, _ alertSettings, subject, text string) error {
		sent = append(sent, subject+"\n"+text)
		return nil
	}}
	s := mailOK
	s.PhoneOffline = true
	row := func(state string, exts ...sipExtensionStatus) []sipDeviceStatus {
		return []sipDeviceStatus{{IP: "192.168.1.50", State: state, Extensions: exts}}
	}
	start := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	ctx := t.Context()
	waiting := func(user string) sipExtensionStatus { return sipExtensionStatus{user, "Waiting for registration"} }
	online := func(user string) sipExtensionStatus { return sipExtensionStatus{user, "Registered"} }

	// 6002 is set up for this phone but has never logged in: only 6001 has
	// to be back for the "back online" e-mail, and later outages are sent.
	w.check(ctx, s, row("Registered", online("6001"), waiting("6002")), at(0))
	w.check(ctx, s, row("Waiting for registration", waiting("6001"), waiting("6002")), at(1))
	w.check(ctx, s, row("Waiting for registration", waiting("6001"), waiting("6002")), at(12))
	w.check(ctx, s, row("Registered", online("6001"), waiting("6002")), at(13))
	if len(sent) != 2 || !strings.Contains(sent[1], "again at 20:13") {
		t.Fatalf("a login never used held back the back-online e-mail: %q", sent)
	}
	w.check(ctx, s, row("Waiting for registration", waiting("6001"), waiting("6002")), at(20))
	w.check(ctx, s, row("Waiting for registration", waiting("6001"), waiting("6002")), at(31))
	if len(sent) != 3 {
		t.Fatalf("the next outage was not sent: %q", sent)
	}

	// 6001 is replaced by 6003 while it is offline: nothing is sent about
	// 6001 coming back, and 6003 is watched once it logs in.
	w.check(ctx, s, row("Registered", online("6003")), at(40))
	if len(sent) != 3 {
		t.Fatalf("the replacement login confirmed the old one: %q", sent)
	}
	w.check(ctx, s, row("Waiting for registration", waiting("6003")), at(41))
	w.check(ctx, s, row("Waiting for registration", waiting("6003")), at(52))
	w.check(ctx, s, row("Registered", online("6003")), at(53))
	if len(sent) != 5 || !strings.Contains(sent[3], "since 20:41") || !strings.Contains(sent[4], "offline since 20:41") || !strings.Contains(sent[4], "again at 20:53") {
		t.Fatalf("the replacement login is not watched: %q", sent)
	}

	// Replaced while offline and the replacement not logged in yet: no
	// outage for it until it has been online.
	w.check(ctx, s, row("Waiting for registration", waiting("6003")), at(60))
	w.check(ctx, s, row("Waiting for registration", waiting("6003")), at(71))
	w.check(ctx, s, row("Waiting for registration", waiting("6004")), at(72))
	w.check(ctx, s, row("Waiting for registration", waiting("6004")), at(90))
	if len(sent) != 6 {
		t.Fatalf("a login never online was reported offline: %q", sent)
	}
	w.check(ctx, s, row("Registered", online("6004")), at(91))
	if len(sent) != 6 {
		t.Fatalf("a back-online e-mail for a replaced login: %q", sent)
	}

	// Replaced before the offline e-mail was due: that outage is over too,
	// and the replacement is not reported until it has been online.
	w.check(ctx, s, row("Waiting for registration", waiting("6004")), at(100))
	w.check(ctx, s, row("Waiting for registration", waiting("6005")), at(102))
	w.check(ctx, s, row("Waiting for registration", waiting("6005")), at(130))
	if len(sent) != 6 {
		t.Fatalf("an outage outlived its replaced login: %q", sent)
	}
	w.check(ctx, s, row("Registered", online("6005")), at(131))
	w.check(ctx, s, row("Waiting for registration", waiting("6005")), at(132))
	w.check(ctx, s, row("Waiting for registration", waiting("6005")), at(143))
	if len(sent) != 7 || !strings.Contains(sent[6], "since 22:12") {
		t.Fatalf("the replacement is not watched once online: %q", sent)
	}
}
