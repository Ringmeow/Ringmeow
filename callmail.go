package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Call history e-mails (Alerts): one for each missed call, and a daily and a
// weekly list of calls. They use the e-mail settings in Alerts and are sent
// in the background: nothing here runs on a call's path or makes it wait.

// callListTime is a time of day for the lists, "HH:MM" in local time.
var callListTime = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

const defaultCallListTime = "08:00"

// callListDays are the days the weekly list can be sent on, Monday first.
var callListDays = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

const defaultCallListDay = "Monday"

// callListsSent remembers, for each list, the local date it was last sent on
// (as 2006-01-02), so a restart never sends the same list twice.
type callListsSent struct {
	Daily  string `json:",omitempty"`
	Weekly string `json:",omitempty"`
}

func (s alertSettings) dailyAt() string {
	if s.DailyAt == "" {
		return defaultCallListTime
	}
	return s.DailyAt
}

func (s alertSettings) weeklyAt() string {
	if s.WeeklyAt == "" {
		return defaultCallListTime
	}
	return s.WeeklyAt
}

func (s alertSettings) weeklyOn() string {
	if s.WeeklyOn == "" {
		return defaultCallListDay
	}
	return s.WeeklyOn
}

// callMails reports whether any call history e-mail is switched on.
func (s alertSettings) callMails() bool {
	return s.Missed || s.Blocked || s.Daily || s.Weekly || s.PhoneOffline || s.Updates || s.BackupMail
}

// missedCall reports whether a call counts as missed: an incoming call that
// nobody answered and that was not blocked. A call silenced by Do Not
// Disturb counts only when that box is ticked.
func (s alertSettings) missedCall(entry callLogEntry) bool {
	if entry.Outgoing {
		return false
	}
	switch entry.Outcome {
	case callNotAnswered, callHungUp, callNoPhone, callBusy, callVideo, callVoicemail:
		return true
	case callSilenced:
		return s.MissedSilenced
	}
	return false
}

// missedReason says in words why a call was missed.
func missedReason(outcome string) string {
	switch outcome {
	case callHungUp:
		return "The caller hung up before anyone answered."
	case callNoPhone:
		return "No home phone was online to ring."
	case callBusy:
		return "The line was busy with another call."
	case callVideo:
		return "It was a video call, which Ringmeow cannot take yet."
	case callSilenced:
		return "Do Not Disturb silenced it."
	case callVoicemail:
		return "Voicemail answered, and the caller left a message."
	}
	return "Nobody answered."
}

// callWho is the caller as e-mails show it: the name with the number, or
// the number alone.
func callWho(entry callLogEntry) string {
	if entry.Number != "" && entry.Caller != entry.Number {
		return entry.Caller + " (" + entry.Number + ")"
	}
	return entry.Caller
}

// talkTime is how long an answered call lasted, in words.
func talkTime(seconds int) string {
	d := time.Duration(seconds) * time.Second
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d/time.Hour), int(d%time.Hour/time.Minute))
	case d >= time.Minute:
		return fmt.Sprintf("%d min %d s", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%d s", seconds)
}

func blockedCallMail(entry callLogEntry, line string, zone *time.Location) (subject, text string) {
	at := entry.At.In(zone)
	subject = "Ringmeow: blocked call from " + entry.Caller
	var b strings.Builder
	fmt.Fprintf(&b, "Blocked call from %s\n\n", callWho(entry))
	fmt.Fprintf(&b, "When: %s\n", at.Format("Monday 2 January at 15:04"))
	fmt.Fprintf(&b, "Line: %s\n\n", line)
	b.WriteString("Ringmeow blocked the call, so your phones did not ring. Change who can ring your phones under Call forwarding in the Ringmeow Dashboard.\n\n")
	b.WriteString("You get this e-mail because blocked-call e-mails are ticked under Alerts in the Ringmeow Dashboard.\n")
	return subject, b.String()
}

func missedCallMail(entry callLogEntry, line string, zone *time.Location) (subject, text string) {
	at := entry.At.In(zone)
	subject = "Ringmeow: missed call from " + entry.Caller
	var b strings.Builder
	fmt.Fprintf(&b, "Missed call from %s\n\n", callWho(entry))
	fmt.Fprintf(&b, "When: %s\n", at.Format("Monday 2 January at 15:04"))
	fmt.Fprintf(&b, "Line: %s\n", line)
	fmt.Fprintf(&b, "Why: %s\n\n", missedReason(entry.Outcome))
	b.WriteString("Every call is in Call history in the Ringmeow Dashboard.\n\n")
	b.WriteString("You get this e-mail because missed-call e-mails are ticked under Alerts in the Ringmeow Dashboard.\n")
	return subject, b.String()
}

// callListMail is the daily or weekly list of the calls from `from` up to
// (not including) `to`. calls is Call history, newest first; lines names
// each line. full says Call history was full, so calls before its oldest
// one may be missing.
func callListMail(s alertSettings, calls []callLogEntry, from, to time.Time, weekly bool, line func(string) string, health string) (subject, text string, any bool) {
	var listed []callLogEntry
	for _, call := range calls {
		if !call.At.Before(from) && call.At.Before(to) {
			listed = append(listed, call)
		}
	}
	// Oldest first, as a list for a day reads best.
	slices.Reverse(listed)
	var missed, answered, outgoing, blocked int
	for _, call := range listed {
		switch {
		case call.Outgoing:
			outgoing++
		case s.missedCall(call):
			missed++
		case call.Outcome == callAnswered:
			answered++
		case call.Outcome == callBlocked:
			blocked++
		}
	}
	last := to.Add(-time.Nanosecond)
	period := "on " + from.Format("Monday 2 January")
	if weekly {
		period = "from " + from.Format("Monday 2 January") + " to " + last.Format("Monday 2 January")
	}
	if len(listed) == 0 {
		subject = "Ringmeow: no calls " + period
		text = "There were no calls " + period + ".\n" + health + "\nYou get this e-mail because the " + listName(weekly) + " is ticked under Alerts in the Ringmeow Dashboard.\n"
		return subject, text, false
	}
	plural := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	subject = fmt.Sprintf("Ringmeow: %s %s", plural(len(listed), "call"), period)
	if missed > 0 {
		subject += fmt.Sprintf(", %d missed", missed)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Calls %s: %d missed, %d answered, %d outgoing, %d blocked", period, missed, answered, outgoing, blocked)
	if other := len(listed) - missed - answered - outgoing - blocked; other > 0 {
		fmt.Fprintf(&b, ", %d other", other)
	}
	b.WriteString("\n")
	stamp := "15:04"
	if weekly {
		stamp = "Mon 2 Jan 15:04"
	}
	row := func(call callLogEntry, direction bool) string {
		parts := []string{call.At.In(from.Location()).Format(stamp)}
		if direction {
			if call.Outgoing {
				parts = append(parts, "Outgoing")
			} else {
				parts = append(parts, "Incoming")
			}
		}
		outcome := call.Outcome
		if call.Seconds > 0 {
			outcome += ", " + talkTime(call.Seconds)
		}
		parts = append(parts, callWho(call), line(call.Account), outcome)
		return "  " + strings.Join(parts, "  ") + "\n"
	}
	if missed > 0 {
		b.WriteString("\nMissed calls\n")
		for _, call := range listed {
			if s.missedCall(call) {
				b.WriteString(row(call, false))
			}
		}
	}
	b.WriteString("\nAll calls\n")
	for _, call := range listed {
		b.WriteString(row(call, true))
	}
	if len(calls) >= maxRecentCalls && calls[len(calls)-1].At.After(from) {
		fmt.Fprintf(&b, "\nCall history keeps the last %d calls, so earlier calls in this period are not listed.\n", maxRecentCalls)
	}
	b.WriteString(health)
	b.WriteString("\nYou get this e-mail because the " + listName(weekly) + " is ticked under Alerts in the Ringmeow Dashboard.\n")
	return subject, b.String(), true
}

func listName(weekly bool) string {
	if weekly {
		return "weekly call list"
	}
	return "daily call list"
}

// callMail is one e-mail waiting to be sent, with the settings saved when
// it was made.
type callMail struct {
	settings      alertSettings
	entry         callLogEntry // the call, to check its box again before each try
	blocked       bool         // a blocked-call e-mail, not a missed-call one
	subject, text string
}

// callMailer sends missed-call and blocked-call e-mails one after another.
// add never waits, not even to log: when too many are waiting, the new one
// is dropped and counted, and the worker logs that.
type callMailer struct {
	queue   chan callMail
	dropped atomic.Uint64
	send    func(context.Context, alertSettings, string, string) error
	// current, when set, gives the alert settings saved now. Before each
	// try the e-mail is sent with them, and only while its box is still
	// ticked, so unticking it or changing the address stops e-mails
	// already waiting from going to the old one.
	current func() alertSettings
	// retryWaits are the pauses before each new try of an e-mail that
	// could not be sent. Tests shorten them.
	retryWaits []time.Duration
}

func newCallMailer() *callMailer {
	return &callMailer{queue: make(chan callMail, 20), send: sendAlertEmail, retryWaits: []time.Duration{time.Minute, 5 * time.Minute}}
}

func (m *callMailer) add(mail callMail) {
	select {
	case m.queue <- mail:
	default:
		m.dropped.Add(1)
	}
}

// reportDropped logs how many e-mails were dropped since it last ran.
func (m *callMailer) reportDropped() {
	switch n := m.dropped.Swap(0); {
	case n == 1:
		log.Print("Too many call e-mails were waiting to be sent, so one was not sent.")
	case n > 1:
		log.Printf("Too many call e-mails were waiting to be sent, so %d were not sent.", n)
	}
}

// try sends mail once, with the settings saved now. It reports false
// without sending when its box is no longer ticked.
func (m *callMailer) try(ctx context.Context, mail callMail) (bool, error) {
	settings := mail.settings
	if m.current != nil {
		settings = m.current()
	}
	if !settings.mailReady() || (mail.blocked && !settings.Blocked) || (!mail.blocked && !(settings.Missed && settings.missedCall(mail.entry))) {
		return false, nil
	}
	return true, m.send(ctx, settings, mail.subject, mail.text)
}

func (m *callMailer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case mail := <-m.queue:
			m.reportDropped()
			wanted, err := m.try(ctx, mail)
			for _, wait := range m.retryWaits {
				if !wanted || err == nil || ctx.Err() != nil {
					break
				}
				select {
				case <-ctx.Done():
				case <-time.After(wait):
					wanted, err = m.try(ctx, mail)
				}
			}
			if wanted && err != nil && ctx.Err() == nil {
				log.Print("A call e-mail could not be sent: ", err)
			}
			m.reportDropped()
		}
	}
}

// callNotice queues the e-mail for a call just added to Call history: a
// missed call when Missed calls is ticked, a blocked call when Blocked
// callers is. It never waits, and line (which must not wait either) is
// asked only when an e-mail is queued.
func (m *callMailer) callNotice(settings alertSettings, entry callLogEntry, line func() string, zone *time.Location) {
	if !settings.mailReady() || entry.Outgoing {
		return
	}
	var subject, text string
	blocked := false
	switch {
	case settings.Missed && settings.missedCall(entry):
		subject, text = missedCallMail(entry, line(), zone)
	case settings.Blocked && entry.Outcome == callBlocked:
		subject, text = blockedCallMail(entry, line(), zone)
		blocked = true
	default:
		return
	}
	m.add(callMail{settings: settings, entry: entry, blocked: blocked, subject: subject, text: text})
}

// callListDue says whether the daily (weekly false) or weekly list is due at
// now: the daily list once a day from its time, the weekly list on its day
// from its time. The time is compared with the clock on the wall, so the
// days the clocks change send at the time shown (or, for a time the clocks
// skip, as soon as the clock has passed it). from and to are the local
// midnights the list covers.
func callListDue(s alertSettings, sent callListsSent, now time.Time, weekly bool) (from, to time.Time, due bool) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	date := today.Format(time.DateOnly)
	if now.Sub(today) < time.Minute {
		// A call that ended just before midnight can still be on its way into
		// Call history: its voicemail message is saved first.
		return time.Time{}, time.Time{}, false
	}
	reached := func(at string) bool {
		var hour, minute int
		if _, err := fmt.Sscanf(at, "%d:%d", &hour, &minute); err != nil {
			return false
		}
		return now.Hour()*60+now.Minute() >= hour*60+minute
	}
	if !weekly && s.Daily && sent.Daily != date && reached(s.dailyAt()) {
		return today.AddDate(0, 0, -1), today, true
	}
	if weekly && s.Weekly && sent.Weekly != date && now.Weekday().String() == s.weeklyOn() && reached(s.weeklyAt()) {
		return today.AddDate(0, 0, -7), today, true
	}
	return time.Time{}, time.Time{}, false
}

// noteCallListSent records the date a list was sent on.
func (p *adminPasswords) noteCallListSent(ctx context.Context, weekly bool, date string) error {
	return p.update(ctx, func(v *passwordValues) {
		if weekly {
			v.CallListsSent.Weekly = date
		} else {
			v.CallListsSent.Daily = date
		}
	})
}

// sendCallLists checks every minute whether a list is due and sends it. The
// daily and weekly lists are checked separately: a list that cannot be sent
// is tried again every 15 minutes the same day, without holding up the other.
// A list that was sent but could not be noted as sent is not sent again:
// only noting it is tried again.
func sendCallLists(ctx context.Context, passwords *adminPasswords, line func(passwordValues, string) string, health func() string, send func(context.Context, alertSettings, string, string) error, now func() time.Time, tick <-chan time.Time) {
	failed := map[bool]time.Time{}
	sentOn := map[bool]string{} // the date of a list sent but not yet noted
	for {
		for _, weekly := range []bool{false, true} {
			settings := passwords.snapshot()
			alerts := settings.Alerts
			current := now()
			from, to, due := callListDue(alerts, settings.CallListsSent, current, weekly)
			if !due || !alerts.mailReady() || current.Sub(failed[weekly]) < 15*time.Minute {
				continue
			}
			date := to.Format(time.DateOnly)
			if sentOn[weekly] != date {
				report := ""
				if weekly && health != nil {
					report = health()
				}
				subject, text, any := callListMail(alerts, settings.RecentCalls, from, to, weekly, func(account string) string { return line(settings, account) }, report)
				if any || alerts.QuietDays {
					if err := send(ctx, alerts, subject, text); err != nil {
						failed[weekly] = current
						log.Printf("The %s could not be sent: %v", listName(weekly), err)
						continue
					}
				}
				sentOn[weekly] = date
			}
			if err := passwords.noteCallListSent(ctx, weekly, date); err != nil {
				log.Printf("The %s was sent, but could not be noted as sent.", listName(weekly))
				failed[weekly] = current
				continue
			}
			delete(sentOn, weekly)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}
