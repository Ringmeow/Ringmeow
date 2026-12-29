package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var mailOK = alertSettings{To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10}

func TestMissedCallsAreUnansweredIncomingCallsOnly(t *testing.T) {
	s := mailOK
	for outcome, want := range map[string]bool{
		callNotAnswered: true, callHungUp: true, callNoPhone: true, callBusy: true, callVideo: true,
		callAnswered: false, callBlocked: false, callSilenced: false,
	} {
		if got := s.missedCall(callLogEntry{Outcome: outcome}); got != want {
			t.Errorf("%s: missed = %v, want %v", outcome, got, want)
		}
	}
	if s.missedCall(callLogEntry{Outcome: callNoAnswer, Outgoing: true}) || s.missedCall(callLogEntry{Outcome: callNotAnswered, Outgoing: true}) {
		t.Error("an outgoing call is never a missed call")
	}
	s.MissedSilenced = true
	if !s.missedCall(callLogEntry{Outcome: callSilenced}) {
		t.Error("with the box ticked, a call silenced by Do Not Disturb is missed")
	}
}

func TestCallNoticeQueuesOnlyTickedEmails(t *testing.T) {
	at := time.Date(2026, 12, 27, 14, 5, 0, 0, time.UTC)
	missed := callLogEntry{At: at, Caller: "Mum", Number: "+447700900123", Outcome: callNotAnswered}
	blocked := callLogEntry{At: at, Caller: "+447700900999", Number: "+447700900999", Outcome: callBlocked}
	answered := callLogEntry{At: at, Caller: "Mum", Outcome: callAnswered, Seconds: 30}
	cases := []struct {
		name     string
		settings alertSettings
		entry    callLogEntry
		subject  string
	}{
		{"missed", alertSettings{Missed: true}, missed, "Ringmeow: missed call from Mum"},
		{"missed not ticked", alertSettings{Blocked: true}, missed, ""},
		{"blocked", alertSettings{Blocked: true}, blocked, "Ringmeow: blocked call from +447700900999"},
		{"blocked not ticked", alertSettings{Missed: true}, blocked, ""},
		{"answered", alertSettings{Missed: true, Blocked: true}, answered, ""},
		{"no mail settings", alertSettings{Missed: true, Blocked: true, To: "", Host: ""}, missed, ""},
	}
	for _, c := range cases {
		m := &callMailer{queue: make(chan callMail, 1)}
		s := c.settings
		if c.name != "no mail settings" {
			s.To, s.From, s.Host, s.Port, s.Security = mailOK.To, mailOK.From, mailOK.Host, mailOK.Port, mailOK.Security
		}
		m.callNotice(s, c.entry, func() string { return "Home" }, time.UTC)
		select {
		case mail := <-m.queue:
			if mail.subject != c.subject {
				t.Errorf("%s: subject %q, want %q", c.name, mail.subject, c.subject)
			}
			if !strings.Contains(mail.text, "Line: Home") || !strings.Contains(mail.text, "Sunday 27 December at 14:05") {
				t.Errorf("%s: e-mail lacks the line or time:\n%s", c.name, mail.text)
			}
		default:
			if c.subject != "" {
				t.Errorf("%s: nothing queued", c.name)
			}
		}
	}
}

func TestMissedCallMailSaysWhoAndWhy(t *testing.T) {
	entry := callLogEntry{At: time.Date(2026, 12, 27, 9, 14, 0, 0, time.UTC), Caller: "Mum", Number: "+447700900123", Outcome: callHungUp}
	subject, text := missedCallMail(entry, "Home", time.UTC)
	for _, want := range []string{"Missed call from Mum (+447700900123)", "When: Sunday 27 December at 09:14", "Line: Home", "Why: The caller hung up before anyone answered."} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if subject != "Ringmeow: missed call from Mum" {
		t.Errorf("subject %q", subject)
	}
	// A caller without a name shows the number once.
	_, text = missedCallMail(callLogEntry{At: entry.At, Caller: "+447700900123", Number: "+447700900123", Outcome: callNoPhone}, "Home", time.UTC)
	if strings.Contains(text, "(+447700900123)") || !strings.Contains(text, "No home phone was online to ring.") {
		t.Errorf("unexpected e-mail:\n%s", text)
	}
}

func TestCallListMail(t *testing.T) {
	zone := time.FixedZone("test", 3600)
	day := time.Date(2026, 12, 26, 0, 0, 0, 0, zone)
	at := func(h, m int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute).UTC()
	}
	// Newest first, as Call history keeps them; the first and last are outside the day.
	calls := []callLogEntry{
		{At: day.AddDate(0, 0, 1).Add(time.Minute).UTC(), Caller: "Tomorrow", Outcome: callAnswered, Account: "a"},
		{At: at(20, 0), Caller: "Shop", Number: "+441234567890", Outcome: callNoAnswer, Outgoing: true, Account: "a"},
		{At: at(18, 30), Caller: "+447700900999", Number: "+447700900999", Outcome: callBlocked, Account: "a"},
		{At: at(12, 0), Caller: "Bob", Outcome: callAnswered, Seconds: 252, Account: "b"},
		{At: at(9, 14), Caller: "Mum", Number: "+447700900123", Outcome: callNotAnswered, Account: "a"},
		{At: day.Add(-time.Minute).UTC(), Caller: "Yesterday", Outcome: callAnswered, Account: "a"},
	}
	line := func(account string) string { return map[string]string{"a": "Home", "b": "Work"}[account] }
	subject, text, any := callListMail(mailOK, calls, day, day.AddDate(0, 0, 1), false, line, "")
	if !any || subject != "Ringmeow: 4 calls on Saturday 26 December, 1 missed" {
		t.Fatalf("subject %q, any %v", subject, any)
	}
	for _, want := range []string{
		"Calls on Saturday 26 December: 1 missed, 1 answered, 1 outgoing, 1 blocked\n",
		"\nMissed calls\n  09:14  Mum (+447700900123)  Home  Not answered\n",
		"  12:00  Incoming  Bob  Work  Answered, 4 min 12 s\n",
		"  20:00  Outgoing  Shop (+441234567890)  Home  No answer\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Tomorrow") || strings.Contains(text, "Yesterday") {
		t.Errorf("calls outside the day are listed:\n%s", text)
	}
	if strings.Index(text, "09:14  Incoming") > strings.Index(text, "12:00  Incoming") {
		t.Error("the list must be oldest first")
	}
	// Weekly: the day is shown with each time.
	_, text, _ = callListMail(mailOK, calls, day.AddDate(0, 0, -6), day.AddDate(0, 0, 1), true, line, "")
	if !strings.Contains(text, "Calls from Sunday 20 December to Saturday 26 December") || !strings.Contains(text, "Sat 26 Dec 09:14  Incoming") {
		t.Errorf("weekly list:\n%s", text)
	}
	// A day without calls.
	subject, text, any = callListMail(mailOK, calls, day.AddDate(0, 0, -3), day.AddDate(0, 0, -2), false, line, "")
	if any || subject != "Ringmeow: no calls on Wednesday 23 December" || !strings.Contains(text, "There were no calls on Wednesday 23 December.") {
		t.Errorf("empty list: %q %v\n%s", subject, any, text)
	}
	// A full Call history says earlier calls may be missing.
	full := make([]callLogEntry, maxRecentCalls)
	for i := range full {
		full[i] = callLogEntry{At: at(23, 0).Add(-time.Duration(i) * time.Second), Caller: "Many", Outcome: callAnswered}
	}
	if _, text, _ := callListMail(mailOK, full, day, day.AddDate(0, 0, 1), false, line, ""); !strings.Contains(text, "keeps the last 200 calls") {
		t.Error("a full Call history must say earlier calls are not listed")
	}
}

func TestTalkTime(t *testing.T) {
	for seconds, want := range map[int]string{45: "45 s", 60: "1 min 0 s", 252: "4 min 12 s", 3725: "1 h 2 min"} {
		if got := talkTime(seconds); got != want {
			t.Errorf("%d: %q, want %q", seconds, got, want)
		}
	}
}

func TestCallListDue(t *testing.T) {
	zone := time.FixedZone("test", 0)
	monday := time.Date(2026, 12, 28, 0, 0, 0, 0, zone)
	s := alertSettings{Daily: true, DailyAt: "07:30", Weekly: true, WeeklyOn: "Monday"}
	if _, _, due := callListDue(s, callListsSent{}, monday.Add(7*time.Hour+29*time.Minute), false); due {
		t.Error("due before its time")
	}
	from, to, due := callListDue(s, callListsSent{}, monday.Add(7*time.Hour+30*time.Minute), false)
	if !due || !from.Equal(monday.AddDate(0, 0, -1)) || !to.Equal(monday) {
		t.Errorf("daily: due %v from %v to %v", due, from, to)
	}
	if _, _, due := callListDue(s, callListsSent{}, monday.Add(7*time.Hour+30*time.Minute), true); due {
		t.Error("the weekly list was due before its time (08:00)")
	}
	if _, _, due := callListDue(s, callListsSent{Daily: "2026-12-28"}, monday.Add(7*time.Hour+30*time.Minute), false); due {
		t.Error("the daily list was due twice in a day")
	}
	from, _, due = callListDue(s, callListsSent{}, monday.Add(8*time.Hour), true)
	if !due || !from.Equal(monday.AddDate(0, 0, -7)) {
		t.Errorf("weekly: due %v from %v", due, from)
	}
	if _, _, due := callListDue(s, callListsSent{}, monday.AddDate(0, 0, 1).Add(9*time.Hour), true); due {
		t.Error("the weekly list is due on another day")
	}
}

// On the days the clocks change, a list is due at the time on the clock.
func TestCallListDueWhenClocksChange(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []time.Time{
		time.Date(2026, 3, 29, 0, 0, 0, 0, london),  // clocks go forward at 01:00
		time.Date(2026, 10, 25, 0, 0, 0, 0, london), // clocks go back at 02:00
	} {
		for _, at := range []string{"08:00", "23:30", "00:00"} {
			s := alertSettings{Daily: true, DailyAt: at}
			var hour, minute int
			fmt.Sscanf(at, "%d:%d", &hour, &minute)
			on := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, london)
			if _, _, due := callListDue(s, callListsSent{}, on.Add(-time.Minute), false); due && at != "00:00" {
				t.Errorf("%s %s: due a minute early", day.Format(time.DateOnly), at)
			}
			if at == "00:00" { // calls that ended just before get a minute to arrive
				if _, _, due := callListDue(s, callListsSent{}, on.Add(59*time.Second), false); due {
					t.Errorf("%s: sent before the last calls are in", day.Format(time.DateOnly))
				}
				on = on.Add(time.Minute)
			}
			from, to, due := callListDue(s, callListsSent{}, on, false)
			if !due || to.Format(time.DateOnly) != day.Format(time.DateOnly) || from.Format(time.DateOnly) != day.AddDate(0, 0, -1).Format(time.DateOnly) {
				t.Errorf("%s %s: due %v from %v to %v", day.Format(time.DateOnly), at, due, from, to)
			}
		}
		// 01:30 does not exist when the clocks go forward: it is due once the clock passes it.
		s := alertSettings{Daily: true, DailyAt: "01:30"}
		if day.Month() == time.March {
			if _, _, due := callListDue(s, callListsSent{}, time.Date(2026, 3, 29, 0, 59, 0, 0, london), false); due {
				t.Error("01:30 due at 00:59")
			}
			if _, _, due := callListDue(s, callListsSent{}, time.Date(2026, 3, 29, 2, 0, 0, 0, london), false); !due {
				t.Error("01:30 not due once the clock jumped to 02:00")
			}
		}
	}
}

// A daily list that fails does not stop the weekly list due at the same time.
func TestDailyFailureDoesNotHoldUpWeekly(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for call list test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for call list test")
	if err != nil {
		t.Fatal(err)
	}
	s := mailOK
	s.Daily, s.DailyAt, s.Weekly, s.WeeklyOn, s.WeeklyAt, s.QuietDays = true, "23:50", true, "Monday", "23:50", true
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var subjects []string
	send := func(_ context.Context, _ alertSettings, subject, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(subject, " from ") { // the daily list
			return errors.New("mail server away")
		}
		subjects = append(subjects, subject)
		return nil
	}
	at := time.Date(2026, 12, 28, 23, 50, 0, 0, time.Local)
	tick := make(chan time.Time)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go sendCallLists(ctx, p, func(passwordValues, string) string { return "Home" }, nil, send, func() time.Time { return at }, tick)
	tick <- at
	tick <- at
	mu.Lock()
	defer mu.Unlock()
	if len(subjects) != 1 || p.snapshot().CallListsSent.Weekly != "2026-12-28" || p.snapshot().CallListsSent.Daily != "" {
		t.Fatalf("weekly not sent while daily failed: %v %+v", subjects, p.snapshot().CallListsSent)
	}
}

func TestCallListSettingsValidation(t *testing.T) {
	s := mailOK
	s.Daily, s.DailyAt, s.Weekly, s.WeeklyOn, s.WeeklyAt = true, "08:00", true, "Monday", "21:45"
	got, err := s.validate()
	if err != nil || got.DailyAt != "" || got.WeeklyOn != "" || got.WeeklyAt != "21:45" {
		t.Fatalf("defaults should be stored empty: %+v %v", got, err)
	}
	for _, bad := range []alertSettings{{DailyAt: "8:00"}, {DailyAt: "24:00"}, {WeeklyAt: "12:60"}, {WeeklyOn: "Funday"}} {
		bad.Minutes = 10
		if _, err := bad.validate(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := (alertSettings{Minutes: 10, Missed: true}).validate(); err == nil || !strings.Contains(err.Error(), "e-mail settings") {
		t.Errorf("call e-mails without e-mail settings: %v", err)
	}
	// Without e-mail, chosen times are kept for later.
	got, err = alertSettings{Minutes: 10, DailyAt: "06:00", QuietDays: true}.validate()
	if err != nil || got.DailyAt != "06:00" || !got.QuietDays {
		t.Errorf("times not kept: %+v %v", got, err)
	}
	// E-mail settings without disconnect e-mails can still be used for call e-mails.
	s = mailOK
	s.Missed = true
	if got, err := s.validate(); err != nil || got.ready() || !got.mailReady() {
		t.Errorf("call e-mails alone: %+v %v", got, err)
	}
}

func TestCallMailerNeverWaitsAndRetries(t *testing.T) {
	m := &callMailer{queue: make(chan callMail, 1)}
	m.add(callMail{subject: "one"})
	done := make(chan struct{})
	go func() { m.add(callMail{subject: "two"}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("add waited for a full queue")
	}
	if got := <-m.queue; got.subject != "one" {
		t.Fatal("the first e-mail was replaced")
	}

	var mu sync.Mutex
	tries := 0
	sent := make(chan struct{})
	m = &callMailer{queue: make(chan callMail, 1), retryWaits: []time.Duration{time.Millisecond, time.Millisecond}, send: func(context.Context, alertSettings, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		tries++
		if tries < 3 {
			return errors.New("try again")
		}
		close(sent)
		return nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go m.run(ctx)
	ticked := mailOK
	ticked.Missed = true
	m.add(callMail{settings: ticked, entry: callLogEntry{Outcome: callNotAnswered}, subject: "missed"})
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the e-mail was not tried again")
	}
}

func TestSendCallListsOncePerDay(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for call list test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for call list test")
	if err != nil {
		t.Fatal(err)
	}
	s := mailOK
	s.Daily, s.DailyAt = true, "08:00"
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	if err := p.noteCall(t.Context(), callLogEntry{At: time.Date(2026, 12, 26, 9, 0, 0, 0, time.Local), Caller: "Mum", Outcome: callNotAnswered}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	now := time.Date(2026, 12, 27, 7, 59, 0, 0, time.Local)
	var subjects []string
	fail := false
	send := func(_ context.Context, _ alertSettings, subject, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return errors.New("mail server away")
		}
		subjects = append(subjects, subject)
		return nil
	}
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(t time.Time, failing bool) { mu.Lock(); now, fail = t, failing; mu.Unlock() }
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(subjects) }
	tick := make(chan time.Time)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go sendCallLists(ctx, p, func(passwordValues, string) string { return "Home" }, nil, send, clock, tick)
	step := func(at time.Time, failing bool) {
		set(at, failing)
		tick <- at
		tick <- at // the second tick returns once the first round has finished
	}
	step(now, false)
	if count() != 0 {
		t.Fatal("sent before its time")
	}
	step(time.Date(2026, 12, 27, 8, 0, 0, 0, time.Local), true)
	if count() != 0 {
		t.Fatal("a failed send was counted")
	}
	step(time.Date(2026, 12, 27, 8, 10, 0, 0, time.Local), false)
	if count() != 0 {
		t.Fatal("tried again sooner than 15 minutes")
	}
	step(time.Date(2026, 12, 27, 8, 16, 0, 0, time.Local), false)
	if count() != 1 || subjects[0] != "Ringmeow: 1 call on Saturday 26 December, 1 missed" {
		t.Fatalf("sent %v", subjects)
	}
	step(time.Date(2026, 12, 27, 12, 0, 0, 0, time.Local), false)
	if count() != 1 || p.snapshot().CallListsSent.Daily != "2026-12-27" {
		t.Fatal("the daily list was sent twice, or not noted")
	}
	// A day without calls sends nothing unless asked, but counts as done.
	step(time.Date(2026, 12, 29, 9, 0, 0, 0, time.Local), false)
	if count() != 1 || p.snapshot().CallListsSent.Daily != "2026-12-29" {
		t.Fatal("a quiet day sent a list or was not noted")
	}
	s.QuietDays = true
	if err := p.saveAlerts(t.Context(), s, admin); err != nil {
		t.Fatal(err)
	}
	step(time.Date(2026, 12, 30, 9, 0, 0, 0, time.Local), false)
	if count() != 2 || subjects[1] != "Ringmeow: no calls on Tuesday 29 December" {
		t.Fatalf("quiet days: %v", subjects)
	}
}
