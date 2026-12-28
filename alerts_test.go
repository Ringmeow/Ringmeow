package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAlertSettingsValidation(t *testing.T) {
	good := alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "SMTP.Example.com", Port: 587, Security: "starttls", Username: "sender@example.com", Password: "app password", Minutes: 10}
	checked, err := good.validate()
	if err != nil || checked.Host != "smtp.example.com" {
		t.Fatalf("valid settings rejected: %v", err)
	}
	for name, change := range map[string]func(*alertSettings){
		"header injection":    func(s *alertSettings) { s.To = "owner@example.com\r\nBcc: someone@example.com" },
		"display name":        func(s *alertSettings) { s.From = "Owner <owner@example.com>" },
		"bad host":            func(s *alertSettings) { s.Host = "smtp.example.com:25" },
		"bad port":            func(s *alertSettings) { s.Port = 0 },
		"plain connection":    func(s *alertSettings) { s.Security = "none" },
		"password line break": func(s *alertSettings) { s.Password = "a\nb" },
		"password, no user":   func(s *alertSettings) { s.Username = "" },
		"unlisted delay":      func(s *alertSettings) { s.Minutes = 1 },
	} {
		candidate := good
		change(&candidate)
		if _, err := candidate.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if off, err := (alertSettings{Port: 587, Security: "starttls", Minutes: 10}).validate(); err != nil || off.ready() {
		t.Fatal("turning alerts off without e-mail details must be allowed")
	}
}

func TestAlertRingLength(t *testing.T) {
	for _, seconds := range []int{0, 15, 30, 45, 60} {
		if _, err := (alertSettings{Ring: true, Minutes: 10, RingSeconds: seconds}).validate(); err != nil {
			t.Errorf("%d seconds refused: %v", seconds, err)
		}
	}
	for _, seconds := range []int{-1, 5, 20, 61, 3600} {
		if _, err := (alertSettings{Ring: true, Minutes: 10, RingSeconds: seconds}).validate(); err == nil {
			t.Errorf("%d seconds accepted", seconds)
		}
	}
	kept, err := (alertSettings{Ring: true, Minutes: 10, RingSeconds: 45}).validate()
	if err != nil || kept.RingSeconds != 45 || kept.ringDuration() != 45*time.Second {
		t.Fatalf("ring length not kept: %+v, %v", kept, err)
	}
	if (alertSettings{}).ringDuration() != 30*time.Second {
		t.Fatal("settings saved before this option must keep ringing for 30 seconds")
	}
	var buf bytes.Buffer
	view := dashboardView{Version: "test", DNDOverview: "Off", Alerts: alertSettings{Ring: true, Minutes: 10, RingSeconds: 45}, AlertDelays: alertDelays, AlertRingLengths: alertRingLengths}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `<option value="45" selected>45 seconds</option>`) {
		t.Fatal("saved ring length not shown")
	}
}

func TestSavedAlertPasswordStaysWithItsServer(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for alert settings test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for alert test")
	if err != nil {
		t.Fatal(err)
	}
	settings := alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Username: "sender@example.com", Password: "app password", Minutes: 5}
	if p.saveAlerts(t.Context(), settings, "wrong admin password") == nil {
		t.Fatal("alert settings saved without the admin password")
	}
	if err := p.saveAlerts(t.Context(), settings, admin); err != nil {
		t.Fatal(err)
	}
	settings.Password = ""
	if err := p.saveAlerts(t.Context(), settings, admin); err != nil || p.snapshot().Alerts.Password != "app password" {
		t.Fatal("a blank password must keep the saved password for the same server")
	}
	settings.Host = "smtp.other.example"
	if err := p.saveAlerts(t.Context(), settings, admin); !errors.Is(err, errAlertPasswordNeeded) {
		t.Fatalf("a different server must ask for the password again, got %v", err)
	}
	if kept := p.snapshot().Alerts; kept.Host != "smtp.example.com" || kept.Password != "app password" {
		t.Fatalf("asking for the password must leave the saved settings alone: %+v", kept)
	}
	otherUser := settings
	otherUser.Host, otherUser.Username = "SMTP.example.com ", "someone@example.com"
	if err := p.saveAlerts(t.Context(), otherUser, admin); !errors.Is(err, errAlertPasswordNeeded) {
		t.Fatalf("a different username must ask for the password again, got %v", err)
	}
	noLogin := settings
	noLogin.Username = ""
	if err := p.saveAlerts(t.Context(), noLogin, admin); err != nil || p.snapshot().Alerts.Password != "" {
		t.Fatalf("a server without a login needs no password: %v", err)
	}
	settings.Password = "other password"
	if err := p.saveAlerts(t.Context(), settings, admin); err != nil || p.snapshot().Alerts.Password != "other password" {
		t.Fatalf("the new server's password was not saved: %v", err)
	}
	restored, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil || restored.snapshot().Alerts.Host != "smtp.other.example" {
		t.Fatal("alert settings were not kept in the encrypted database")
	}
}

func TestLinkWatchSendsOneAlertPerOutage(t *testing.T) {
	var sent []string
	fail := false
	watch := &linkWatch{send: func(_ context.Context, _ alertSettings, subject, _ string) error {
		if fail {
			return errors.New("mail server unavailable")
		}
		sent = append(sent, subject)
		return nil
	}}
	settings := alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 587, Security: "starttls", Minutes: 10}
	offline := func(minutes int) []linkSample {
		return []linkSample{{id: "a", label: "Home (+447700900100)", status: liveStatus{WhatsApp: "Reconnecting", LinkWarning: true, OfflineSince: "08:00"}, offline: time.Duration(minutes) * time.Minute}}
	}
	connected := []linkSample{{id: "a", label: "Home (+447700900100)", status: liveStatus{WhatsApp: "Connected"}}}
	ctx := t.Context()
	watch.check(ctx, settings, offline(5))
	if len(sent) != 0 {
		t.Fatal("alert sent before the chosen delay")
	}
	fail = true
	watch.check(ctx, settings, offline(10))
	fail = false
	if len(sent) != 0 {
		t.Fatal("unexpected message")
	}
	watch.check(ctx, settings, offline(11))
	watch.check(ctx, settings, offline(12))
	if len(sent) != 1 || sent[0] != "Ringmeow: Home (+447700900100) is disconnected from WhatsApp" {
		t.Fatalf("expected exactly one disconnect alert after a failed attempt, got %q", sent)
	}
	watch.check(ctx, settings, connected)
	watch.check(ctx, settings, connected)
	if len(sent) != 2 || sent[1] != "Ringmeow: Home (+447700900100) is connected again" {
		t.Fatalf("expected one reconnect message, got %q", sent)
	}
	settings.Enabled = false
	watch.check(ctx, settings, offline(60))
	if len(sent) != 2 {
		t.Fatal("alert sent while e-mail alerts are off")
	}
}

// A "connected again" e-mail that fails is tried again, and every failing
// e-mail is given up after alertMailTries checks.
func TestLinkWatchRetriesRecoveryAndGivesUp(t *testing.T) {
	var sent []string
	failures := 0
	watch := &linkWatch{send: func(_ context.Context, _ alertSettings, subject, _ string) error {
		if failures > 0 {
			failures--
			return errors.New("mail server unavailable")
		}
		sent = append(sent, subject)
		return nil
	}}
	settings := alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 587, Security: "starttls", Minutes: 5}
	offline := []linkSample{{id: "a", label: "Home", status: liveStatus{WhatsApp: "Reconnecting", LinkWarning: true}, offline: time.Hour}}
	connected := []linkSample{{id: "a", label: "Home", status: liveStatus{WhatsApp: "Connected"}}}
	ctx := t.Context()

	watch.check(ctx, settings, offline)
	failures = 2
	watch.check(ctx, settings, connected)
	watch.check(ctx, settings, connected)
	watch.check(ctx, settings, connected)
	watch.check(ctx, settings, connected)
	if want := []string{"Ringmeow: Home is disconnected from WhatsApp", "Ringmeow: Home is connected again"}; !slices.Equal(sent, want) {
		t.Fatalf("after a transient failure: %q, want %q", sent, want)
	}

	// Down again before the "connected again" e-mail could go: it is dropped.
	sent = nil
	watch.check(ctx, settings, offline)
	failures = 1
	watch.check(ctx, settings, connected)
	failures = 100
	watch.check(ctx, settings, offline) // still failing: the next disconnect e-mail is tried
	failures = 0
	watch.check(ctx, settings, offline)
	// One "disconnected" e-mail for each of the two outages, and no stale "connected again".
	if want := []string{"Ringmeow: Home is disconnected from WhatsApp", "Ringmeow: Home is disconnected from WhatsApp"}; !slices.Equal(sent, want) {
		t.Fatalf("stale reconnect e-mail: %q, want %q", sent, want)
	}

	// A mail server that never works: alertMailTries tries, then nothing more.
	watch = &linkWatch{send: watch.send}
	sent, failures = nil, 1000
	for range alertMailTries + 5 {
		watch.check(ctx, settings, offline)
	}
	if tried := 1000 - failures; tried != alertMailTries {
		t.Fatalf("disconnect e-mail tried %d times, want %d", tried, alertMailTries)
	}
	failures = 0
	watch.check(ctx, settings, connected)
	if len(sent) != 0 {
		t.Fatalf("a reconnect e-mail was sent although no disconnect e-mail went out: %q", sent)
	}
	// The next outage gets its full number of tries again.
	failures = alertMailTries - 1
	for range alertMailTries {
		watch.check(ctx, settings, offline)
	}
	if want := []string{"Ringmeow: Home is disconnected from WhatsApp"}; !slices.Equal(sent, want) {
		t.Fatalf("next outage after giving up: %q, want %q", sent, want)
	}
}

type fakeMailServer struct {
	mu        sync.Mutex
	listener  net.Listener
	tlsConfig *tls.Config
	implicit  bool
	starttls  bool
	log       []string
	message   string
}

func (f *fakeMailServer) record(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, line)
}

func (f *fakeMailServer) serve(conn net.Conn) {
	defer conn.Close()
	secure := f.implicit
	if f.implicit {
		conn = tls.Server(conn, f.tlsConfig)
	}
	reader, writer := bufio.NewReader(conn), conn
	reply := func(text string) { _, _ = writer.Write([]byte(text + "\r\n")) }
	reply("220 mail.test ESMTP")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		command := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		f.record(command + " secure=" + strconv.FormatBool(secure))
		switch command {
		case "EHLO":
			if f.starttls && !secure {
				reply("250-mail.test\r\n250 STARTTLS")
			} else {
				reply("250-mail.test\r\n250 AUTH PLAIN")
			}
		case "STARTTLS":
			reply("220 ready")
			tlsConn := tls.Server(conn, f.tlsConfig)
			if tlsConn.Handshake() != nil {
				return
			}
			conn, secure = tlsConn, true
			reader, writer = bufio.NewReader(conn), conn
		case "AUTH":
			reply("235 accepted")
		case "MAIL", "RCPT":
			reply("250 ok")
		case "DATA":
			reply("354 go ahead")
			var body strings.Builder
			for {
				data, err := reader.ReadString('\n')
				if err != nil || data == ".\r\n" {
					break
				}
				body.WriteString(data)
			}
			f.mu.Lock()
			f.message = body.String()
			f.mu.Unlock()
			reply("250 queued")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

func startFakeMailServer(t *testing.T, implicit, starttls bool) (*fakeMailServer, int) {
	t.Helper()
	certificate := httptest.NewUnstartedServer(http.NotFoundHandler())
	certificate.StartTLS()
	t.Cleanup(certificate.Close)
	pool := x509.NewCertPool()
	pool.AddCert(certificate.Certificate())
	previous := alertRootCAs
	alertRootCAs = pool
	t.Cleanup(func() { alertRootCAs = previous })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	server := &fakeMailServer{listener: listener, tlsConfig: certificate.TLS, implicit: implicit, starttls: starttls}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return server, listener.Addr().(*net.TCPAddr).Port
}

func TestAlertEmailIsSentOnlyOverEncryptedConnections(t *testing.T) {
	// The httptest certificate is issued for "example.com".
	for _, tc := range []struct {
		name               string
		security           string
		implicit, starttls bool
		wantErr            bool
	}{
		{"STARTTLS", "starttls", false, true, false},
		{"TLS", "tls", true, false, false},
		{"server without STARTTLS", "starttls", false, false, true},
		// Modes that only a damaged or edited database could hold: never connect.
		{"unknown mode from a restored database", "none", false, false, true},
		{"empty mode from a restored database", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, port := startFakeMailServer(t, tc.implicit, tc.starttls)
			settings := alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "example.com", Port: port, Security: tc.security, Username: "sender@example.com", Password: "app password", Minutes: 10}
			previous := alertDial
			dialled := false
			alertDial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				dialled = true
				return (&net.Dialer{}).DialContext(ctx, network, server.listener.Addr().String())
			}
			defer func() { alertDial = previous }()
			err := sendAlertEmail(t.Context(), settings, "Ringmeow: test e-mail", "Café line one\nline two")
			server.mu.Lock()
			defer server.mu.Unlock()
			for _, line := range server.log {
				if strings.HasPrefix(line, "AUTH ") && line != "AUTH secure=true" {
					t.Fatal("password sent over an unencrypted connection")
				}
			}
			if tc.wantErr {
				if err == nil {
					t.Fatal("sent without encryption")
				}
				if tc.security != "starttls" && tc.security != "tls" && dialled {
					t.Fatal("connected to the mail server with an unknown security mode")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []string{"From: Ringmeow <sender@example.com>\r\n", "To: <owner@example.com>\r\n", "Subject: Ringmeow: test e-mail\r\n", "Caf=C3=A9 line one\r\nline two"} {
				if !strings.Contains(server.message, part) {
					t.Errorf("message missing %q:\n%s", part, server.message)
				}
			}
		})
	}
}

func TestDashboardEmailAlertsNeverShowPassword(t *testing.T) {
	var buf bytes.Buffer
	view := dashboardView{Version: "0.1.78-1", DNDOverview: "Off", Alerts: alertSettings{Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Username: "sender@example.com", Minutes: 30}, AlertPasswordSaved: true, AlertDelays: alertDelays}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{`data-dashboard-view="alerts"`, `<a href="#alerts">`, `name="alerts" value="yes" checked`, `name="alert-ring" value="yes" >`, `value="smtp.example.com"`, `<option value="tls" selected>`, `<option value="30" selected>30 minutes disconnected</option>`, `placeholder="Saved. Leave blank to keep it."`} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
	if dashboardSection("/alerts", "") != "alerts" {
		t.Fatal("alert form results must return to the alerts page")
	}
}

func TestLinkWatchRingsPhonesOncePerOutage(t *testing.T) {
	var rang []string
	watch := &linkWatch{send: func(context.Context, alertSettings, string, string) error {
		t.Fatal("no e-mail should be sent when only ringing is on")
		return nil
	}, ring: func(_ context.Context, id string) error {
		rang = append(rang, id)
		return nil
	}}
	settings, err := (alertSettings{Ring: true, Minutes: 5}).validate()
	if err != nil || !settings.Ring || settings.ready() {
		t.Fatalf("ringing without e-mail must be allowed: %v", err)
	}
	offline := func(minutes int) []linkSample {
		return []linkSample{{id: "a", label: "Home", status: liveStatus{WhatsApp: "Reconnecting", LinkWarning: true}, offline: time.Duration(minutes) * time.Minute}}
	}
	ctx := t.Context()
	watch.check(ctx, settings, offline(4))
	watch.check(ctx, settings, offline(5))
	watch.check(ctx, settings, offline(6))
	if len(rang) != 1 || rang[0] != "a" {
		t.Fatalf("expected one ring, got %q", rang)
	}
	watch.check(ctx, settings, []linkSample{{id: "a", status: liveStatus{WhatsApp: "Connected"}}})
	watch.check(ctx, settings, offline(5))
	if len(rang) != 2 {
		t.Fatal("a new outage must ring again")
	}
}

func TestRingForAlertNeedsARegisteredPhone(t *testing.T) {
	if err := ringForAlert(t.Context(), nil, nil, &registrar{}, 30*time.Second, alertCallerName); err == nil {
		t.Fatal("ringing must report that no SIP phone is registered")
	}
}

// Save and test rings the first account whose phone can ring now, and says
// plainly why nothing rang otherwise.
func TestStartTestRingSkipsAccountsThatCannotRing(t *testing.T) {
	unregistered := &pairing{id: "first", identity: "441111"}
	registered := &pairing{id: "second", identity: "442222"}
	rung := make(chan string, 1)
	ready := map[string]error{"441111": errors.New("no SIP phone is registered for this account"), "442222": nil}
	accounts := &whatsappAccounts{entries: []*pairing{{id: "unlinked"}, unregistered, registered},
		ringReady: func(pair *pairing) error { return ready[pair.sipIdentity()] },
		ringAlert: func(_ context.Context, pair *pairing) error { rung <- pair.id; return nil },
	}
	if message, ok := startTestRing(accounts); !ok || !strings.Contains(message, "should ring now") {
		t.Fatalf("%q, %v", message, ok)
	}
	if id := <-rung; id != "second" {
		t.Fatalf("rang %s, want the account with a registered phone", id)
	}

	ready["442222"] = errors.New("no SIP phone is registered for this account")
	if message, ok := startTestRing(accounts); ok || message != "The phones were not rung: no SIP phone is registered for this account." {
		t.Fatalf("%q, %v", message, ok)
	}
	ready["441111"] = fmt.Errorf("%w: Do Not Disturb (On)", errAlertSilenced)
	if message, ok := startTestRing(accounts); ok || !strings.Contains(message, "Do Not Disturb is on") {
		t.Fatalf("%q, %v", message, ok)
	}
	if message, ok := startTestRing(&whatsappAccounts{entries: []*pairing{{id: "unlinked"}}, ringReady: accounts.ringReady, ringAlert: accounts.ringAlert}); ok || !strings.Contains(message, "link a WhatsApp account") {
		t.Fatalf("%q, %v", message, ok)
	}
	select {
	case id := <-rung:
		t.Fatalf("rang %s although no phone could ring", id)
	default:
	}
}

// Ticking boxes needs no password; where e-mails go and how they are sent do.
func TestAlertsAskForThePasswordOnlyWhenItMatters(t *testing.T) {
	const admin = "admin password for the alerts"
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for the alerts")
	if err != nil {
		t.Fatal(err)
	}
	// Nothing filled in yet, as a new form is sent.
	if err := passwords.saveAlerts(t.Context(), alertSettings{Ring: true, Port: 587, Security: "starttls", Minutes: 10}, ""); err != nil {
		t.Fatal("a first tick:", err)
	}
	account := alertSettings{To: "me@example.com", From: "me@example.com", Host: "smtp.example.com", Port: 587, Security: "starttls", Username: "me", Password: "mail password", Minutes: 10}
	if passwords.saveAlerts(t.Context(), account, "") == nil {
		t.Fatal("the first e-mail account was saved without the admin password")
	}
	if err := passwords.saveAlerts(t.Context(), account, admin); err != nil {
		t.Fatal(err)
	}
	account.Password = "" // the form never has it
	ticked := account
	ticked.Missed, ticked.Weekly, ticked.Host = true, true, "SMTP.example.com "
	if err := passwords.saveAlerts(t.Context(), ticked, ""); err != nil {
		t.Fatal("ticking a box:", err)
	}
	if saved := passwords.snapshot().Alerts; !saved.Missed || saved.Password != "mail password" {
		t.Fatal("not saved, or the mail password went:", saved.Missed)
	}
	for name, change := range map[string]func(*alertSettings){
		"to":       func(s *alertSettings) { s.To = "other@example.com" },
		"from":     func(s *alertSettings) { s.From = "other@example.com" },
		"server":   func(s *alertSettings) { s.Host, s.Password = "smtp.example.net", "x" },
		"port":     func(s *alertSettings) { s.Port = 2525 },
		"security": func(s *alertSettings) { s.Security = "tls" },
		"username": func(s *alertSettings) { s.Username, s.Password = "other", "x" },
		"password": func(s *alertSettings) { s.Password = "mail password" },
		"no mail":  func(s *alertSettings) { *s = alertSettings{Minutes: 10} },
	} {
		changed := ticked
		changed.Daily = true
		change(&changed)
		for _, typed := range []string{"", "wrong"} {
			if passwords.saveAlerts(t.Context(), changed, typed) == nil {
				t.Errorf("%s changed with the password %q", name, typed)
			}
		}
	}
	if passwords.saveAlertsAndBackupKey(t.Context(), ticked, "", &backupMail{}) == nil {
		t.Error("the backup password changed without the admin password")
	}
	if passwords.snapshot().Alerts.Daily {
		t.Error("a refused change was saved")
	}
}
