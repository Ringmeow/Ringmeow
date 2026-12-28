package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// A forgotten admin password can be replaced with a one-time code. Asking
// for one is open to anyone who can reach the sign-in page, so the code only
// goes where the owner alone can read it: a file on the server that needs
// administrator rights, and, if the owner turned that on, the e-mail address
// saved under Alerts. The e-mail has a code and no link, as a link would
// have to trust the address the request came in on.

const (
	resetCodeLife = 15 * time.Minute
	resetCodeFile = "password-reset-code"
)

type passwordReset struct {
	passwords *adminPasswords
	file      string // where the server's copy goes; "" without a data folder
	now       func() time.Time
	send      func(ctx context.Context, s alertSettings, subject, text string) error

	mu     sync.Mutex
	code   string
	made   time.Time
	round  uint64 // adminPasswords.resetRound when the code was made
	mailed bool
}

// resetView is what the forgotten password page shows.
type resetView struct {
	Asked  bool   // a code was asked for: show where to enter it
	Mail   bool   // codes are also e-mailed
	File   string // the server's copy
	Debian bool
}

func newPasswordReset(passwords *adminPasswords, connection dashboardConnection, now func() time.Time) *passwordReset {
	r := &passwordReset{passwords: passwords, now: now, send: func(ctx context.Context, s alertSettings, subject, text string) error {
		return sendAlertEmail(ctx, s, subject, text)
	}}
	if connection.backup != nil && connection.backup.state != "" {
		r.file = filepath.Join(filepath.Dir(connection.backup.state), resetCodeFile)
		_ = os.Remove(r.file) // codes do not outlast a restart
	}
	return r
}

func (v passwordValues) canMailReset() bool { return !v.NoMailReset && v.Alerts.mailReady() }

// live reports whether code can still be used. r.mu is held.
func (r *passwordReset) live() bool {
	age := r.now().Sub(r.made)
	return r.code != "" && age >= 0 && age < resetCodeLife && r.round == r.passwords.currentResetRound()
}

// forget ends the code. r.mu is held.
func (r *passwordReset) forget() {
	r.code, r.mailed = "", false
	if r.file != "" {
		_ = os.Remove(r.file)
	}
}

// ask makes a code, or keeps the one made less than 15 minutes ago: asking
// again and again neither ends a code the owner is about to use nor sends
// more than one e-mail.
func (r *passwordReset) ask() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.live() {
		r.forget()
		raw := rand.Text() // capital letters and digits; the 16 used are 80 random bits
		r.code = raw[:4] + "-" + raw[4:8] + "-" + raw[8:12] + "-" + raw[12:16]
		r.made, r.round = r.now(), r.passwords.currentResetRound()
		made := r.made
		time.AfterFunc(resetCodeLife, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.made.Equal(made) {
				r.forget()
			}
		})
	}
	// Read after the round: if a setting changes from here on, the code ends.
	values := r.passwords.snapshot()
	saved := false
	if r.file != "" {
		if err := os.WriteFile(r.file, []byte(r.code+"\n"), 0o600); err != nil {
			log.Print("The password reset code could not be saved on the server. Check the free storage.")
		} else {
			saved = true
		}
	}
	if !values.canMailReset() {
		if !saved {
			return errors.New("A code could not be made. Check the free storage on the server.")
		}
		return nil
	}
	if r.mailed {
		return nil
	}
	r.mailed = true
	code := r.code
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := r.send(ctx, values.Alerts, "Ringmeow password reset code",
			"Someone asked to reset the admin password of your Ringmeow Dashboard.\n\n"+
				"Code: "+code+"\n\n"+
				"Enter it on the page where you asked for it, within 15 minutes. It works once.\n\n"+
				"If this was not you, ignore this e-mail: your password stays the same. Never give the code to anyone.\n")
		if err != nil {
			log.Print("The password reset code could not be e-mailed. ", err)
			r.mu.Lock()
			if r.code == code {
				r.mailed = false // asking again tries again
			}
			r.mu.Unlock()
		}
	}()
	return nil
}

var errResetCode = errors.New("That code is wrong or has run out. Check it, or ask for a new one.")

// use replaces the admin password if entered is the code. Two-step
// verification stays as it was.
func (r *passwordReset) use(entered, replacement, confirmation string) error {
	plain := func(s string) string {
		return strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\t", "").Replace(s))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.live() || subtle.ConstantTimeCompare([]byte(plain(entered)), []byte(plain(r.code))) != 1 {
		return errResetCode
	}
	if err := r.passwords.resetAdmin(r.round, replacement, confirmation); err != nil {
		return err // such as a password that is too short: the code still works
	}
	r.forget()
	log.Print("The Dashboard admin password was reset with a one-time code.")
	if values := r.passwords.snapshot(); values.Alerts.mailReady() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			household := ""
			if values.Household.set() {
				household = " The household password still works: change it, or turn it off, under Passwords."
			}
			if err := r.send(ctx, values.Alerts, "Your Ringmeow password was reset",
				"The admin password of your Ringmeow Dashboard was just replaced using a one-time code. Everyone who used the old one was signed out."+household+"\n\n"+
					"If this was not you, reset the password again on the server and check who can read this mailbox.\n"); err != nil {
				log.Print("The e-mail saying that the password was reset could not be sent. ", err)
			}
		}()
	}
	return nil
}

// resetKey changes with the sign-in details and with where codes go. It is
// only compared, in memory, and never saved or shown.
type resetKey struct {
	admin [32]byte // the Argon2 hash
	mfa   [16]byte
	mail  bool
	to    string
}

// A code made before such a change never works again, even if the change is
// undone: turning off reset by e-mail, or moving to another mailbox, also
// ends a code already sent.
func (v passwordValues) resetCredential() resetKey {
	return resetKey{admin: v.Admin, mfa: v.MFAVersion, mail: v.canMailReset(), to: v.Alerts.To}
}

func (p *adminPasswords) currentResetRound() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.resetRound
}

// resetAdmin replaces the admin password without the current one. round is
// resetRound from when the owner's code was made.
func (p *adminPasswords) resetAdmin(round uint64, replacement, confirmation string) error {
	return p.replacePassword("", replacement, confirmation, "", nil, false, func(v passwordValues) bool {
		return !v.AdminSetupPending && p.resetRound == round
	})
}

// registerPasswordReset adds the forgotten password pages. allow limits how
// often codes are asked for and tried, together with signing in.
func registerPasswordReset(mux *http.ServeMux, reset *passwordReset, debian bool, slots chan struct{}, allow func(http.ResponseWriter, *http.Request) bool, show func(w http.ResponseWriter, r *http.Request, status int, message string, view resetView)) {
	page := func(w http.ResponseWriter, r *http.Request, status int, message string, asked bool) {
		show(w, r, status, message, resetView{Asked: asked, Mail: reset.passwords.snapshot().canMailReset(), File: reset.file, Debian: debian})
	}
	mux.HandleFunc("GET /forgot", func(w http.ResponseWriter, r *http.Request) {
		if reset.passwords.setupPending() {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		page(w, r, http.StatusOK, "", r.URL.Query().Get("code") == "1")
	})
	mux.HandleFunc("POST /forgot", func(w http.ResponseWriter, r *http.Request) {
		if reset.passwords.setupPending() {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if !allow(w, r) {
			page(w, r, http.StatusTooManyRequests, "Too many attempts. Try again in a moment.", false)
			return
		}
		if err := reset.ask(); err != nil {
			page(w, r, http.StatusInternalServerError, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/forgot?code=1", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		if reset.passwords.setupPending() {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			page(w, r, http.StatusTooManyRequests, "Try again in a moment.", true)
			return
		}
		if !allow(w, r) {
			page(w, r, http.StatusTooManyRequests, "Too many attempts. Try again in a moment.", true)
			return
		}
		if err := reset.use(r.PostForm.Get("code"), r.PostForm.Get("replacement"), r.PostForm.Get("confirmation")); err != nil {
			if errors.Is(err, errResetCode) {
				if remote, parseErr := netip.ParseAddrPort(r.RemoteAddr); parseErr == nil {
					// The same words as a wrong password, for Fail2Ban.
					log.Printf("Ringmeow Dashboard authentication failed from %s", remote.Addr().Unmap().WithZone("")) // #nosec G706 -- a parsed IP address, which cannot contain line breaks
				}
			}
			page(w, r, http.StatusBadRequest, err.Error(), true)
			return
		}
		http.Redirect(w, r, "/login?reset=1", http.StatusSeeOther)
	})
}
