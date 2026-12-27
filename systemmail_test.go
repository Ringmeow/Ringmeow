package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPhoneWatch(t *testing.T) {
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
	box := func(state string) []sipDeviceStatus {
		return []sipDeviceStatus{{IP: "192.168.1.1", Name: "FRITZ!Box", State: state, Extensions: []sipExtensionStatus{{User: "6001"}}}}
	}
	start := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	ctx := t.Context()
	// Never seen online since start: nothing.
	if did := w.check(ctx, s, box("Waiting for registration"), at(0)); did != nil {
		t.Fatalf("a phone not yet seen online sent %v", did)
	}
	w.check(ctx, s, box("Waiting for registration"), at(30))
	if len(sent) != 0 {
		t.Fatal("a phone never seen online sent an e-mail")
	}
	w.check(ctx, s, box("Registered"), at(31))
	w.check(ctx, s, box("Waiting for registration"), at(32))
	if w.check(ctx, s, box("Waiting for registration"), at(41)); len(sent) != 0 {
		t.Fatal("e-mailed before 10 minutes offline")
	}
	w.check(ctx, s, box("Waiting for registration"), at(42))
	w.check(ctx, s, box("Waiting for registration"), at(50))
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "Ringmeow: FRITZ!Box (192.168.1.1) is offline\n") ||
		!strings.Contains(sent[0], "since 20:32 on Sunday 27 December") || !strings.Contains(sent[0], "SIP username: 6001") || !strings.Contains(sent[0], "not one handset behind it") {
		t.Fatalf("offline e-mail: %q", sent)
	}
	w.check(ctx, s, box("Registered"), at(55))
	if len(sent) != 2 || !strings.HasPrefix(sent[1], "Ringmeow: FRITZ!Box (192.168.1.1) is back online\n") {
		t.Fatalf("back e-mail: %q", sent)
	}
	// A short drop sends nothing, and no "back" e-mail either.
	w.check(ctx, s, box("Waiting for registration"), at(60))
	w.check(ctx, s, box("Registered"), at(65))
	if len(sent) != 2 {
		t.Fatal("a short drop sent an e-mail")
	}
	// Failing sends stop after alertMailTries, without a "back" e-mail.
	fail = true
	w.check(ctx, s, box("Waiting for registration"), at(70))
	for i := 0; i < alertMailTries+3; i++ {
		w.check(ctx, s, box("Waiting for registration"), at(80+i))
	}
	if st := w.state["192.168.1.1"]; st == nil || !st.gaveUp || st.failures != alertMailTries {
		t.Fatalf("state after failures: %+v", st)
	}
	fail = false
	w.check(ctx, s, box("Registered"), at(100))
	if len(sent) != 2 {
		t.Fatal("a back e-mail was sent without an offline e-mail")
	}
	// Not ticked: nothing. A phone without a number is not watched.
	s.PhoneOffline = false
	w.check(ctx, s, box("Waiting for registration"), at(101))
	w.check(ctx, s, box("Waiting for registration"), at(130))
	w.check(ctx, s, box("No SIP extension assigned"), at(131))
	if len(sent) != 2 || w.state["192.168.1.1"] != nil {
		t.Fatalf("sent %d, state %+v", len(sent), w.state["192.168.1.1"])
	}
	// A phone removed from the list is forgotten.
	w.check(ctx, s, box("Registered"), at(132))
	w.check(ctx, s, nil, at(133))
	if len(w.state) != 0 {
		t.Fatal("a removed phone was kept")
	}
}

func TestSendUpdateMail(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for update mail test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for update mail test")
	if err != nil {
		t.Fatal(err)
	}
	var subjects, texts []string
	failing := false
	send := func(_ context.Context, _ alertSettings, subject, text string) error {
		if failing {
			return errors.New("mail server away")
		}
		subjects, texts = append(subjects, subject), append(texts, text)
		return nil
	}
	ctx := t.Context()
	// The first start with update e-mails notes the version and sends nothing.
	sendUpdateMail(ctx, p, "1.0.33-1", send, 0, nil)
	if len(subjects) != 0 || p.snapshot().UpdateMailVersion != "1.0.33-1" {
		t.Fatal("first start sent an e-mail or did not note the version")
	}
	// Not ticked: the update is noted without an e-mail.
	sendUpdateMail(ctx, p, "1.0.34-1", send, 0, nil)
	if len(subjects) != 0 || p.snapshot().UpdateMailVersion != "1.0.34-1" {
		t.Fatal("an update sent an e-mail without the box ticked")
	}
	s := mailOK
	s.Updates = true
	if err := p.saveAlerts(ctx, s, admin); err != nil {
		t.Fatal(err)
	}
	// Ticked, but sending fails: not noted, so the next start tries again.
	failing = true
	sendUpdateMail(ctx, p, "1.0.35-1", send, 0, []time.Duration{time.Millisecond})
	if p.snapshot().UpdateMailVersion != "1.0.34-1" {
		t.Fatal("a failed update e-mail was noted as sent")
	}
	failing = false
	sendUpdateMail(ctx, p, "1.0.35-1", send, 0, nil)
	if len(subjects) != 1 || subjects[0] != "Ringmeow: updated to version 1.0.35-1" || !strings.Contains(texts[0], "from version 1.0.34-1 to 1.0.35-1") || !strings.Contains(texts[0], "What's new:") {
		t.Fatalf("update e-mail: %q %q", subjects, texts)
	}
	sendUpdateMail(ctx, p, "1.0.35-1", send, 0, nil)
	if len(subjects) != 1 || p.snapshot().UpdateMailVersion != "1.0.35-1" {
		t.Fatal("the same update was e-mailed twice")
	}
}

func TestHealthReport(t *testing.T) {
	phones := []sipDeviceStatus{
		{IP: "192.168.1.20", Name: "Kitchen", State: "Waiting for registration"},
		{IP: "192.168.1.1", Name: "FRITZ!Box", State: "Registered"},
	}
	accounts := []healthAccount{{Label: "Home (+447700900100)", WhatsApp: "Connected"}, {Label: "Work", WhatsApp: "Disconnected"}}
	got := healthReport("1.0.35-1", phones, accounts, 4<<30, 30<<30)
	for _, want := range []string{
		"\nRingmeow health\n  Version: 1.0.35-1\n",
		"  Phone FRITZ!Box (192.168.1.1): online\n  Phone Kitchen (192.168.1.20): offline  << needs attention\n",
		"  WhatsApp Home (+447700900100): connected\n  WhatsApp Work: disconnected  << needs attention\n",
		"  Storage: 4.0 GB free of 30.0 GB\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if low := healthReport("1", nil, nil, 1<<30, 30<<30); !strings.Contains(low, "Running low") || !strings.Contains(low, "Phones: none set up") || !strings.Contains(low, "WhatsApp: no account linked") {
		t.Errorf("low space or empty lists:\n%s", low)
	}
	// The weekly list ends with the report, a quiet week too.
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	if _, text, _ := callListMail(mailOK, nil, day, day.AddDate(0, 0, 7), true, func(string) string { return "" }, got); !strings.Contains(text, "There were no calls") || !strings.Contains(text, "Ringmeow health") {
		t.Errorf("weekly list without calls:\n%s", text)
	}
}

func TestSampleMails(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	settings := passwordValues{Alerts: mailOK, RecentCalls: []callLogEntry{{At: now.AddDate(0, 0, -1), Caller: "Mum", Outcome: callNotAnswered, Account: "a"}}}
	want := map[string]string{
		"missed":     "[Test] Ringmeow: missed call from Misty",
		"blocked":    "[Test] Ringmeow: blocked call from +447700900999",
		"daily":      "[Test] Ringmeow: 1 call on Sunday 27 December, 1 missed",
		"weekly":     "[Test] Ringmeow: 1 call from Monday 21 December to Sunday 27 December, 1 missed",
		"phone":      "[Test] Ringmeow: Kitchen phone (example) (192.168.1.50) is offline",
		"update":     "[Test] Ringmeow: updated to version " + appVersion,
		"disconnect": "[Test] Ringmeow: WhatsApp account 1 (example) is disconnected from WhatsApp",
	}
	for _, kind := range testMailKinds {
		subject, text, ok := sampleMail(kind, settings, now, time.UTC, func(string) string { return "Home" }, func() string { return "\nRingmeow health\n" })
		if !ok || subject != want[kind] || !strings.HasPrefix(text, testMailNote) {
			t.Errorf("%s: %v %q\n%s", kind, ok, subject, text)
		}
		if kind == "update" && strings.Contains(text, "from version "+appVersion+" to "+appVersion) {
			t.Errorf("update test names the same version twice:\n%s", text)
		}
		if (kind == "weekly") != strings.Contains(text, "Ringmeow health") {
			t.Errorf("%s: health check placement wrong", kind)
		}
	}
	if len(want) != len(testMailKinds) {
		t.Error("a test e-mail kind is not checked")
	}
	if _, _, ok := sampleMail("nonsense", settings, now, time.UTC, nil, nil); ok {
		t.Error("an unknown kind made an e-mail")
	}
}
