package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
)

// voicemailRow is a message as the Dashboard shows it.
type voicemailRow struct {
	ID, Time, Caller, Number, Line, Length string
	New                                    bool
}

// voicemailView is the Voicemail page.
type voicemailView struct {
	Available   bool
	Settings    voicemailSettings
	Afters      []int
	Keeps       []int
	Messages    []voicemailRow
	New         int
	OwnGreeting bool
	MailReady   bool // the Alerts e-mail settings are filled in
	Failed      bool // the messages could not be read
	Max         int
}

// maxGreetingUpload fits the longest greeting and the form around it.
const maxGreetingUpload = 60*32000 + 64<<10

func (v *voicemailBox) view(ctx context.Context, settings passwordValues, zone *time.Location) voicemailView {
	view := voicemailView{Settings: settings.Voicemail, Afters: voicemailAfters, Keeps: voicemailKeeps, MailReady: settings.Alerts.mailReady(), Max: maxVoicemails}
	if v == nil || v.db == nil {
		return view
	}
	view.Available, view.OwnGreeting = true, v.own.Load()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	messages, err := v.list(ctx)
	view.Failed = err != nil
	for _, m := range messages {
		row := voicemailRow{ID: m.ID, Time: m.At.In(zone).Format("Mon 2 Jan 15:04"), Caller: m.Caller, Line: v.line(m.Account), Length: talkTime(m.Seconds), New: !m.Heard}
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
func voicemailRoutes(mux *http.ServeMux, box *voicemailBox, passwords *adminPasswords, render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	ready := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if box == nil || box.db == nil {
				render(w, r, http.StatusConflict, "Voicemail is not available: its messages could not be opened. See the Log.", false)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("POST /voicemail", ready(func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.Atoi(r.PostForm.Get("voicemail-after"))
		keep, _ := strconv.Atoi(r.PostForm.Get("voicemail-keep"))
		wanted, err := voicemailSettings{On: r.PostForm.Get("voicemail") == "yes", Mail: r.PostForm.Get("voicemail-mail") == "yes", After: after, Keep: keep}.validate()
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		if wanted.Mail && !passwords.snapshot().Alerts.mailReady() {
			render(w, r, http.StatusBadRequest, "Fill in the e-mail settings under Alerts first: Ringmeow sends voicemail e-mails with them.", false)
			return
		}
		if err := passwords.update(r.Context(), func(p *passwordValues) { p.Voicemail = wanted }); err != nil {
			render(w, r, http.StatusInternalServerError, "Could not save the voicemail settings. Try again.", false)
			return
		}
		box.settings.Store(&wanted)
		message := "Voicemail is on. It answers a WhatsApp call nobody took after " + strconv.Itoa(wanted.AfterSeconds()) + " seconds."
		if !wanted.On {
			message = "Voicemail is off."
		}
		render(w, r, http.StatusOK, message, false)
	}))
	mux.HandleFunc("POST /voicemail/message", ready(func(w http.ResponseWriter, r *http.Request) {
		id := r.PostForm.Get("id")
		switch r.PostForm.Get("action") {
		case "heard":
			if err := box.markHeard(r.Context(), id); err != nil {
				http.Error(w, "Could not note that the message was played.", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "delete":
			if err := box.remove(r.Context(), id); err != nil {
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
		message := "Callers hear the ready-made greeting again."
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
		}
		if err := saveGreeting(r.Context(), passwords.db, wav); err != nil {
			render(w, r, http.StatusInternalServerError, "Could not save the greeting. Try again.", false)
			return
		}
		box.useGreeting(samples)
		render(w, r, http.StatusOK, message, false)
	}))
	mux.HandleFunc("GET /voicemail/audio", ready(func(w http.ResponseWriter, r *http.Request) {
		wav, at, err := box.audio(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		serveSound(w, r, at, wav)
	}))
	mux.HandleFunc("GET /voicemail/greeting", ready(func(w http.ResponseWriter, r *http.Request) {
		serveSound(w, r, time.Time{}, voicemailWAV(pcmFromSamples(*box.greeting.Load()), 16000))
	}))
}

func serveSound(w http.ResponseWriter, r *http.Request, at time.Time, wav []byte) {
	w.Header().Set("Content-Type", "audio/wav")
	http.ServeContent(w, r, "", at, bytes.NewReader(wav))
}

// startVoicemail opens the messages and loads the settings and greeting. If
// the messages cannot be opened, calls work as without voicemail.
func startVoicemail(ctx context.Context, passwords *adminPasswords, path, key string) *voicemailBox {
	db, err := openVoicemail(ctx, path, key)
	if err != nil {
		log.Print("The voicemail messages could not be opened, so voicemail is off until Ringmeow restarts.")
		return newVoicemailBox(nil)
	}
	box := newVoicemailBox(db)
	saved := passwords.snapshot().Voicemail
	if checked, err := saved.validate(); err != nil {
		saved.After, saved.Keep = 0, 0
	} else {
		saved = checked
	}
	box.settings.Store(&saved)
	wav, err := loadGreeting(ctx, passwords.db)
	if err == nil && wav != nil {
		var samples []float32
		if samples, err = parseGreeting(wav); err == nil {
			box.useGreeting(samples)
		}
	}
	if err != nil {
		log.Print("Your voicemail greeting could not be read; callers hear the ready-made one.")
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
