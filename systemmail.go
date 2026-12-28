package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Ringmeow e-mails under Alerts: a phone that stops logging in, an update
// that was installed, and the health check at the end of the weekly list.
// They use the same e-mail settings as every other e-mail.

// phoneOfflineDelay is how long a phone must stay logged out before the
// e-mail, so a phone or router that restarts sends nothing.
const phoneOfflineDelay = 10 * time.Minute

// phoneLabel names a phone the way the Phones page does.
func phoneLabel(device sipDeviceStatus) string {
	if device.Name != "" {
		return device.Name + " (" + device.IP + ")"
	}
	return device.IP
}

func phoneNumbers(device sipDeviceStatus) string {
	users := make([]string, 0, len(device.Extensions))
	for _, extension := range device.Extensions {
		users = append(users, extension.User)
	}
	return strings.Join(users, ", ")
}

func phoneOfflineMail(device sipDeviceStatus, since time.Time, zone *time.Location) (subject, text string) {
	label := phoneLabel(device)
	subject = "Ringmeow: " + label + " is offline"
	var b strings.Builder
	fmt.Fprintf(&b, "%s has not been logged in to Ringmeow since %s, so WhatsApp calls cannot ring it.\n\n", label, since.In(zone).Format("15:04 on Monday 2 January"))
	if numbers := phoneNumbers(device); numbers != "" {
		fmt.Fprintf(&b, "SIP username: %s\n\n", numbers)
	}
	b.WriteString("Ringmeow sees whatever logs in to it: a SIP phone, or a phone system such as a FRITZ!Box or a PBX. For a phone system this means the box itself has stopped logging in, not one handset behind it. Check that it is switched on and connected to your network.\n\n")
	b.WriteString("You will get another e-mail when it is back.\n\n")
	b.WriteString("You get this e-mail because phone e-mails are ticked under Alerts in the Ringmeow Dashboard.\n")
	return subject, b.String()
}

func phoneBackMail(device sipDeviceStatus, since, now time.Time, zone *time.Location) (subject, text string) {
	label := phoneLabel(device)
	subject = "Ringmeow: " + label + " is back online"
	text = fmt.Sprintf("%s logged in to Ringmeow again at %s, after being offline since %s. WhatsApp calls can ring it again.\n\nYou get this e-mail because phone e-mails are ticked under Alerts in the Ringmeow Dashboard.\n",
		label, now.In(zone).Format("15:04 on Monday 2 January"), since.In(zone).Format("15:04 on Monday 2 January"))
	return subject, text
}

// phoneWatch remembers each phone's state between checks. A phone counts
// only after it has been seen online, so phones that never logged in since
// Ringmeow started send nothing.
type phoneWatch struct {
	mu    sync.Mutex
	state map[string]*phoneState
	send  func(context.Context, alertSettings, string, string) error
	zone  *time.Location
}

type phoneState struct {
	seenOnline   bool
	offlineSince time.Time
	emailed      bool // the "offline" e-mail was sent
	gaveUp       bool // it failed alertMailTries times
	failures     int
	backFailures int       // tries of the "back online" e-mail that failed
	backSince    time.Time // when the phone was first seen back while that e-mail is due
	offlineUsers []string  // the logins that were offline when the "offline" e-mail went
	// seenUsers are the logins seen online at this address that are still
	// set up. Only they make an outage, and only they must be back for the
	// "back online" e-mail: a login that never registered is not missing.
	seenUsers map[string]bool
}

// restartOutage starts a new time offline at now when the phone came back
// and went again before its "back online" e-mail could be sent. The logins
// it watches stay the same.
func (st *phoneState) restartOutage(now time.Time) {
	if !st.backSince.IsZero() {
		*st = phoneState{seenOnline: true, emailed: true, offlineSince: now, offlineUsers: st.offlineUsers, seenUsers: st.seenUsers}
	}
}

// loggedIn reports whether every login in users is registered on device.
func loggedIn(device sipDeviceStatus, users []string) bool {
	for _, user := range users {
		found := false
		for _, ext := range device.Extensions {
			if ext.User == user && ext.State == "Registered" {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// offlineLogins lists the logins on device waiting to register that were
// seen online before; all of the waiting ones if none of them was.
func offlineLogins(device sipDeviceStatus, seen map[string]bool) []string {
	var users, waiting []string
	for _, ext := range device.Extensions {
		if ext.State == "Waiting for registration" {
			waiting = append(waiting, ext.User)
			if seen[ext.User] {
				users = append(users, ext.User)
			}
		}
	}
	if len(users) == 0 {
		return waiting
	}
	return users
}

// follow keeps st in step with the logins set up on device: it notes the
// ones online now, forgets the ones no longer set up, and drops an outage
// whose logins were all replaced or removed (nothing is sent about it; the
// replacement is watched once it registers).
func (st *phoneState) follow(device sipDeviceStatus) {
	setUp := map[string]bool{}
	for _, ext := range device.Extensions {
		setUp[ext.User] = true
		if ext.State == "Registered" {
			if st.seenUsers == nil {
				st.seenUsers = map[string]bool{}
			}
			st.seenUsers[ext.User] = true
		}
	}
	gone := false
	for user := range st.seenUsers {
		if !setUp[user] {
			delete(st.seenUsers, user)
			gone = true
		}
	}
	if gone && len(st.seenUsers) == 0 && device.State != "Registered" {
		// None of the logins seen online is set up any more: an outage
		// on the way (before its e-mail, too) is over; a replacement is
		// watched once it logs in.
		*st = phoneState{}
		return
	}
	if len(st.offlineUsers) == 0 {
		return
	}
	var kept []string
	for _, user := range st.offlineUsers {
		if setUp[user] {
			kept = append(kept, user)
		}
	}
	if len(kept) > 0 {
		st.offlineUsers = kept
		return
	}
	*st = phoneState{seenOnline: device.State == "Registered", seenUsers: st.seenUsers}
}

// check sends the phone e-mails due now. It returns what it did, for tests.
func (w *phoneWatch) check(ctx context.Context, settings alertSettings, devices []sipDeviceStatus, now time.Time) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == nil {
		w.state = map[string]*phoneState{}
	}
	zone := w.zone
	if zone == nil {
		zone = time.Local
	}
	mail := settings.PhoneOffline && settings.mailReady()
	var did []string
	listed := map[string]bool{}
	for _, device := range devices {
		listed[device.IP] = true
		st := w.state[device.IP]
		if st == nil {
			st = &phoneState{}
			w.state[device.IP] = st
		}
		st.follow(device)
		switch device.State {
		case "Registered":
			if st.emailed && !loggedIn(device, st.offlineUsers) {
				// Another phone at this address logged in; the one the
				// e-mail was about is offline (again, if it had come back).
				st.restartOutage(now)
				continue
			}
			if st.emailed && mail {
				if st.backSince.IsZero() {
					st.backSince = now
				}
				subject, text := phoneBackMail(device, st.offlineSince, st.backSince, zone)
				if err := w.send(ctx, settings, subject, text); err != nil {
					log.Print("A phone e-mail could not be sent: ", err)
					// Kept, so the next checks try again, up to
					// alertMailTries times in all.
					st.backFailures++
					if st.backFailures < alertMailTries {
						continue
					}
				} else {
					did = append(did, "back "+device.IP)
				}
			}
			*st = phoneState{seenOnline: true, seenUsers: st.seenUsers}
		case "Waiting for registration":
			if !st.seenOnline {
				continue
			}
			st.restartOutage(now)
			if st.offlineSince.IsZero() {
				st.offlineSince = now
			}
			if !mail || st.emailed || st.gaveUp || now.Sub(st.offlineSince) < phoneOfflineDelay {
				continue
			}
			subject, text := phoneOfflineMail(device, st.offlineSince, zone)
			if err := w.send(ctx, settings, subject, text); err != nil {
				st.failures++
				st.gaveUp = st.failures >= alertMailTries
				log.Print("A phone e-mail could not be sent: ", err)
				continue
			}
			st.emailed = true
			st.offlineUsers = offlineLogins(device, st.seenUsers)
			did = append(did, "offline "+device.IP)
		default:
			// No number or turned off: nothing to watch.
			delete(w.state, device.IP)
		}
	}
	for ip := range w.state {
		if !listed[ip] {
			delete(w.state, ip)
		}
	}
	return did
}

// watchPhones checks the phones every minute until ctx ends.
func watchPhones(ctx context.Context, passwords *adminPasswords, shared *registrar) {
	watch := &phoneWatch{send: sendAlertEmail}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			settings := passwords.snapshot()
			phones := passwords.sipDeviceStatuses(shared)
			if settings.Voicemail.On && !passwords.phoneSetUp(shared) {
				phones = nil
			}
			watch.check(ctx, settings.Alerts, phones, now)
		}
	}
}

// updateMail is the e-mail after Ringmeow installed an update.
func updateMail(previous, current string) (subject, text string) {
	subject = "Ringmeow: updated to version " + current
	text = fmt.Sprintf("Ringmeow updated itself from version %s to %s.\n\nWhat's new:\n\n%s\n\nYou get this e-mail because update e-mails are ticked under Alerts in the Ringmeow Dashboard.\n",
		previous, current, whatsNewSince(previous, current))
	return subject, text
}

func (p *adminPasswords) noteUpdateMailVersion(ctx context.Context, version string) error {
	return p.update(ctx, func(v *passwordValues) { v.UpdateMailVersion = version })
}

// updateMailSettle is how long Ringmeow runs before the update e-mail.
// The updater checks the Dashboard answers for up to about 90 seconds after
// an update and puts the previous version back if not, which stops this
// one, so no e-mail claims an update that was undone.
const updateMailSettle = 5 * time.Minute

// sendUpdateMail runs once at start. After an update, and with update
// e-mails ticked, it waits settle and then sends what's new, trying again
// after each wait. The version is noted once sent, or straight away when
// nothing is to be sent, so each update sends one e-mail and ticking the
// box later sends none for an older update.
func sendUpdateMail(ctx context.Context, passwords *adminPasswords, version string, send func(context.Context, alertSettings, string, string) error, settle time.Duration, waits []time.Duration) {
	settings := passwords.snapshot()
	previous := settings.UpdateMailVersion
	if previous == version {
		return
	}
	alerts := settings.Alerts
	if previous == "" || !alerts.Updates || !alerts.mailReady() {
		if err := passwords.noteUpdateMailVersion(ctx, version); err != nil {
			log.Print("Could not note the installed version for update e-mails: ", err)
		}
		return
	}
	subject, text := updateMail(previous, version)
	select {
	case <-ctx.Done():
		return
	case <-time.After(settle):
	}
	for try := 0; ; try++ {
		// Each try uses the settings saved now, and stops if update
		// e-mails were unticked meanwhile.
		alerts = passwords.snapshot().Alerts
		if !alerts.Updates || !alerts.mailReady() {
			noteUpdateMailSent(ctx, passwords, version, waits)
			return
		}
		err := send(ctx, alerts, subject, text)
		if err == nil {
			noteUpdateMailSent(ctx, passwords, version, waits)
			return
		}
		log.Print("The update e-mail could not be sent: ", err)
		if try >= len(waits) {
			return // tried again at the next start
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(waits[try]):
		}
	}
}

// noteUpdateMailSent notes version as done with, trying again after each
// wait if that fails, so an update e-mail that was sent is not sent again
// at the next start. It never sends anything itself.
func noteUpdateMailSent(ctx context.Context, passwords *adminPasswords, version string, waits []time.Duration) {
	for try := 0; ; try++ {
		err := passwords.noteUpdateMailVersion(ctx, version)
		if err == nil {
			return
		}
		if try >= len(waits) {
			log.Print("The update e-mail was sent, but could not be noted as sent: ", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(waits[try]):
		}
	}
}

// healthAccount is one WhatsApp account for the health check.
type healthAccount struct {
	Label, WhatsApp string
}

// healthReport is the end of the weekly list: are the phones and WhatsApp
// accounts online, and is there room left on the disk.
func healthReport(version string, phones []sipDeviceStatus, accounts []healthAccount, free, total uint64) string {
	var b strings.Builder
	b.WriteString("\nRingmeow health\n")
	fmt.Fprintf(&b, "  Version: %s\n", version)
	if len(phones) == 0 {
		b.WriteString("  Phones: none set up\n")
	}
	sorted := append([]sipDeviceStatus(nil), phones...)
	sort.SliceStable(sorted, func(i, j int) bool { return phoneLabel(sorted[i]) < phoneLabel(sorted[j]) })
	for _, phone := range sorted {
		fmt.Fprintf(&b, "  Phone %s: %s\n", phoneLabel(phone), healthWord(badgeText(phone.State)))
	}
	if len(accounts) == 0 {
		b.WriteString("  WhatsApp: no account linked\n")
	}
	for _, account := range accounts {
		fmt.Fprintf(&b, "  WhatsApp %s: %s\n", account.Label, healthWord(account.WhatsApp))
	}
	if total > 0 {
		low := ""
		if free*10 < total {
			low = ". Running low: free some space soon"
		}
		fmt.Fprintf(&b, "  Storage: %s free of %s%s\n", bytesText(free), bytesText(total), low)
	}
	return b.String()
}

func healthWord(state string) string {
	switch state {
	case "Online", "Connected":
		return strings.ToLower(state)
	case "Offline", "Disconnected":
		return strings.ToLower(state) + "  << needs attention"
	}
	return strings.ToLower(state)
}

// ringmeowHealth is the health check for this Ringmeow now.
func ringmeowHealth(accounts *whatsappAccounts, passwords *adminPasswords, registry *registrar) string {
	var linked []healthAccount
	for _, sample := range linkSamples(accounts, passwords, time.Now()) {
		linked = append(linked, healthAccount{Label: sample.label, WhatsApp: sample.status.WhatsApp})
	}
	var phones []sipDeviceStatus
	for _, device := range passwords.sipDeviceStatuses(registry) {
		// Before any phone is set up the list holds this server's own address.
		if device.Name == "" && (strings.HasPrefix(device.IP, "127.") || device.IP == "::1") {
			continue
		}
		phones = append(phones, device)
	}
	free, total := storageSpace()
	if len(phones) == 0 && passwords.snapshot().Voicemail.On {
		return strings.Replace(healthReport(appVersion, nil, linked, free, total), "none set up", "none, voicemail takes the calls", 1)
	}
	return healthReport(appVersion, phones, linked, free, total)
}

// storageSpace reports the free and total space where Ringmeow keeps its data.
func storageSpace() (free, total uint64) {
	var fs syscall.Statfs_t
	if syscall.Statfs(systemStoragePath, &fs) != nil || fs.Blocks == 0 {
		return 0, 0
	}
	return fs.Bavail * uint64(fs.Bsize), fs.Blocks * uint64(fs.Bsize) // #nosec G115 -- block size is always positive
}

// testMailNote starts every test e-mail, so it is never mistaken for news.
const testMailNote = "This is a test from the Ringmeow Dashboard. A real e-mail looks like this:\n\n"

// sampleMail is the test e-mail for one option under Alerts. The call
// lists use the real Call history and health check, so the test shows what
// the next list would say; the others use made-up details.
func sampleMail(kind string, settings passwordValues, now time.Time, zone *time.Location, line func(string) string, health func() string) (subject, text string, ok bool) {
	example := callLogEntry{At: now, Caller: "Misty", Number: "+447700900123", Outcome: callNotAnswered}
	alerts := settings.Alerts
	switch kind {
	case "missed":
		subject, text = missedCallMail(example, "Home (example)", zone)
	case "blocked":
		example.Caller, example.Number, example.Outcome = "+447700900999", "+447700900999", callBlocked
		subject, text = blockedCallMail(example, "Home (example)", zone)
	case "daily", "weekly":
		weekly := kind == "weekly"
		day := time.Date(now.In(zone).Year(), now.In(zone).Month(), now.In(zone).Day(), 0, 0, 0, 0, zone)
		from := day.AddDate(0, 0, -1)
		report := ""
		if weekly {
			from = day.AddDate(0, 0, -7)
			if health != nil {
				report = health()
			}
		}
		subject, text, _ = callListMail(alerts, settings.RecentCalls, from, day, weekly, line, report)
	case "phone":
		device := sipDeviceStatus{IP: "192.168.1.50", Name: "Kitchen phone (example)", Extensions: []sipExtensionStatus{{User: "6001"}}}
		subject, text = phoneOfflineMail(device, now.Add(-phoneOfflineDelay), zone)
	case "update":
		subject, text = updateMail(appVersion, appVersion)
		text = strings.Replace(text, "from version "+appVersion+" to "+appVersion, "to version "+appVersion, 1)
	case "disconnect":
		label := "WhatsApp account 1 (example)"
		subject = "Ringmeow: " + label + " is disconnected from WhatsApp"
		text = label + " has been disconnected from WhatsApp since " + now.Add(-alerts.delay()).In(zone).Format("15:04") + ".\n\nWhatsApp calls to this number cannot ring your phones until it connects again. Ringmeow keeps trying to reconnect.\n\nYou will get another e-mail when it connects again.\n\nThis message was sent by Ringmeow."
	default:
		return "", "", false
	}
	return "[Test] " + subject, testMailNote + text, true
}

// testMailKinds are the options with their own test button.
var testMailKinds = []string{"missed", "blocked", "daily", "weekly", "phone", "update", "disconnect"}
