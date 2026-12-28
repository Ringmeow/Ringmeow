package main

import (
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strconv"
	"sync"
	"time"
)

func adminSessionCookie(r *http.Request) string {
	if r.TLS != nil {
		return "__Host-ringmeow-admin"
	}
	return "ringmeow-admin-http"
}

func adminCertificate(r *http.Request) [32]byte {
	if r.TLS != nil && len(r.TLS.VerifiedChains) != 0 {
		return sha256.Sum256(r.TLS.VerifiedChains[0][0].Raw)
	}
	return [32]byte{}
}

// A Dashboard session ends 8 hours after signing in, or after 30 minutes
// without the admin doing anything, whichever comes first.
const (
	adminSessionLifetime = 8 * time.Hour
	adminSessionIdle     = 30 * time.Minute
)

// sessionNow is the clock for sessions; tests move it on.
var sessionNow = time.Now

type adminSession struct {
	certificate [32]byte
	password    [32]byte
	expires     time.Time
	lastActive  time.Time // the admin's own last request, not a page refreshing itself
	mfaKey      []byte
	mfaExpires  time.Time
}

// live reports whether the session has neither reached its 8 hours nor been
// left alone for 30 minutes.
func (session adminSession) live(now time.Time) bool {
	return session.expires.After(now) && session.lastActive.Add(adminSessionIdle).After(now)
}

// adminActivity reports whether a request is the admin doing something.
// Requests a page makes by itself to refresh what it shows are not, so a
// Dashboard left open still signs out after 30 minutes.
func adminActivity(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return true
	}
	switch r.URL.Path {
	case "/status", "/qr", "/mfa/qr":
		return false
	}
	return true
}

type adminSessions struct {
	mu     sync.Mutex
	active map[string]adminSession
}

func (s *adminSessions) create(w http.ResponseWriter, r *http.Request, password [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := sessionNow()
	for key, session := range s.active {
		if !session.live(now) || session.password != password {
			delete(s.active, key)
		}
	}
	if cookie, err := r.Cookie(adminSessionCookie(r)); err == nil {
		delete(s.active, cookie.Value)
	}
	if len(s.active) >= 64 {
		return false
	}
	key := rand.Text()
	s.active[key] = adminSession{certificate: adminCertificate(r), password: password, expires: now.Add(adminSessionLifetime), lastActive: now}
	http.SetCookie(w, &http.Cookie{Name: adminSessionCookie(r), Value: key, Path: "/", Secure: r.TLS != nil, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(adminSessionLifetime.Seconds())}) // #nosec G124 -- HttpOnly and SameSite Strict; Secure whenever the Dashboard uses HTTPS (plain HTTP is a home-network option)
	return true
}

// authorized reports whether r belongs to a live session for password.
// active says the request is the admin doing something (see adminActivity),
// which restarts the 30 minutes; it never extends the 8 hours.
func (s *adminSessions) authorized(r *http.Request, password [32]byte, active bool) bool {
	cookie, err := r.Cookie(adminSessionCookie(r))
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.active[cookie.Value]
	if !ok {
		return false
	}
	now := sessionNow()
	if !session.live(now) || session.password != password {
		delete(s.active, cookie.Value)
		return false
	}
	if session.certificate != adminCertificate(r) {
		return false
	}
	if active {
		session.lastActive = now
		s.active[cookie.Value] = session
	}
	return true
}

// touch restarts the 30 minutes for r's session, once r has passed every
// check (signed in, same origin, form token), so a refused request never
// counts as the admin doing something. It reports false, reviving nothing,
// if the session ran out while the request was arriving.
func (s *adminSessions) touch(r *http.Request) bool {
	cookie, err := r.Cookie(adminSessionCookie(r))
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.active[cookie.Value]
	now := sessionNow()
	if !ok || !session.live(now) {
		return false
	}
	if at := activityTime(r, now); at.After(session.lastActive) {
		session.lastActive = at
		s.active[cookie.Value] = session
	}
	return true
}

// activityTime is when the admin last used the Dashboard, as r tells it.
// The activity signal goes at most once a minute, so the Dashboard sends
// input made since the last one a little later, with "ago": how many
// milliseconds before sending it happened. The 30 minutes then run from
// that input, not from when the signal arrived (CodeRabbit, PR #18). It can
// only be earlier than now, by at most the idle limit, and touch never moves
// the time back, so it cannot keep a session longer than real use would.
// Any other request, or a missing or malformed "ago", counts as now.
func activityTime(r *http.Request, now time.Time) time.Time {
	if r.Method != http.MethodPost || r.URL.Path != "/activity" {
		return now
	}
	ago, err := strconv.ParseInt(r.PostForm.Get("ago"), 10, 64)
	if err != nil || ago <= 0 {
		return now
	}
	if ago > adminSessionIdle.Milliseconds() {
		ago = adminSessionIdle.Milliseconds()
	}
	return now.Add(-time.Duration(ago) * time.Millisecond)
}

func (s *adminSessions) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(adminSessionCookie(r)); err == nil {
		s.mu.Lock()
		delete(s.active, cookie.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: adminSessionCookie(r), Path: "/", Secure: r.TLS != nil, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1}) // #nosec G124 -- removes the cookie; same attributes as when it was set
}

// logoutAll signs out every browser, r's included. The Log out button does
// this (John, 2026-12-28), so a Dashboard left open elsewhere is closed too.
func (s *adminSessions) logoutAll(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	clear(s.active)
	s.mu.Unlock()
	s.logout(w, r)
}

// mfaSecret keeps unconfirmed enrollment material in the signing-in browser's
// session for ten minutes. Restarting or signing out discards it.
func (s *adminSessions) mfaSecret(r *http.Request, credential [32]byte, start bool) []byte {
	cookie, err := r.Cookie(adminSessionCookie(r))
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.active[cookie.Value]
	now := sessionNow()
	if !ok || !session.live(now) || session.password != credential ||
		session.certificate != adminCertificate(r) {
		return nil
	}
	if start {
		session.mfaKey = make([]byte, 20)
		if _, err := rand.Read(session.mfaKey); err != nil {
			return nil
		}
		session.mfaExpires = now.Add(10 * time.Minute)
		s.active[cookie.Value] = session
	}
	if !session.mfaExpires.After(now) {
		return nil
	}
	return session.mfaKey
}
