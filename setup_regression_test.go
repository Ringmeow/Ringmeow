package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestLinuxSetupSingleWinner(t *testing.T) {
	for _, kind := range []string{"deb", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("aa", 32))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const initial = "legacy local initial credential"
			p, err := loadAdminPasswordsForSetup(t.Context(), db, "", "6001", initial, "distinct initial SIP password", kind != "legacy")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "legacy" {
				p.beginSetup(initial, filepath.Join(dir, "admin-setup-code"))
			}
			server := (&pairing{restart: func() {}}).dashboardHandler(p, nil, nil, nil, dashboardConnection{localAdmin: true, backup: &backupManager{}})
			page := httptest.NewRecorder()
			server.ServeHTTP(page, httptest.NewRequest("GET", "/login", nil))
			body := page.Body.String()
			for _, text := range []string{"Welcome to WhatsSIP", "Set up WhatsSIP in your browser.", "New installation", "Restore from backup"} {
				if !strings.Contains(body, text) {
					t.Fatal(text)
				}
			}
			if strings.Contains(body, "setup-code") {
				t.Fatal("Linux setup requested a code")
			}
			token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(body)[1]
			replies := make(chan int, 2)
			for _, password := range []string{"first browser long password", "second browser long password"} {
				go func() {
					form := url.Values{"token": {token}, "replacement": {password}, "confirmation": {password}}
					req := httptest.NewRequest("POST", "https://localhost/login", strings.NewReader(form.Encode()))
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					w := httptest.NewRecorder()
					server.ServeHTTP(w, req)
					replies <- w.Code
				}()
			}
			wins := 0
			for range 2 {
				if <-replies == http.StatusSeeOther {
					wins++
				}
			}
			if wins != 1 || p.setupPending() {
				t.Fatal("expected exactly one enrollment")
			}
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest("POST", "https://localhost/restore?setup=restore", nil))
			if w.Code != 401 {
				t.Fatal("setup restore left open")
			}
		})
	}
}

func TestQueueOfflineUpdate(t *testing.T) {
	root := t.TempDir()
	for _, complete := range []bool{false, true, true} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for _, name := range []string{"candidate.deb", "candidate.deb.sigstore.json", "previous.deb", "previous.deb.sigstore.json"} {
			if !complete && name == "previous.deb" {
				continue
			}
			part, _ := form.CreateFormFile(name, "../../ignored")
			part.Write([]byte(name))
		}
		form.Close()
		r := httptest.NewRequest("POST", "/updates/local", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		_, prior := os.Stat(filepath.Join(root, "local-update"))
		err := queueLocalUpdate(r, root)
		if (err == nil) != (complete && prior != nil) {
			t.Fatal("invalid queue state", err)
		}
	}
}
