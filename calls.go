package main

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

// callLogEntry is one WhatsApp call in the Dashboard's Recent calls list:
// incoming, or made from a home phone (Outgoing). It is kept in the
// encrypted settings, newest first. Entries saved before 1.0.19 have no
// Outgoing field and are incoming calls.
type callLogEntry struct {
	At       time.Time
	Account  string // linked account identity (the line)
	Caller   string // name from the caller list, else the phone number
	Outcome  string
	Outgoing bool   `json:",omitempty"`
	Number   string `json:",omitempty"` // phone number with +, when known (from 1.0.20)
	Name     string `json:",omitempty"` // name from the caller list, when there is one
	Seconds  int    `json:",omitempty"` // how long an answered call lasted
	// ID is the call's ID in webhook events (from 1.0.22). Not saved.
	ID string `json:"-"`
	// Mailed: its voicemail message is emailed by itself. Not saved.
	Mailed bool `json:"-"`
}

// maxRecentCalls is how many calls Call history keeps.
const maxRecentCalls = 200

// Call outcomes, worded for the Dashboard.
const (
	callAnswered    = "Answered"
	callNotAnswered = "Not answered"
	callHungUp      = "Caller hung up"
	callBlocked     = "Blocked"
	callSilenced    = "Silenced by Do Not Disturb"
	callNoPhone     = "No phone online"
	callBusy        = "Line busy"
	callVideo       = "Video call (not supported yet)"
	callVoicemail   = "Left a voicemail"
	callElsewhere   = "Answered on another device" // your mobile, usually
	callDeclined    = "Declined on another device"
	// Outgoing calls only.
	callNoAnswer      = "No answer"
	callCancelled     = "Cancelled"
	callCouldNotStart = "Could not start"
)

// endedOutcome is what became of a call that stopped ringing before Ringmeow
// answered it. reason is WhatsApp's: your mobile taking or declining the
// call is not the caller hanging up.
func endedOutcome(reason string) string {
	switch reason {
	case "accepted_elsewhere":
		return callElsewhere
	case "rejected_elsewhere":
		return callDeclined
	}
	return callHungUp
}

// callerNumber is a caller's phone number with +, or "" when unknown.
func callerNumber(c caller) string {
	if c.Phone == "" {
		return ""
	}
	return "+" + strings.TrimPrefix(c.Phone, "+")
}

// talkSeconds is how long a call lasted, in whole seconds, from when it was
// answered to when its audio ended; zero if it never was answered. A zero
// ended means the call is ending now.
func talkSeconds(answered, ended time.Time) int {
	if ended.IsZero() {
		ended = time.Now()
	}
	if answered.IsZero() || ended.Before(answered) {
		return 0
	}
	return int(ended.Sub(answered).Round(time.Second) / time.Second)
}

func callerLabel(c caller) string {
	switch {
	case c.Username != "":
		return c.Username
	case c.Phone != "":
		return "+" + strings.TrimPrefix(c.Phone, "+")
	}
	return unknownCaller
}

// unknownCaller is shown when WhatsApp gives neither a number nor the caller
// lists a name.
const unknownCaller = "Unknown caller"

// update applies change to a copy of the settings and saves it.
func (p *adminPasswords) update(ctx context.Context, change func(*passwordValues)) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	change(&next)
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	return nil
}

// updateBefore is update for someone who cannot wait for ever, and whose
// change can turn out not to be allowed: once ctx has ended, nothing changes.
func (p *adminPasswords) updateBefore(ctx context.Context, change func(*passwordValues) error) error {
	for !p.mu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer p.unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	next := p.values
	if err := change(&next); err != nil {
		return err
	}
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	return nil
}

func (p *adminPasswords) noteCall(ctx context.Context, entry callLogEntry) error {
	entry.At = entry.At.UTC()
	var saved webhookSettings
	var alerts alertSettings
	err := p.update(ctx, func(v *passwordValues) {
		// Newest first by when the call ended: one with a voicemail to save can
		// be noted after a call that came later. Older versions saved such calls
		// out of order, so the whole list is put right. Of two calls that ended at
		// the same time, the one noted last comes first.
		calls := append([]callLogEntry{entry}, v.RecentCalls...)
		slices.SortStableFunc(calls, func(a, b callLogEntry) int { return b.At.Compare(a.At) })
		// The oldest goes when there are too many. Calls dated later than now
		// are from before the clock was put back: they go first, or they would
		// push out every new call until their time comes.
		for now := time.Now(); len(calls) > maxRecentCalls; {
			oldest := len(calls) - 1
			for i := oldest; i >= 0; i-- {
				if calls[i].At.After(now) {
					oldest = i
					break
				}
			}
			calls = slices.Delete(calls, oldest, oldest+1)
		}
		v.RecentCalls = calls
		// Read under the same lock as the call is recorded, so a webhook
		// change saved afterwards cannot apply to this call.
		saved = p.webhookStateLocked()
		alerts = v.Alerts
	})
	// Only calls that are in Call history go to the webhook.
	if err != nil {
		return err
	}
	if p.onCall != nil {
		p.onCall(entry, saved, alerts)
	}
	return nil
}

func (p *adminPasswords) clearCalls(ctx context.Context) error {
	return p.update(ctx, func(v *passwordValues) { v.RecentCalls = nil })
}

// recentCallRow is a call as the Dashboard shows it.
type recentCallRow struct {
	Time      string
	Caller    string
	Account   string
	Outcome   string
	Direction string // "Incoming" or "Outgoing"
}

func recentCallRows(calls []callLogEntry, rows []accountStatus, zone *time.Location) []recentCallRow {
	titles := make(map[string]string)
	for _, row := range rows {
		if row.identity != "" {
			titles[row.identity] = accountTitle(row)
		}
	}
	out := make([]recentCallRow, 0, len(calls))
	for _, call := range calls {
		account := titles[call.Account]
		if account == "" {
			account = "Removed account"
		}
		direction := "Incoming"
		if call.Outgoing {
			direction = "Outgoing"
		}
		out = append(out, recentCallRow{Time: call.At.In(zone).Format("Mon 2 Jan 15:04"), Caller: call.Caller, Account: account, Outcome: call.Outcome, Direction: direction})
	}
	return out
}

// shownRecentCalls is how many calls the overview lists; the Call history
// page lists them all.
const shownRecentCalls = 5

// backupReminderAge is how old the last backup may be before the overview
// suggests a new one.
const backupReminderAge = 90 * 24 * time.Hour

// whatsNew is the one-time note shown after an upgrade. Versions without
// an entry get a plain "updated" note with a link to the release notes.
func whatsNew(version string) string {
	notes := map[string]string{
		"2.1.4":  "Small wording fixes so Ringmeow consistently writes \"email\" across its emails, the Dashboard and the guides. Nothing changes in how Ringmeow works.",
		"2.1.3":  "After a power cut or restart, Ringmeow now waits for your network to finish coming back before pausing SIP, and recovers on its own if it takes a little longer, so your phones reconnect without needing a manual restart.",
		"2.1.2":  "Security updates to the open-source libraries Ringmeow uses for calls, call audio and its web connection. Nothing changes in how Ringmeow works.",
		"2.1.1":  "Admin and backup passwords can now be shorter — at least 12 characters. Your current passwords keep working, and SIP passwords are unchanged.",
		"2.1.0":  "Every home phone now has a short extension, such as 201, shown under Phones. Dial it on another phone to talk within your home, or dial 200 to ring them all (the number is under Phones and can be changed); these calls do not use WhatsApp. Add more phones under Phones, tick which ones ring for each WhatsApp account, and choose which account a phone calls from. Dialling 1571 now says whose PIN it wants. If your mobile phone is in night mode at night, voicemail can answer at once in those hours, before WhatsApp on the mobile phone ends the call (Voicemail, More options). Security: a damaged answer from a device on your network can no longer stop Ringmeow. Your phones keep working without any change.",
		"2.0.1":  "The Voicemail page looks right again on a tablet and in a small window: names and times were squeezed into a narrow column. The Dashboard, Call forwarding and greeting lists are tidier there too. Dialling 1571, PIN digits typed while it is still speaking are no longer lost. Call history stays in order of time, also when a voicemail took a while to save, and a factory reset, once started, always goes through, also on a failing disk. Nothing else changes.",
		"2.0.0":  "Welcome to Ringmeow 2! Voicemail: when nobody answers a WhatsApp call, Ringmeow can take a message. No home phone needed. Turn it on under Voicemail, for all your WhatsApp accounts or some of them, use the ready-made greeting or your own, listen in the Dashboard or by dialling 1571 on a home phone, where 4 changes your greeting or PIN, and get each message by email if you like. The webhook can tell your home automation how many messages are waiting. If only listed callers may ring, Call forwarding can send everyone else to voicemail. Under Alerts, Ringmeow can now email you an encrypted backup every week or month. Dark mode: choose Dark under Appearance at the bottom of the menu, or Automatic to follow your phone or computer. A call you answer or decline on your mobile now says so in Call history and no longer counts as missed. Every settings page now has the same tidy boxes. Alerts keeps Save in view and asks for your admin password only when you change the email settings or the backup password. A household password, under Passwords, lets others in your home sign in and see only the pages you choose. Factory reset, under Backup and restore, goes back to the welcome screen on Debian. Log out now signs you out on every device. The sign-in page has a link for a forgotten password: if your email settings are filled in, a code goes to your address, unless you switch that off under Passwords. Advanced at the bottom of the menu switches between every page and just the ones you choose. If you change your mail server or username under Alerts, Ringmeow asks for the SMTP password again instead of dropping it without a word. Voicemail and backup emails are off until you turn them on.",
		"1.0.35": "New emails under Alerts: one for each missed call (optionally also calls silenced by Do Not Disturb), one when a blocked caller tries to call, a daily and a weekly call list at times you choose, one when a phone or phone system stops logging in and when it is back, and one after an update with what's new. The weekly list ends with a health check of your phones, WhatsApp accounts and storage. The Alerts page is tidier: email settings have their own card with a list of providers that fills in the server details and explains app passwords, and every option has a Send a test button. Your saved alert settings are kept.",
		"1.0.34": "Ringmeow now checks the call details a home phone or PBX sends: it ignores incomplete details while a phone rings and rejects an incomplete call offer or answer, so a phone sending one can no longer disrupt Ringmeow. Nothing else changes.",
		"1.0.33": "Clearer messages: before any phone is set up, the Dashboard now says so instead of naming this server's own address, and the Software updates page explains in plain words when an update could not be installed. Ringmeow is now also tested on Debian 13, and the setup guide explains what happens when Fail2Ban blocks a device after wrong passwords. Nothing else changes.",
		"1.0.32": "After an update installs and you sign in again, the Dashboard now opens on its main page, where What's new says what changed, instead of Software updates. If an update did not install, it still opens Software updates, which says why. Nothing else changes.",
		"1.0.31": "On iPhone, the Dashboard now really stops the page showing between the clock and the top bar when you scroll; 1.0.30's change didn't on a real iPhone. On phones, the Menu button now opens the menu just under the top bar even after you scroll down, instead of off the screen at the top of the page. Nothing else changes.",
		"1.0.30": "A first try at stopping the Dashboard showing the page behind the clock on iPhone (finished in 1.0.31). Nothing else changes.",
		"1.0.29": "Outgoing WhatsApp calls are no longer marked experimental in the Dashboard and the guides. Nothing else changes.",
		"1.0.28": "If WhatsApp ends a number's link and you scan the QR code again, a number with its own SIP login now gets it back, so your phone needs no new password. Pair the same number within 30 days. Nothing else changes.",
		"1.0.27": "If the network drops while the Dashboard is waiting to try again, going back and forth between pages no longer makes it try sooner than a minute. Nothing else changes.",
		"1.0.26": "If the Dashboard cannot report your last click when you switch tabs, for example because the network dropped, it now tries again a minute later while the tab stays open. Nothing else changes.",
		"1.0.25": "When quiet hours are set up but not silencing calls yet, the Dashboard overview now says when they start, such as From 22:00, instead of Off. A click made just before you close a Dashboard tab now still counts towards the 30 minutes.",
		"1.0.24": "The Dashboard's 30 minutes without use now run from your last click, keypress or scroll, so it never signs you out early. The FRITZ!Box steps explain why an IP phone set up on the FRITZ!Box itself needs a login with a letter in it. The top bar no longer lets the page show through when you scroll, and Ben and Jerry's medals have a navy star.",
		"1.0.23": "The Dashboard now signs you out after 30 minutes without use, and you sign back in to the same section. Webhook for calls is more careful: a Ringing event is no longer queued once another line has answered, the line name is the one at the time of the call, and a backup restored into an older version never sends events you unticked.",
		"1.0.22": "Webhook for calls can now send each call as it happens: when it starts ringing your home phones, when it is answered, and when it ends, with one call ID across all three. Choose the events under Webhook for calls. Webhooks you already set up keep working as before.",
		"1.0.21": "On a tall screen, short Dashboard pages such as Connection & ports no longer start with a big empty space under the top bar, and the Ringmeow logo in the top bar is now the same size as on the website. Nothing else changes.",
		"1.0.20": "New Webhook for calls sends each call to your home automation, such as Home Assistant. A new Log page shows Ringmeow's latest messages to help find problems. The Dashboard has a fresh look: the top bar and menu are rounded cards, settings are grouped into cards, and on phones the menu folds away behind a Menu button.",
		"1.0.19": "The setup assistant can now show your computer's IP address and make it static, change it, or set it back to automatic, with an automatic undo if you lose the connection. The Dashboard now says Additional SIP device IP addresses. Recent calls is now Call history: it shows whether each call was incoming or outgoing and which line it used, lists calls made from your home phones, and has its own page in the menu with the last 200 calls.",
		"1.0.18": "Installing the Ringmeow package by itself no longer changes your computer's login message. The setup assistant adds the Welcome to Ringmeow message instead. If you already have it, nothing changes. The Dashboard now says IP address wherever it means a network address.",
		"1.0.17": "Ringmeow is now tested even more thoroughly before every release, and checked by about 70 antivirus programs. A few rare problems were fixed along the way, and the Phones page now says home phone instead of desk phone.",
		"1.0.16": "Ben and Jerry, Misty's guinea pig big brothers, now sit in the garden on the sign-in pictures, in the snow in December. A library used by the phone side of Ringmeow was also updated for a security fix.",
		"1.0.15": "When you log in to the Ringmeow computer it now says Welcome to Ringmeow! The setup assistant has an Express way that sets everything up with one question, a Ringmeow start-up logo and a nightly check that everything is still purrrrfect.",
		"1.0.14": "Ringmeow itself is unchanged. The setup assistant (install.sh) has a new option 11, Security and virus protection: an optional security check and free ClamAV virus scanning you can turn on, use and remove completely.",
		"1.0.13": "The About page and the setup assistant menu now also say that WhatsApp is a trade mark of WhatsApp LLC. Nothing else changes.",
		"1.0.12": "When you log in to the Ringmeow computer on its screen or over SSH, it now shows whether Ringmeow is running and the address to open the Dashboard.",
		"1.0.11": "Each phone under Phones now has a Remove button. With Any phone on my home network it forgets the phone straight away; with Only these addresses it deletes the phone's saved address and restarts.",
		"1.0.10": "Stronger WhatsApp encryption, ready for the future, and settings that restart Ringmeow now ask you first, so a password manager can no longer restart it by itself.",
		"1.0.9":  "Answer a Ring my phones test call and you now hear a cat meow instead of beeps.",
		"1.0.8":  "Fixes: buttons that do not apply are hidden again, Add a phone never takes a login away from a phone that is using it, and phones keep working in more network situations.",
		"1.0.7":  "A small fix: under SIP devices, Add a phone now hides as soon as you tick Any phone on my home network, without saving first.",
		"1.0.6":  "Add a phone now appears only with Only these addresses, where it saves the phone’s address. With Any phone on my home network, every phone on your network can already log in, so there is nothing to add.",
		"1.0.5":  "Adding a phone is easier: choose Any phone on my home network under SIP devices, or press Add a phone and log in from the phone within ten minutes. Make a new backup: backups from before 1.0.5 cannot be restored.",
		"1.0.4":  "A few fixes: the quick check’s WhatsApp accounts link now opens the right page, and Docker setups can no longer have caller changes undone by an old list file.",
		"1.0.3":  "Ringmeow is now a trade mark: you will see Ringmeow™ on the sign-in page, the About page and the setup script.",
		"1.0.2":  "The About page now has a two-minute quick check to run after each update: ring your phones, take a WhatsApp call and make one.",
		"1.0.1":  "Your allowed and blocked callers are now kept in the encrypted database with the rest of your settings, instead of in plain files. Nothing else changes.",
		"1.0.0":  "Welcome to Ringmeow 1.0! Behind the scenes, everything is now called Ringmeow: the package, its service, folders and firewall rules. Your accounts, phones, settings and backups moved across by themselves.",
		"0.1.89": "Ringmeow has a fresh new look to match www.ringmeow.com: navy, teal and sunshine colours, comic-style cards and buttons, and icons that wiggle when you point at them. Everything is still in the same place.",
		"0.1.88": "The sign-in page has a new picture: Ringmeeeooow?! And the About page now credits our Chief Ringing Officer, Misty the Cat. Visit the new website at www.ringmeow.com.",
		"0.1.87": "Ringmeow has moved on GitHub to github.com/Ringmeow/Ringmeow. Future updates come from there automatically. The copyright now reads Ringmeow.com.",
		"0.1.86": "Ringmeow has its new logo: a happy cat answering the phone. You will see it on the Dashboard, the sign-in page and your browser tab.",
		"0.1.84": "Answer a Ring my phones test call to hear a short tone, which checks the sound as well as the ringing. The Dashboard now lists your recent WhatsApp calls, reminds you to keep a backup, and shows a progress page while Ringmeow updates.",
	}
	base, _, _ := strings.Cut(version, "-")
	if note, ok := notes[base]; ok {
		return note
	}
	return "Ringmeow was updated to version " + version + "."
}

// whatsNewSince joins the notes of every version after seen, up to version,
// newest first, so a skipped release's note is not lost.
func whatsNewSince(seen, version string) string {
	seenBase, _, _ := strings.Cut(seen, "-")
	base, _, _ := strings.Cut(version, "-")
	notes := []string{whatsNew(version)}
	if seenBase == "" {
		return notes[0]
	}
	for _, earlier := range noteVersions {
		if compareVersions(earlier, base) < 0 && compareVersions(earlier, seenBase) > 0 {
			notes = append(notes, whatsNew(earlier))
		}
	}
	return strings.Join(notes, "\n\n")
}

// noteVersions lists the versions with a note, newest first.
var noteVersions = []string{"2.1.4", "2.1.3", "2.1.2", "2.1.1", "2.1.0", "2.0.1", "2.0.0", "1.0.35", "1.0.34", "1.0.33", "1.0.32", "1.0.31", "1.0.30", "1.0.29", "1.0.28", "1.0.27", "1.0.26", "1.0.25", "1.0.24", "1.0.23", "1.0.22", "1.0.21", "1.0.20", "1.0.19", "1.0.18", "1.0.17", "1.0.16", "1.0.15", "1.0.14", "1.0.13", "1.0.12", "1.0.11", "1.0.10", "1.0.9", "1.0.8", "1.0.7", "1.0.6", "1.0.5", "1.0.4", "1.0.3", "1.0.2", "1.0.1", "1.0.0"}

func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return cmp.Compare(x, y)
		}
	}
	return 0
}
