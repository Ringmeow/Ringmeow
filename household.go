package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"

	"golang.org/x/crypto/argon2"
)

// The household password lets others in the home use the Dashboard without
// the admin password. It opens the main page and the pages ticked for the
// simple view, and nothing else: Ringmeow leaves the other pages out and
// refuses their forms, whatever link or tool is used. Two-step verification
// is for the admin only.
type householdPassword struct {
	Hash []byte `json:",omitempty"`
	Salt []byte `json:",omitempty"`
}

func (h householdPassword) set() bool { return len(h.Hash) != 0 }

func (h householdPassword) matches(input string) bool {
	return h.set() && len(input) <= 128 && subtle.ConstantTimeCompare(argon2.IDKey([]byte(input), h.Salt, 2, adminArgon2Memory, 1, 32), h.Hash) == 1
}

// credential is what a household session was made for. The salt is made anew
// with every password, so a new one, or none, signs the household out.
func (h householdPassword) credential() [32]byte {
	return sha256.Sum256(append([]byte("household"), h.Salt...))
}

func newHouseholdPassword(input string) (householdPassword, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return householdPassword{}, errors.New("The household password could not be saved. Try again.")
	}
	return householdPassword{Hash: argon2.IDKey([]byte(input), salt, 2, adminArgon2Memory, 1, 32), Salt: salt}, nil
}

// householdKey marks, in a request's context, that it is from someone signed
// in with the household password.
type householdKey struct{}

func forHousehold(r *http.Request) bool { return r.Context().Value(householdKey{}) != nil }

func asHousehold(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), householdKey{}, true))
}

// everyday is the menu the household has.
func (m menuSettings) everyday() menuSettings {
	open := menuSettings{Simple: true, Chosen: true}
	for _, page := range menuPages {
		if m.Shows(page.ID) {
			open.Pages = append(open.Pages, page.ID)
		}
	}
	return open
}

// routePages says which page each request belongs to, "" for the main page.
// A request that is not here is for the admin only, so a new one is closed
// until it is added.
var routePages = map[string]string{
	"GET /": "", "GET /status": "", "POST /activity": "", "POST /logout": "", "POST /test-ring": "",
	"GET /dashboard.js":    "",
	"POST /calls/clear":    "call-history",
	"POST /voicemail":      "voicemail",
	"GET /voicemail/audio": "voicemail", "GET /voicemail/greeting": "voicemail", "POST /voicemail/message": "voicemail", "POST /voicemail/greeting": "voicemail",
	"POST /callers":         "callers",
	"POST /blocked-callers": "callers", "POST /call-policy": "callers",
	"GET /qr":    "pairing",
	"POST /pair": "pairing", "POST /pair/cancel": "pairing", "POST /accounts": "pairing", "POST /unpair": "pairing",
	"POST /account-sip": "pairing", "POST /account-recovery": "pairing", "POST /account-callers": "pairing", "POST /account-name": "pairing",
	"POST /outgoing":    "outgoing",
	"POST /alerts":      "alerts",
	"POST /webhook":     "webhook",
	"POST /sip-devices": "sip-setup", "POST /sip-devices/add-phone": "sip-setup", "POST /sip-devices/remove": "sip-setup", "POST /sip-devices/test-ring": "sip-setup",
	"POST /sip-device-name": "sip-setup", "POST /shared-line": "sip-setup",
	"POST /phones/add": "sip-setup", "POST /phones/remove": "sip-setup", "POST /phones/rename": "sip-setup", "POST /phones/all": "sip-setup", "POST /phones/extension": "sip-setup",
	"POST /phones/rings": "pairing", "POST /phones/calls-from": "outgoing",
	"POST /password": "passwords", "POST /password-reset": "passwords", "POST /household": "passwords",
	"POST /ports":         "connection",
	"POST /updates/check": "updates", "POST /updates/install": "updates", "POST /updates/local": "updates", "POST /updates/settings": "updates",
	"POST /backup": "backup", "POST /restore": "backup", "POST /factory-reset": "backup",
	"POST /restart": "system", "POST /system/power": "system",
	"POST /log/clear": "log",
}

// opens reports whether the household may make a request. scope is whose Do
// Not Disturb it is about.
func (m menuSettings) opens(method, path, scope string) bool {
	page, known := routePages[method+" "+path]
	if method == http.MethodPost && path == "/dnd" {
		page, known = "dnd-all", true
		if scope != "all" { // one account's own schedule
			page = "pairing"
		}
	}
	return known && (page == "" || m.Shows(page))
}

const errAdminOnly = "This page is for the admin. Sign in with the admin password to open it."

func registerHousehold(mux *http.ServeMux, passwords *adminPasswords, render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	mux.HandleFunc("POST /household", func(w http.ResponseWriter, r *http.Request) {
		values := passwords.snapshot()
		if !values.matchesAdmin(r.PostForm.Get("password")) {
			render(w, r, http.StatusBadRequest, "The current admin password is incorrect.", false)
			return
		}
		var next householdPassword
		message := "The household password is off, and everyone who used it is signed out."
		if r.PostForm.Get("action") != "off" {
			chosen := r.PostForm.Get("household")
			fault := ""
			switch {
			case chosen != r.PostForm.Get("confirm-household"):
				fault = "The new passwords do not match."
			case len(chosen) < 12 || !plainPassword(chosen):
				fault = "Use 12 to 128 characters without leading or trailing spaces."
			case values.matchesAdmin(chosen) || sha256.Sum256([]byte(chosen)) == values.SIPFingerprint:
				fault = "Choose a password that is not used for anything else in Ringmeow."
			}
			if fault != "" {
				render(w, r, http.StatusBadRequest, fault, false)
				return
			}
			var err error
			if next, err = newHouseholdPassword(chosen); err != nil {
				render(w, r, http.StatusInternalServerError, err.Error(), false)
				return
			}
			message = "The household password is saved. Whoever signs in with it sees the main page and the pages ticked under Choose pages."
		}
		if err := passwords.update(r.Context(), func(v *passwordValues) { v.Household = next }); err != nil {
			render(w, r, http.StatusInternalServerError, "The household password could not be saved. Try again.", false)
			return
		}
		render(w, r, http.StatusOK, message, false)
	})
}
