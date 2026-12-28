package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLogOutSignsOutEveryBrowser(t *testing.T) {
	sessions := adminSessions{active: make(map[string]adminSession)}
	password := [32]byte{1}
	signIn := func() *http.Request {
		t.Helper()
		w := httptest.NewRecorder()
		if !sessions.create(w, httptest.NewRequest("POST", "/login", nil), password) {
			t.Fatal("could not sign in")
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(w.Result().Cookies()[0])
		return r
	}
	phone, laptop := signIn(), signIn()
	if !sessions.authorized(phone, password, false) || !sessions.authorized(laptop, password, false) {
		t.Fatal("not signed in")
	}
	w := httptest.NewRecorder()
	sessions.logoutAll(w, phone)
	if sessions.authorized(phone, password, false) || sessions.authorized(laptop, password, false) || sessions.touch(laptop) {
		t.Fatal("a browser is still signed in")
	}
	if cookies := w.Result().Cookies(); len(cookies) != 1 || cookies[0].MaxAge != -1 {
		t.Fatal("this browser keeps its cookie:", cookies)
	}
	if again := signIn(); !sessions.authorized(again, password, false) {
		t.Fatal("cannot sign in again")
	}
}
