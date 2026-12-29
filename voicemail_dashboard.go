package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// voicemailRow is a message as the Dashboard shows it.
type voicemailRow struct {
	ID, Time, Caller, Number, Line, Length string
	New                                    bool
	Seconds                                int
}

// voicemailView is the Voicemail page.
type voicemailView struct {
	Available    bool
	Settings     voicemailSettings
	Afters       []int
	Keeps        []int
	Messages     []voicemailRow
	New          int
	Greetings    []greetingRow // what each account's callers hear
	MailReady    bool          // the Alerts e-mail settings are filled in
	Failed       bool          // the messages could not be read
	Max          int
	OwnGreetings bool   // some account has its own
	Private      bool   // some account has a PIN, and is not shown to the household
	SomeOff      bool   // voicemail does not answer for some account
	Latest       string // the newest message, so the page can tell when another comes in
	// What a new installation uses, marked in the lists.
	UsualAfter, UsualKeep int
}

// greetingRow is a greeting on the Voicemail page: for all accounts (ID
// "all"), or for one account.
type greetingRow struct {
	ID, Name string
	Own      bool   // has its own recording
	Seconds  int    // how long it is, the beep included
	Version  string // changes with the greeting, so that a browser never plays one it kept
	MailTo   string
	On       bool // voicemail answers for it
	Night    bool // its mobile follows the night mode times
	PIN      bool // its messages need a PIN on a home phone
}

// voicemailAccount is a linked account that can have its own greeting. ID
// names it in forms, and is another one if another number is linked in its
// place, so a page left open never changes the wrong account; identity is
// its number.
type voicemailAccount struct{ ID, Name, identity string }

func shortHash(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:4])
}

// maxGreetingUpload fits the longest greeting and the form around it.
const maxGreetingUpload = 60*32000 + 64<<10

func (v *voicemailBox) view(ctx context.Context, settings passwordValues, accounts []voicemailAccount, household bool, zone *time.Location) voicemailView {
	view := voicemailView{Settings: settings.Voicemail, Afters: voicemailAfters, Keeps: voicemailKeeps, MailReady: settings.Alerts.mailReady(), Max: maxVoicemails,
		UsualAfter: voicemailSettings{}.AfterSeconds(), UsualKeep: voicemailSettings{}.KeepDays()}
	if v == nil || v.db == nil {
		return view
	}
	view.Available = true
	own := maps.Clone(*v.greetings.Load())
	if household {
		linked := len(accounts)
		accounts = slices.DeleteFunc(slices.Clone(accounts), func(a voicemailAccount) bool { return v.private(a.identity) })
		view.Private = len(accounts) != linked
		maps.DeleteFunc(own, func(account string, _ []float32) bool { return v.private(account) })
	}
	all := greetingRow{ID: "all", Name: "All accounts", Own: own[""] != nil, Seconds: greetingSeconds(v.greeting("")), Version: greetingVersion(v.greeting(""))}
	var rows []greetingRow
	for _, account := range accounts {
		rows = append(rows, greetingRow{ID: account.ID, Name: account.Name, Own: own[account.identity] != nil, Seconds: greetingSeconds(v.greeting(account.identity)), Version: greetingVersion(v.greeting(account.identity)), MailTo: settings.Voicemail.MailTo[account.identity], On: !settings.Voicemail.Off[account.identity], Night: !settings.Voicemail.NightOff[account.identity], PIN: len(settings.Voicemail.PINs[account.identity].Hash) != 0})
	}
	view.Greetings = append([]greetingRow{all}, rows...)
	view.OwnGreetings = len(own) != 0
	view.SomeOff = slices.ContainsFunc(rows, func(row greetingRow) bool { return !row.On })
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	messages, err := v.listFor(ctx, household)
	view.Failed = err != nil
	if len(messages) != 0 {
		view.Latest = messages[0].ID
	}
	for _, m := range messages {
		row := voicemailRow{ID: m.ID, Time: m.At.In(zone).Format("Mon 2 Jan 15:04"), Caller: m.Caller, Line: v.line(m.Account), Length: talkTime(m.Seconds), Seconds: m.Seconds, New: !m.Heard}
		if m.Number != m.Caller {
			row.Number = m.Number
		}
		if row.New {
			view.New++
		}
		view.Messages = append(view.Messages, row)
	}
	return view
}

// voicemailRoutes adds the Voicemail page's addresses. The Dashboard has
// already checked the sign-in, and the form token of every POST.
func voicemailRoutes(mux *http.ServeMux, box *voicemailBox, passwords *adminPasswords, accounts func() []voicemailAccount, render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	ready := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if box == nil || box.db == nil {
				render(w, r, http.StatusConflict, "Voicemail is not available: its messages could not be opened. See the Log.", false)
				return
			}
			next(w, r)
		}
	}
	// find is the account a form names: "" for all accounts.
	find := func(r *http.Request, id string) (account voicemailAccount, ok bool) {
		if id == "" || id == "all" {
			return voicemailAccount{}, true
		}
		for _, account := range accounts() {
			if account.ID == id && !(forHousehold(r) && box.private(account.identity)) {
				return account, true
			}
		}
		return voicemailAccount{}, false
	}
	// allowed reports whether a message may be played or deleted.
	allowed := func(r *http.Request, id string) bool {
		if !forHousehold(r) {
			return true
		}
		messages, err := box.listFor(r.Context(), true)
		return err == nil && slices.ContainsFunc(messages, func(m voicemailMessage) bool { return m.ID == id })
	}
	mux.HandleFunc("POST /voicemail", ready(func(w http.ResponseWriter, r *http.Request) {
		if r.PostForm.Get("usual") == "yes" { // only the two times go back
			wanted, err := box.changeSettings(r.Context(), passwords, func(p *passwordValues) error {
				p.Voicemail.After, p.Voicemail.Keep = 0, 0
				return nil
			})
			if err != nil {
				render(w, r, http.StatusInternalServerError, "Could not save the voicemail settings. Try again.", false)
				return
			}
			render(w, r, http.StatusOK, "Back to the usual times: voicemail answers after "+strconv.Itoa(wanted.AfterSeconds())+" seconds and keeps messages for "+strconv.Itoa(wanted.KeepDays())+" days.", false)
			return
		}
		after, _ := strconv.Atoi(r.PostForm.Get("voicemail-after"))
		keep, _ := strconv.Atoi(r.PostForm.Get("voicemail-keep"))
		to, asked, off := make(map[string]string), make(map[string]bool), make(map[string]bool)
		nightOff := make(map[string]bool)
		pins, noPIN := make(map[string]phonePIN), make(map[string]bool)
		for _, account := range accounts() {
			if _, open := find(r, account.ID); open && slices.Contains(r.PostForm["voicemail-account"], account.ID) {
				to[account.identity], asked[account.identity] = r.PostForm.Get("voicemail-to-"+account.ID), true
				if r.PostForm.Get("voicemail-for-"+account.ID) != "yes" {
					off[account.identity] = true
				}
				if r.PostForm.Get("voicemail-night-for-"+account.ID) != "yes" {
					nightOff[account.identity] = true
				}
				noPIN[account.identity] = r.PostForm.Get("voicemail-no-pin-"+account.ID) == "yes"
				if typed := strings.TrimSpace(r.PostForm.Get("voicemail-pin-" + account.ID)); typed != "" {
					pin, err := newPhonePIN(typed)
					if err != nil {
						render(w, r, http.StatusBadRequest, err.Error(), false)
						return
					}
					pins[account.identity] = pin
				}
			}
		}
		from, until := "", ""
		if r.PostForm.Get("voicemail-night") == "yes" {
			from, until = r.PostForm.Get("voicemail-night-from"), r.PostForm.Get("voicemail-night-to")
			if from == "" || until == "" {
				render(w, r, http.StatusBadRequest, "Enter when night mode starts and ends, such as 22:00 and 07:00.", false)
				return
			}
		}
		wanted, err := voicemailSettings{On: r.PostForm.Get("voicemail") == "yes", Off: off, PhoneOff: r.PostForm.Get("voicemail-phone") != "yes", Dial: r.PostForm.Get("voicemail-dial"), Mail: r.PostForm.Get("voicemail-mail") == "yes", MailTo: to, After: after, Keep: keep, NightFrom: from, NightTo: until, NightOff: nightOff}.validate()
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		if wanted.Mail && !passwords.snapshot().Alerts.mailReady() {
			render(w, r, http.StatusBadRequest, "Fill in the e-mail settings under Alerts first: Ringmeow sends voicemail e-mails with them.", false)
			return
		}
		if _, err := box.changeSettings(r.Context(), passwords, func(p *passwordValues) error {
			for account := range p.Voicemail.PINs {
				if forHousehold(r) { // private, also since the form was sent
					delete(asked, account)
					delete(pins, account)
					delete(noPIN, account)
					delete(wanted.MailTo, account)
					delete(wanted.Off, account)
					delete(wanted.NightOff, account)
				}
			}
			// What is not on the form stays as it was: an unlinked account
			// can have messages waiting, which must not go to another mailbox.
			for account, address := range p.Voicemail.MailTo {
				if !asked[account] {
					wanted.MailTo[account] = address
				}
			}
			for account := range p.Voicemail.Off {
				if !asked[account] {
					wanted.Off[account] = true
				}
			}
			for account := range p.Voicemail.NightOff {
				if !asked[account] {
					wanted.NightOff[account] = true
				}
			}
			for account, pin := range p.Voicemail.PINs {
				if _, changed := pins[account]; !changed && !noPIN[account] {
					pins[account] = pin
				}
			}
			wanted.PINs = pins
			p.Voicemail = wanted
			return nil
		}); err != nil {
			render(w, r, http.StatusInternalServerError, "Could not save the voicemail settings. Try again.", false)
			return
		}
		box.wakeLights()
		message := "Voicemail is on. It answers a WhatsApp call nobody took after " + strconv.Itoa(wanted.AfterSeconds()) + " seconds."
		if !wanted.On {
			message = "Voicemail is off."
		} else if linked := accounts(); len(linked) != 0 && !slices.ContainsFunc(linked, func(a voicemailAccount) bool { return !wanted.Off[a.identity] }) {
			message = "Voicemail is on, but no WhatsApp account is ticked, so it takes no messages."
		}
		render(w, r, http.StatusOK, message, false)
	}))
	// "Just voicemail" in the setup guide: the other settings stay.
	mux.HandleFunc("POST /voicemail/on", ready(func(w http.ResponseWriter, r *http.Request) {
		if _, err := box.changeSettings(r.Context(), passwords, func(p *passwordValues) error {
			p.Voicemail.On = true
			// Without a home phone, a new installation's empty allow list
			// would leave nobody who can leave a message.
			p.UnlistedVoicemail = true
			return nil
		}); err != nil {
			http.Error(w, "Could not save the voicemail settings.", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /voicemail/message", ready(func(w http.ResponseWriter, r *http.Request) {
		id := r.PostForm.Get("id")
		if id != "all" && !allowed(r, id) {
			http.NotFound(w, r)
			return
		}
		switch r.PostForm.Get("action") {
		case "heard":
			if err := box.markHeard(r.Context(), id); err != nil {
				http.Error(w, "Could not note that the message was played.", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "delete":
			remove := func(ctx context.Context) error { return box.remove(ctx, id) }
			if id == "all" && forHousehold(r) {
				remove = box.removeShared
			}
			if err := remove(r.Context()); err != nil {
				render(w, r, http.StatusInternalServerError, "Could not delete the message. Try again.", false)
				return
			}
			if id == "all" {
				render(w, r, http.StatusOK, "All voicemail messages were deleted.", false)
				return
			}
			render(w, r, http.StatusOK, "The voicemail message was deleted.", false)
		default:
			http.Error(w, "Invalid form", http.StatusBadRequest)
		}
	}))
	mux.HandleFunc("POST /voicemail/greeting", ready(func(w http.ResponseWriter, r *http.Request) {
		var wav []byte
		var samples []float32
		account, ok := find(r, r.PostForm.Get("account"))
		if !ok {
			render(w, r, http.StatusBadRequest, "That account is no longer linked. Reload the page.", false)
			return
		}
		message := "Callers hear the ready-made greeting again."
		if account.identity != "" {
			message = account.Name + " uses the greeting for all accounts again."
		}
		if r.PostForm.Get("action") == "reset-all" {
			if err := box.change(r.Context(), func(ctx context.Context) error {
				if forHousehold(r) {
					return box.clearShared(ctx, passwords.db)
				}
				err := clearGreetings(ctx, passwords.db)
				if err == nil {
					box.noGreetings()
				}
				return err
			}); err != nil {
				render(w, r, http.StatusInternalServerError, "Could not remove your greetings. Try again.", false)
				return
			}
			render(w, r, http.StatusOK, "Your own greetings are deleted. Callers to every account hear the ready-made greeting again.", false)
			return
		}
		if r.PostForm.Get("action") != "reset" {
			file, _, err := r.FormFile("greeting")
			if err != nil {
				render(w, r, http.StatusBadRequest, "Choose or record a greeting first.", false)
				return
			}
			defer file.Close()
			if wav, err = io.ReadAll(io.LimitReader(file, maxGreetingUpload)); err == nil {
				samples, err = parseGreeting(wav)
			}
			if err != nil {
				render(w, r, http.StatusBadRequest, errGreetingFormat.Error(), false)
				return
			}
			message = "Your greeting is saved. Callers hear it from the next call."
			if account.identity != "" {
				message = "The greeting for " + account.Name + " is saved. Its callers hear it from the next call."
			}
		}
		if err := box.change(r.Context(), func(ctx context.Context) error {
			if forHousehold(r) && box.private(account.identity) {
				return errPINChanged // since the form was sent
			}
			err := saveGreeting(ctx, passwords.db, account.identity, wav)
			if err == nil {
				box.useGreeting(account.identity, samples)
			}
			return err
		}); err != nil {
			render(w, r, http.StatusInternalServerError, "Could not save the greeting. Try again.", false)
			return
		}
		render(w, r, http.StatusOK, message, false)
	}))
	mux.HandleFunc("GET /voicemail/audio", ready(func(w http.ResponseWriter, r *http.Request) {
		if !allowed(r, r.URL.Query().Get("id")) {
			http.NotFound(w, r)
			return
		}
		wav, at, err := box.audio(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		serveSound(w, r, at, wav)
	}))
	mux.HandleFunc("GET /voicemail/greeting", ready(func(w http.ResponseWriter, r *http.Request) {
		account, ok := find(r, r.URL.Query().Get("account"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveSound(w, r, time.Time{}, voicemailWAV(pcmFromSamples(box.greeting(account.identity)), 16000))
	}))
}

func serveSound(w http.ResponseWriter, r *http.Request, at time.Time, wav []byte) {
	w.Header().Set("Content-Type", "audio/wav")
	http.ServeContent(w, r, "", at, bytes.NewReader(wav))
}

func greetingSeconds(samples []float32) int { return (len(samples) + voicemailRate/2) / voicemailRate }

// greetingVersion tells one greeting from another.
func greetingVersion(samples []float32) string {
	sum := fnv.New64a()
	var raw [4]byte
	for _, sample := range samples {
		binary.LittleEndian.PutUint32(raw[:], math.Float32bits(sample))
		_, _ = sum.Write(raw[:])
	}
	return strconv.FormatUint(sum.Sum64(), 36)
}

// removeShared deletes every message the household may see.
func (v *voicemailBox) removeShared(ctx context.Context) error {
	messages, err := v.listFor(ctx, true)
	for _, m := range messages {
		err = errors.Join(err, v.remove(ctx, m.ID))
	}
	return err
}

// clearShared deletes every greeting the household may change.
func (v *voicemailBox) clearShared(ctx context.Context, db *sql.DB) error {
	for account := range *v.greetings.Load() {
		if v.private(account) {
			continue
		}
		if err := saveGreeting(ctx, db, account, nil); err != nil {
			return err
		}
		v.useGreeting(account, nil)
	}
	return nil
}

// startVoicemail opens the messages and loads the settings and greeting. If
// the messages cannot be opened, calls work as without voicemail. restored is
// there when a backup was restored since the messages were last opened.
func startVoicemail(ctx context.Context, passwords *adminPasswords, path, key, restored string) *voicemailBox {
	db, err := openVoicemail(ctx, path, key)
	if err != nil {
		log.Print("The voicemail messages could not be opened, so voicemail is off until Ringmeow restarts.")
		return newVoicemailBox(nil)
	}
	box := newVoicemailBox(db)
	if _, err := os.Lstat(restored); !errors.Is(err, fs.ErrNotExist) {
		if err := box.dropMails(ctx, restored); err != nil {
			box.mailStopped = true
			log.Print("Voicemail e-mails are off until Ringmeow restarts: the messages from before the restore could not be taken off the list.")
		}
	}
	saved := passwords.snapshot().Voicemail
	if checked, err := saved.validate(); err != nil {
		saved.After, saved.Keep = 0, 0
	} else {
		saved = checked
	}
	box.settings.Store(&saved)
	greetings, err := loadGreetings(ctx, passwords.db)
	for account, wav := range greetings {
		samples, problem := parseGreeting(wav)
		if problem != nil {
			err = problem
			continue
		}
		box.useGreeting(account, samples)
	}
	if err != nil {
		log.Print("A voicemail greeting of yours could not be read; callers hear the ready-made one.")
	}
	return box
}

// close waits for a message still being recorded or saved, then closes the file.
func (v *voicemailBox) close() {
	v.saving.Wait()
	if v.db != nil {
		_ = v.db.Close()
	}
}
