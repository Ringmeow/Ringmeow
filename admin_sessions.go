package main

import (
	"crypto/rand"
	"crypto/sha256"
	"net/http"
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

const adminSessionLifetime = 8 * time.Hour

type adminSession struct {
	certificate [32]byte
	password    [32]byte
	expires     time.Time
	mfaKey      []byte
	mfaExpires  time.Time
}

type adminSessions struct {
	mu     sync.Mutex
	active map[string]adminSession
}

func (s *adminSessions) create(w http.ResponseWriter, r *http.Request, password [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, session := range s.active {
		if !session.expires.After(now) || session.password != password {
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
	s.active[key] = adminSession{certificate: adminCertificate(r), password: password, expires: now.Add(adminSessionLifetime)}
	http.SetCookie(w, &http.Cookie{Name: adminSessionCookie(r), Value: key, Path: "/", Secure: r.TLS != nil, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(adminSessionLifetime.Seconds())}) // #nosec G124 -- HttpOnly and SameSite Strict; Secure whenever the Dashboard uses HTTPS (plain HTTP is a home-network option)
	return true
}

func (s *adminSessions) authorized(r *http.Request, password [32]byte) bool {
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
	if !session.expires.After(time.Now()) || session.password != password {
		delete(s.active, cookie.Value)
		return false
	}
	return session.certificate == adminCertificate(r)
}

func (s *adminSessions) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(adminSessionCookie(r)); err == nil {
		s.mu.Lock()
		delete(s.active, cookie.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: adminSessionCookie(r), Path: "/", Secure: r.TLS != nil, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1}) // #nosec G124 -- removes the cookie; same attributes as when it was set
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
	now := time.Now()
	if !ok || !session.expires.After(now) || session.password != credential ||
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
