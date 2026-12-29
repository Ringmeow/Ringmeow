package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
)

func TestCallLogKeepsNewestCallsAndPersists(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("c3", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for call log test", "shared SIP password for call log test")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	for i := range maxRecentCalls + 5 {
		if err := p.noteCall(t.Context(), callLogEntry{At: start.Add(time.Duration(i) * time.Minute), Account: "441", Caller: fmt.Sprint("caller ", i), Outcome: callAnswered}); err != nil {
			t.Fatal(err)
		}
	}
	restored, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	calls := restored.snapshot().RecentCalls
	if len(calls) != maxRecentCalls || calls[0].Caller != fmt.Sprint("caller ", maxRecentCalls+4) || calls[len(calls)-1].Caller != "caller 5" {
		t.Fatalf("kept %d calls, newest %q, oldest %q", len(calls), calls[0].Caller, calls[len(calls)-1].Caller)
	}
	if err := restored.clearCalls(t.Context()); err != nil {
		t.Fatal(err)
	}
	again, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.snapshot().RecentCalls) != 0 {
		t.Fatal("cleared calls came back")
	}
}

// CodeRabbit, 2026-12-28: a call whose voicemail took long to save is noted
// after a later call, and still belongs below it.
func TestCallHistoryIsInTheOrderOfItsTimes(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("c4", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for call order", "shared SIP password for call order")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	for i, minute := range []int{1, 5, 3, 3, 0, 6} {
		if err := p.noteCall(t.Context(), callLogEntry{At: start.Add(time.Duration(minute) * time.Minute), Caller: fmt.Sprintf("%d#%d ", minute, i), Outcome: callAnswered}); err != nil {
			t.Fatal(err)
		}
	}
	got := ""
	for _, call := range p.snapshot().RecentCalls {
		got += call.Caller
	}
	if got != "6#5 5#1 3#3 3#2 1#0 0#4 " {
		t.Fatalf("order %s", got)
	}

	// Older versions could save calls out of order: the next call puts all of
	// them right.
	at := func(minute int) callLogEntry {
		return callLogEntry{At: start.Add(time.Duration(minute) * time.Minute), Caller: fmt.Sprint(minute), Outcome: callAnswered}
	}
	if err := p.update(t.Context(), func(v *passwordValues) { v.RecentCalls = []callLogEntry{at(1), at(5)} }); err != nil {
		t.Fatal(err)
	}
	if err := p.noteCall(t.Context(), at(3)); err != nil {
		t.Fatal(err)
	}
	got = ""
	for _, call := range p.snapshot().RecentCalls {
		got += call.Caller
	}
	if got != "531" {
		t.Fatalf("order after an older version %s", got)
	}
}

// CodeRabbit, 2026-12-29: with a full list from before the clock was put back,
// new calls must not be the ones that go.
func TestNewCallsStayAfterTheClockWasPutBack(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("c5", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for the clock", "shared SIP password for the clock")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Hour)
	if err := p.update(t.Context(), func(v *passwordValues) {
		for i := range maxRecentCalls {
			v.RecentCalls = append(v.RecentCalls, callLogEntry{At: now.Add(24*time.Hour - time.Duration(i)*time.Minute), Caller: "before", Outcome: callAnswered})
		}
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := p.noteCall(t.Context(), callLogEntry{At: now.Add(time.Duration(i) * time.Minute), Caller: fmt.Sprint(i), Outcome: callAnswered}); err != nil {
			t.Fatal(err)
		}
	}
	calls := p.snapshot().RecentCalls
	if n := len(calls); n != maxRecentCalls || calls[n-3].Caller+calls[n-2].Caller+calls[n-1].Caller != "210" || calls[0].Caller != "before" {
		t.Fatalf("%d calls, the last %+v", n, calls[n-3:])
	}
}

func TestRecentCallRowsNameAccounts(t *testing.T) {
	zone := time.FixedZone("test", 0)
	rows := recentCallRows([]callLogEntry{
		{At: time.Date(2026, 12, 14, 18, 5, 0, 0, time.UTC), Account: "441", Caller: "Granny", Outcome: callAnswered},
		{At: time.Date(2026, 12, 13, 7, 30, 0, 0, time.UTC), Account: "gone", Caller: "+447700900100", Outcome: callBlocked},
		{At: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC), Account: "441", Caller: "+442012345678", Outcome: callNoAnswer, Outgoing: true},
	}, []accountStatus{{Number: 1, FriendlyName: "Home", identity: "441"}}, zone)
	want := []recentCallRow{
		{Time: "Mon 14 Dec 18:05", Caller: "Granny", Account: "Home", Outcome: callAnswered, Direction: "Incoming"},
		{Time: "Sun 13 Dec 07:30", Caller: "+447700900100", Account: "Removed account", Outcome: callBlocked, Direction: "Incoming"},
		{Time: "Sat 12 Dec 09:00", Caller: "+442012345678", Account: "Home", Outcome: callNoAnswer, Direction: "Outgoing"},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("got %+v", rows)
	}
	for who, label := range map[caller]string{{Username: "Granny", Phone: "447700900100"}: "Granny", {Phone: "447700900100"}: "+447700900100", {Phone: "+447700900100"}: "+447700900100", {}: "Unknown caller"} {
		if got := callerLabel(who); got != label {
			t.Errorf("callerLabel(%+v) = %q, want %q", who, got, label)
		}
	}
}

func TestWhatsNewNote(t *testing.T) {
	// John, 2026-12-28: "Set it normal mode by default and let the user change it".
	theme, _ := dashboardFiles.ReadFile("admin_assets/theme.js")
	page, _ := dashboardFiles.ReadFile("admin_assets/dashboard.html")
	if !strings.Contains(string(theme), `localStorage.getItem(key) || "light"`) || !strings.Contains(string(theme), `choice === "dark" || (choice === "auto" && device.matches)`) || !strings.Contains(string(page), `<select data-appearance><option value="light">`) {
		t.Fatal("the Dashboard must be light until someone chooses otherwise")
	}
	if note := whatsNew("2.1.0-1"); !strings.Contains(note, "extension") {
		t.Fatalf("2.1.0 note = %q", note)
	}
	if note := whatsNew("2.0.1-1"); !strings.Contains(note, "tablet") {
		t.Fatalf("2.0.1 note = %q", note)
	}
	if note := whatsNew("2.0.0-1"); !strings.Contains(note, "Voicemail") || !strings.Contains(note, "Dark mode") || !strings.Contains(note, "off until you turn them on") {
		t.Fatalf("2.0.0 note = %q", note)
	}
	if note := whatsNew("1.0.35-1"); !strings.Contains(note, "blocked caller") || !strings.Contains(note, "Send a test") || !strings.Contains(note, "alert settings are kept") {
		t.Fatalf("1.0.35 note = %q", note)
	}
	if note := whatsNew("1.0.34-1"); !strings.Contains(note, "rejects an incomplete call offer or answer") || !strings.Contains(note, "Nothing else changes") {
		t.Fatalf("1.0.34 note = %q", note)
	}
	if note := whatsNew("0.1.84-1"); !strings.Contains(note, "short tone") {
		t.Fatalf("0.1.84 note: %q", note)
	}
	if note := whatsNew("1.0.33-1"); !strings.Contains(note, "No phone") && !strings.Contains(note, "phone is set up") || !strings.Contains(note, "Debian 13") {
		t.Fatalf("1.0.33 note = %q", note)
	}
	if note := whatsNew("1.0.32-1"); !strings.Contains(note, "main page") || !strings.Contains(note, "did not install") {
		t.Fatalf("1.0.32 note = %q", note)
	}
	if note := whatsNew("1.0.31-1"); !strings.Contains(note, "iPhone") || !strings.Contains(note, "between the clock and the top bar") || !strings.Contains(note, "Menu button") {
		t.Fatalf("1.0.31 note = %q", note)
	}
	if note := whatsNew("1.0.30-1"); !strings.Contains(note, "iPhone") || !strings.Contains(note, "behind the clock") {
		t.Fatalf("1.0.30 note = %q", note)
	}
	if note := whatsNew("1.0.29-1"); !strings.Contains(note, "no longer marked experimental") {
		t.Fatalf("1.0.29 note = %q", note)
	}
	if note := whatsNew("1.0.28-1"); !strings.Contains(note, "its own SIP login") || !strings.Contains(note, "30 days") {
		t.Fatalf("1.0.28 note = %q", note)
	}
	if note := whatsNew("1.0.27-1"); !strings.Contains(note, "back and forth between pages") || !strings.Contains(note, "a minute") {
		t.Fatalf("1.0.27 note = %q", note)
	}
	if note := whatsNew("1.0.26-1"); !strings.Contains(note, "switch tabs") || !strings.Contains(note, "while the tab stays open") {
		t.Fatalf("1.0.26 note = %q", note)
	}
	if note := whatsNew("1.0.25-1"); !strings.Contains(note, "From 22:00") || !strings.Contains(note, "close a Dashboard tab") {
		t.Fatalf("1.0.25 note = %q", note)
	}
	if note := whatsNew("1.0.24-1"); !strings.Contains(note, "last click") || !strings.Contains(note, "FRITZ!Box") {
		t.Fatalf("1.0.24 note = %q", note)
	}
	if note := whatsNew("1.0.23-1"); !strings.Contains(note, "30 minutes without use") || !strings.Contains(note, "older version") {
		t.Fatalf("1.0.23 note = %q", note)
	}
	if note := whatsNew("1.0.22-1"); !strings.Contains(note, "starts ringing") || !strings.Contains(note, "call ID") {
		t.Fatalf("1.0.22 note = %q", note)
	}
	if note := whatsNew("1.0.21-1"); !strings.Contains(note, "tall screen") {
		t.Fatalf("1.0.21 note = %q", note)
	}
	if note := whatsNew("1.0.20-1"); !strings.Contains(note, "Webhook for calls") || !strings.Contains(note, "Log page") {
		t.Fatalf("1.0.20 note = %q", note)
	}
	if note := whatsNew("1.0.18-1"); !strings.Contains(note, "setup assistant adds") {
		t.Fatalf("1.0.18 note: %q", note)
	}
	if note := whatsNew("1.0.17-1"); !strings.Contains(note, "70 antivirus") {
		t.Fatalf("1.0.17 note: %q", note)
	}
	if note := whatsNew("1.0.16-1"); !strings.Contains(note, "Ben and Jerry") {
		t.Fatalf("1.0.16 note: %q", note)
	}
	if note := whatsNew("1.0.15-1"); !strings.Contains(note, "Welcome to Ringmeow") {
		t.Fatalf("1.0.15 note: %q", note)
	}
	if note := whatsNew("1.0.14-1"); !strings.Contains(note, "virus protection") {
		t.Fatalf("1.0.14 note: %q", note)
	}
	if note := whatsNew("1.0.13-1"); !strings.Contains(note, "WhatsApp LLC") {
		t.Fatalf("1.0.13 note: %q", note)
	}
	if note := whatsNew("1.0.12-1"); !strings.Contains(note, "log in") {
		t.Fatalf("1.0.12 note: %q", note)
	}
	if note := whatsNew("1.0.11-1"); !strings.Contains(note, "Remove button") {
		t.Fatalf("1.0.11 note: %q", note)
	}
	if note := whatsNew("1.0.10-1"); !strings.Contains(note, "ask you first") {
		t.Fatalf("1.0.10 note: %q", note)
	}
	if note := whatsNew("1.0.9-1"); !strings.Contains(note, "cat meow") {
		t.Fatalf("1.0.9 note: %q", note)
	}
	if note := whatsNew("1.0.8-1"); !strings.Contains(note, "never takes a login") {
		t.Fatalf("1.0.8 note: %q", note)
	}
	if note := whatsNew("1.0.7-1"); !strings.Contains(note, "without saving first") {
		t.Fatalf("1.0.7 note: %q", note)
	}
	if note := whatsNew("1.0.6-1"); !strings.Contains(note, "Only these addresses") {
		t.Fatalf("1.0.6 note: %q", note)
	}
	if note := whatsNew("1.0.5-1"); !strings.Contains(note, "Add a phone") || !strings.Contains(note, "new backup") {
		t.Fatalf("1.0.5 note: %q", note)
	}
	if note := whatsNew("1.0.4-1"); !strings.Contains(note, "WhatsApp accounts link") {
		t.Fatalf("1.0.4 note: %q", note)
	}
	if note := whatsNew("1.0.3-1"); !strings.Contains(note, "Ringmeow™") {
		t.Fatalf("1.0.3 note: %q", note)
	}
	if note := whatsNew("1.0.2-1"); !strings.Contains(note, "quick check") {
		t.Fatalf("1.0.2 note: %q", note)
	}
	if note := whatsNew("1.0.1-1"); !strings.Contains(note, "encrypted database") {
		t.Fatalf("1.0.1 note: %q", note)
	}
	if note := whatsNew("1.0.0-1"); !strings.Contains(note, "Ringmeow 1.0") || !strings.Contains(note, "everything is now called Ringmeow") {
		t.Fatalf("1.0.0 note: %q", note)
	}
	if note := whatsNew("0.1.89-1"); !strings.Contains(note, "fresh new look") {
		t.Fatalf("0.1.89 note: %q", note)
	}
	if note := whatsNew("0.1.88-1"); !strings.Contains(note, "Ringmeeeooow?!") || !strings.Contains(note, "Misty the Cat") {
		t.Fatalf("0.1.88 note: %q", note)
	}
	if note := whatsNew("0.1.87-1"); !strings.Contains(note, "github.com/Ringmeow/Ringmeow") {
		t.Fatalf("0.1.87 note: %q", note)
	}
	if note := whatsNew("0.1.86-1"); !strings.Contains(note, "new logo") {
		t.Fatalf("0.1.86 note: %q", note)
	}
	if note := whatsNew("9.9.9-1"); note != "Ringmeow was updated to version 9.9.9-1." {
		t.Fatalf("fallback note: %q", note)
	}
}

func TestOverviewShowsCallsBackupAndWhatsNew(t *testing.T) {
	calls := make([]recentCallRow, 7)
	for i := range calls {
		calls[i] = recentCallRow{Time: "Mon 14 Dec 18:05", Caller: fmt.Sprint("Caller <", i, ">"), Account: "Home", Outcome: callNotAnswered}
	}
	view := dashboardView{Version: "0.1.84-1", DNDOverview: "Off", FormToken: "tok", CanBackup: true, BackupDue: true, WhatsNew: whatsNew("0.1.84-1"),
		RecentCalls: calls[:shownRecentCalls], MoreCalls: calls[shownRecentCalls:], AllCalls: calls, MaxCalls: maxRecentCalls,
		Accounts: []accountStatus{{Number: 1, liveStatus: liveStatus{Name: "+447700900100", WhatsApp: "Connected"}}}}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`<h2 id="whats-new-title">What's new in version 0.1.84-1</h2>`,
		`<a href="#about">Run the 2-minute quick check</a>`,
		`<form action="/whats-new" method="post"><input type="hidden" name="token" value="tok"><a href="https://github.com/Ringmeow/Ringmeow/releases/tag/v0.1.84-1"`,
		`You have not downloaded a backup yet.`,
		`<a href="#backup">Back up now`,
		`<form action="/calls/clear" method="post" id="clear-calls"><input type="hidden" name="token" value="tok">`,
		`<strong>Caller &lt;0&gt;</strong>`,
		`<a href="#call-history">See all 7 calls in Call history ›</a>`,
		`<h2 id="recent-calls-title">Call history</h2>`,
		`<section class="panel settings-view" id="call-history" data-dashboard-view="call-history" data-title="Call history"`,
		`<a href="#call-history"><span aria-hidden="true">☰</span> Call history</a>`,
		`The last 200 calls are kept`,
		`<strong>Caller &lt;6&gt;</strong>`,
		`<span class="call-outcome" data-outcome="Not answered">Not answered</span>`,
		`No backup has been downloaded from this Dashboard yet.`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(html, `id="update-progress"`) {
		t.Error("update progress shown without a pending update")
	}

	// A recent backup, a seen version and no calls hide the extras.
	view.BackupDue, view.LastBackup, view.WhatsNew, view.RecentCalls, view.MoreCalls, view.AllCalls = false, "1 December 2026", "", nil, nil, nil
	buf.Reset()
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html = buf.String()
	for _, part := range []string{`class="backup-reminder"`, `id="whats-new-title"`, `id="clear-calls"`} {
		if strings.Contains(html, part) {
			t.Errorf("unexpected %q", part)
		}
	}
	for _, part := range []string{`No calls yet.`, `Last backup downloaded on 1 December 2026.`} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
}

func TestUpdateProgressPage(t *testing.T) {
	view := dashboardView{Version: "0.1.84-1", DNDOverview: "Off", FormToken: "tok", UpdatePending: true, Message: "Update requested."}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`<section class="panel update-progress" id="update-progress" data-version="0.1.84-1" aria-live="polite">`,
		`<p id="update-progress-text">Update requested.</p>`,
		`<li data-update-step="wait" class="active">`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(html, `role="status" data-notice-view`) {
		t.Error("the plain notice repeats the update message")
	}
}

func TestTestToneIsAudibleAndShaped(t *testing.T) {
	mono := testTone(8000, 1)
	if seconds := float64(len(mono)) / 2 / 8000; seconds < 3 || seconds > 5 {
		t.Fatalf("tone lasts %.1f seconds", seconds)
	}
	sample := func(pcm []byte, i int) int16 { return int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8) }
	if sample(mono, 0) != 0 {
		t.Fatal("tone does not fade in")
	}
	var peak int16
	for i := range len(mono) / 2 {
		peak = max(peak, sample(mono, i))
	}
	if peak < 8000 || peak > 11000 {
		t.Fatalf("peak %d, want about a third of full scale", peak)
	}
	stereo := testTone(8000, 2)
	if len(stereo) != 2*len(mono) || sample(stereo, 200) != sample(stereo, 201) || sample(stereo, 200) != sample(mono, 100) {
		t.Fatal("stereo channels differ from the mono tone")
	}
}

// TestRingMyPhonesPlaysToneWhenAnswered answers a test call on a fake phone
// and checks that audio arrives before Ringmeow hangs up.
func TestRingMyPhonesPlaysToneWhenAnswered(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	peerUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer peerUA.Close()
	bridgePort, peerPort := udpPort(t), udpPort(t)
	for peerPort == bridgePort {
		peerPort = udpPort(t)
	}
	codecs := diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw}})
	transport := func(port int) diago.Transport {
		return diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: port, RewriteContact: true}
	}
	bridgePhone := diago.NewDiago(ua, codecs, diago.WithTransport(transport(bridgePort)))
	if err := bridgePhone.ServeBackground(ctx, func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}
	type heard struct {
		bytes, distinct int
		lasted          time.Duration
	}
	result := make(chan heard, 1)
	peerPhone := diago.NewDiago(peerUA, codecs, diago.WithTransport(transport(peerPort)))
	if err := peerPhone.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		med, err := d.Answer(diago.AnswerOptions{})
		if err != nil {
			t.Error(err)
			return
		}
		answered := time.Now()
		reader, err := med.AudioReader()
		if err != nil {
			t.Error(err)
			return
		}
		var got heard
		values := make(map[byte]bool)
		buf := make([]byte, 1500)
		for {
			n, err := reader.Read(buf)
			for _, b := range buf[:n] {
				values[b] = true
			}
			got.bytes += n
			if err != nil || d.Context().Err() != nil {
				break
			}
		}
		got.distinct, got.lasted = len(values), time.Since(answered)
		result <- got
	}); err != nil {
		t.Fatal(err)
	}
	peer := netip.MustParseAddr("127.0.0.1")
	route := &registrar{peer: peer, user: "6001", protocol: "udp", address: netip.AddrPortFrom(peer, uint16(peerPort)), bindingExpiry: time.Now().Add(time.Hour)}
	if err := ringForAlert(ctx, bridgePhone, &sipDialogPeers{registrar: route}, route, phoneTestRingFor, testCallerName); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		// A-law at 8 kHz is 8000 bytes a second; the tone is about four.
		if got.bytes < 16000 || got.distinct < 20 {
			t.Fatalf("heard %d bytes with %d different values", got.bytes, got.distinct)
		}
		if got.lasted < 3*time.Second || got.lasted > 10*time.Second {
			t.Fatalf("answered test call lasted %v", got.lasted)
		}
	case <-ctx.Done():
		t.Fatal("the phone did not hear the test call end")
	}
}

func TestOutgoingCallLabelAndSavedDirection(t *testing.T) {
	callers := &allowedCallers{entries: map[string]caller{"442012345678@s.whatsapp.net": {Phone: "442012345678", Username: "Granny"}}}
	o := &outgoingCalls{callers: callers}
	if got := o.outgoingLabel("+442012345678"); got != "Granny" {
		t.Errorf("listed number shows %q", got)
	}
	if got := o.outgoingLabel("+447700900100"); got != "+447700900100" {
		t.Errorf("unlisted number shows %q", got)
	}
	if got := (&outgoingCalls{}).outgoingLabel("+447700900100"); got != "+447700900100" {
		t.Errorf("no caller lists shows %q", got)
	}
	// Calls saved before 1.0.19 have no Outgoing field: they are incoming.
	var old callLogEntry
	if err := json.Unmarshal([]byte(`{"At":"2026-12-14T18:05:00Z","Account":"441","Caller":"Granny","Outcome":"Answered"}`), &old); err != nil || old.Outgoing {
		t.Fatalf("old entry %+v, %v", old, err)
	}
	saved, _ := json.Marshal(callLogEntry{Caller: "Granny"})
	if strings.Contains(string(saved), "Outgoing") {
		t.Errorf("an incoming call saves %s", saved)
	}
}

func TestCallsKeepNumberNameAndLength(t *testing.T) {
	answered := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	if got := talkSeconds(answered, answered.Add(74600*time.Millisecond)); got != 75 {
		t.Fatalf("talkSeconds = %d, want 75", got)
	}
	if talkSeconds(time.Time{}, answered) != 0 || talkSeconds(answered, answered.Add(-time.Second)) != 0 {
		t.Fatal("a call that was never answered lasted 0 seconds")
	}
	if got := talkSeconds(time.Now().Add(-3*time.Second), time.Time{}); got != 3 {
		t.Fatalf("a call ending now lasted %d seconds, want 3", got)
	}
	if callerNumber(caller{Phone: "447700900100"}) != "+447700900100" || callerNumber(caller{}) != "" {
		t.Fatal("numbers get one +, unknown numbers stay empty")
	}
	callers := &allowedCallers{entries: map[string]caller{"442012345678@s.whatsapp.net": {Phone: "442012345678", Username: "Granny"}}}
	o := &outgoingCalls{callers: callers}
	got := make(chan callLogEntry, 1)
	o.record = func(entry callLogEntry) { got <- entry }
	o.logOutgoing(outgoingTarget{account: "441", number: "+447700900100"}, callAnswered, 12)
	entry := <-got
	if entry.Number != "+447700900100" || entry.Name != "" || entry.Seconds != 12 || entry.Caller != "+447700900100" || !entry.Outgoing {
		t.Fatalf("outgoing entry %+v", entry)
	}
	o.logOutgoing(outgoingTarget{account: "441", number: "+442012345678"}, callNoAnswer, 0)
	if entry := <-got; entry.Number != "+442012345678" || entry.Name != "Granny" || entry.Caller != "Granny" || entry.Seconds != 0 {
		t.Fatalf("named outgoing entry %+v", entry)
	}
}

func TestPort16NeverWrapsRound(t *testing.T) {
	for in, want := range map[int]uint16{5060: 5060, 1: 1, 65535: 65535, 0: 0, -1: 0, 65536: 0, 70000: 0} {
		if got := port16(in); got != want {
			t.Fatalf("port16(%d) = %d, want %d", in, got, want)
		}
	}
}
