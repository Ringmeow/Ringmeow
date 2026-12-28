package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- authenticator app codes (TOTP, RFC 6238) use HMAC-SHA1
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
	"golang.org/x/time/rate"
)

type adminMFA struct {
	Secret   []byte
	LastStep int64
	Recovery [][32]byte
}

func totp(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 15
	value := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1000000)
}

func (m adminMFA) consume(code string, now time.Time) (adminMFA, bool) {
	code = strings.TrimSpace(code)
	if len(code) == 6 {
		step := now.Unix() / 30
		for _, candidate := range []int64{step, step - 1, step + 1} {
			if candidate > m.LastStep && subtle.ConstantTimeCompare([]byte(totp(m.Secret, candidate)), []byte(code)) == 1 {
				m.LastStep = candidate
				return m, true
			}
		}
	}
	code = strings.ToLower(strings.ReplaceAll(code, "-", ""))
	if len(code) == 32 {
		hash := sha256.Sum256([]byte(code))
		for i, recovery := range m.Recovery {
			if subtle.ConstantTimeCompare(hash[:], recovery[:]) == 1 {
				m.Recovery = append(append([][32]byte(nil), m.Recovery[:i]...), m.Recovery[i+1:]...)
				return m, true
			}
		}
	}
	return m, false
}

func (v passwordValues) sessionCredential() [32]byte {
	return sha256.Sum256(append(v.Admin[:len(v.Admin):len(v.Admin)], v.MFAVersion[:]...))
}

var (
	errInvalidAdminPassword = errors.New("The admin password is incorrect.")
	errInvalidPassword      = errors.New("That password is incorrect.")
	errInvalidAdminCode     = errors.New("Enter a fresh authenticator code or an unused recovery code.")
)

func (p *adminPasswords) authenticate(ctx context.Context, password, code string) (passwordValues, error) {
	values := p.snapshot()
	if !values.matchesAdmin(password) {
		return passwordValues{}, errInvalidAdminPassword
	}
	p.mu.Lock()
	defer p.unlock()
	current := p.values
	if current.sessionCredential() != values.sessionCredential() {
		return passwordValues{}, errors.New("Sign-in settings changed. Try again.")
	}
	if len(current.MFA.Secret) == 0 {
		return current, nil
	}
	mfa, valid := current.MFA.consume(code, time.Now())
	if !valid {
		return passwordValues{}, errInvalidAdminCode
	}
	current.MFA = mfa
	if err := p.persist(ctx, current); err != nil {
		return passwordValues{}, errors.New("Could not verify the sign-in code. Try again.")
	}
	p.values = current
	return current, nil
}

func (p *adminPasswords) configureMFA(ctx context.Context, expected [32]byte, password, code string, secret []byte) ([]string, error) {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	if next.sessionCredential() != expected || !next.matchesAdmin(password) {
		return nil, errors.New("The current admin password is incorrect or the sign-in settings changed.")
	}
	var codes []string
	if len(secret) != 0 {
		if len(next.MFA.Secret) != 0 {
			return nil, errors.New("Two-step verification is already enabled.")
		}
		mfa, valid := (adminMFA{Secret: secret}).consume(code, time.Now())
		if !valid {
			return nil, errors.New("Enter the current code from your authenticator.")
		}
		for range 8 {
			var raw [16]byte
			if _, err := rand.Read(raw[:]); err != nil {
				return nil, errors.New("Could not generate recovery codes.")
			}
			encoded := hex.EncodeToString(raw[:])
			mfa.Recovery = append(mfa.Recovery, sha256.Sum256([]byte(encoded)))
			codes = append(codes, encoded[:8]+"-"+encoded[8:16]+"-"+encoded[16:24]+"-"+encoded[24:])
		}
		next.MFA = mfa
	} else {
		if len(next.MFA.Secret) == 0 {
			return nil, errors.New("Two-step verification is already disabled.")
		}
		if _, valid := next.MFA.consume(code, time.Now()); !valid {
			return nil, errors.New("Enter a fresh authenticator code or an unused recovery code.")
		}
		next.MFA = adminMFA{}
	}
	if _, err := rand.Read(next.MFAVersion[:]); err != nil {
		return nil, errors.New("Could not update the sign-in settings.")
	}
	if err := p.persist(ctx, next); err != nil {
		return nil, errors.New("Could not save the sign-in settings.")
	}
	p.values = next
	return codes, nil
}

type mfaPage struct {
	Token    string
	Enabled  bool
	SetupKey string
	Codes    []string
	Message  string
}

func registerMFA(mux *http.ServeMux, passwords *adminPasswords, sessions *adminSessions, token string) {
	render := func(w http.ResponseWriter, r *http.Request, status int, message string, codes []string) {
		current := passwords.snapshot()
		secret := sessions.mfaSecret(r, current.sessionCredential(), false)
		key := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = mfaTemplate.Execute(w, mfaPage{Token: token, Enabled: len(current.MFA.Secret) != 0, SetupKey: key, Codes: codes, Message: message})
	}
	mux.HandleFunc("GET /mfa", func(w http.ResponseWriter, r *http.Request) {
		render(w, r, 200, "", nil)
	})
	mux.HandleFunc("GET /mfa/qr", func(w http.ResponseWriter, r *http.Request) {
		secret := sessions.mfaSecret(r, passwords.snapshot().sessionCredential(), false)
		if len(secret) == 0 {
			http.NotFound(w, r)
			return
		}
		key := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
		image, err := qrcode.Encode("otpauth://totp/Ringmeow:admin?issuer=Ringmeow&secret="+key, qrcode.Medium, 240)
		if err != nil {
			http.Error(w, "Could not generate the setup QR code.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(image)
	})
	changeLimit := rate.NewLimiter(rate.Every(12*time.Second), 5)
	mux.HandleFunc("POST /mfa", func(w http.ResponseWriter, r *http.Request) {
		current := passwords.snapshot()
		auth := current.sessionCredential()
		if !sessions.authorized(r, auth, true) {
			http.Error(w, "Sign in to Ringmeow again.", http.StatusUnauthorized)
			return
		}
		var secret []byte
		switch r.PostForm.Get("action") {
		case "start":
			if len(current.MFA.Secret) == 0 {
				sessions.mfaSecret(r, auth, true)
			}
			http.Redirect(w, r, "/mfa", http.StatusSeeOther)
			return
		case "enable":
			secret = sessions.mfaSecret(r, auth, false)
			if len(secret) == 0 {
				render(w, r, 400, "Setup expired. Start again to get a new QR code.", nil)
				return
			}
		case "disable":
		default:
			render(w, r, 400, "Choose a two-step verification action.", nil)
			return
		}
		if !changeLimit.Allow() {
			render(w, r, 429, "Too many attempts. Try again in a moment.", nil)
			return
		}
		codes, err := passwords.configureMFA(r.Context(), auth, r.PostForm.Get("password"), r.PostForm.Get("code"), secret)
		if err != nil {
			render(w, r, 400, err.Error(), nil)
			return
		}
		sessions.logout(w, r)
		if len(codes) == 0 {
			http.Redirect(w, r, "/login?mfa=disabled", http.StatusSeeOther)
			return
		}
		render(w, r, 200, "", codes)
	})
}
