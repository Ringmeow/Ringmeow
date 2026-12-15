package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// alertSettings are the optional e-mail details used to tell the owner when a
// linked WhatsApp account stays disconnected. They are kept with the other
// settings in the encrypted database and are never shown back in full.
type alertSettings struct {
	Enabled  bool   `json:",omitempty"`
	To       string `json:",omitempty"`
	From     string `json:",omitempty"`
	Host     string `json:",omitempty"`
	Port     int    `json:",omitempty"`
	Security string `json:",omitempty"` // "starttls" or "tls"
	Username string `json:",omitempty"`
	Password string `json:",omitempty"`
	Minutes  int    `json:",omitempty"`
}

var alertDelays = []int{5, 10, 30, 60}

const defaultAlertMinutes = 10

var mailHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,62}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,62}[A-Za-z0-9])?)*$`)

// alertDial opens the network connection to the mail server. Tests replace it.
var alertDial = (&net.Dialer{}).DialContext

// alertRootCAs is nil in production, so the system's trusted certificates are
// used. Tests replace it with their own test certificate.
var alertRootCAs *x509.CertPool

func (s alertSettings) delay() time.Duration {
	if s.Minutes <= 0 {
		return defaultAlertMinutes * time.Minute
	}
	return time.Duration(s.Minutes) * time.Minute
}

func (s alertSettings) ready() bool {
	return s.Enabled && s.To != "" && s.From != "" && s.Host != "" && s.Port != 0
}

func plainAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, "\r\n\x00<>\"") || len(value) > 254 {
		return "", errors.New("invalid")
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Name != "" || parsed.Address != value {
		return "", errors.New("invalid")
	}
	return parsed.Address, nil
}

// validate checks the form values before they are saved or used.
func (s alertSettings) validate() (alertSettings, error) {
	if !s.Enabled && strings.TrimSpace(s.To+s.From+s.Host+s.Username) == "" {
		return alertSettings{Minutes: defaultAlertMinutes}, nil
	}
	var err error
	if s.To, err = plainAddress(s.To); err != nil {
		return s, errors.New("Enter the e-mail address that should receive alerts, such as you@example.com.")
	}
	if s.From, err = plainAddress(s.From); err != nil {
		return s, errors.New("Enter the sender address your mail provider allows, usually your own e-mail address.")
	}
	s.Host = strings.ToLower(strings.TrimSpace(s.Host))
	if len(s.Host) > 253 || !mailHost.MatchString(s.Host) {
		return s, errors.New("Enter your mail provider's SMTP server name, such as smtp.example.com.")
	}
	if s.Port < 1 || s.Port > 65535 {
		return s, errors.New("Enter the SMTP port from your mail provider, usually 587 or 465.")
	}
	if s.Security != "starttls" && s.Security != "tls" {
		return s, errors.New("Choose STARTTLS or TLS for the mail connection.")
	}
	s.Username = strings.TrimSpace(s.Username)
	if len(s.Username) > 256 || len(s.Password) > 256 || strings.ContainsAny(s.Username+s.Password, "\r\n\x00") {
		return s, errors.New("The SMTP username or password is too long or contains a line break.")
	}
	if s.Username == "" && s.Password != "" {
		return s, errors.New("Enter the SMTP username for this password.")
	}
	valid := false
	for _, minutes := range alertDelays {
		valid = valid || s.Minutes == minutes
	}
	if !valid {
		return s, errors.New("Choose how long to wait before sending an alert.")
	}
	return s, nil
}

// saveAlerts stores new alert settings. A blank password keeps the saved one,
// but only for the same server and username, so a saved password is never
// sent to a different server.
func (p *adminPasswords) saveAlerts(ctx context.Context, requested alertSettings, admin string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	saved := p.values.Alerts
	if requested.Password == "" && strings.EqualFold(strings.TrimSpace(requested.Host), saved.Host) && strings.TrimSpace(requested.Username) == saved.Username {
		requested.Password = saved.Password
	}
	checked, err := requested.validate()
	if err != nil {
		return err
	}
	next := p.values
	next.Alerts = checked
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the alert settings.")
	}
	p.values = next
	return nil
}

func alertMessage(s alertSettings, subject, text string, now time.Time) []byte {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	domain := s.From[strings.LastIndex(s.From, "@")+1:]
	var message bytes.Buffer
	fmt.Fprintf(&message, "From: WhatsSIP <%s>\r\n", s.From)
	fmt.Fprintf(&message, "To: <%s>\r\n", s.To)
	fmt.Fprintf(&message, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&message, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&message, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id), domain)
	message.WriteString("Auto-Submitted: auto-generated\r\nMIME-Version: 1.0\r\n")
	message.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	body := quotedprintable.NewWriter(&message)
	_, _ = body.Write([]byte(strings.ReplaceAll(text, "\n", "\r\n")))
	_ = body.Close()
	return message.Bytes()
}

// sendAlertEmail delivers one message. The connection is always encrypted
// and the server certificate checked before any password or message is sent.
var sendAlertEmail = func(ctx context.Context, s alertSettings, subject, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	address := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	secure := &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12, RootCAs: alertRootCAs}
	conn, err := alertDial(ctx, "tcp", address)
	if err != nil {
		return errors.New("Could not connect to the mail server. Check the server name and port.")
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if s.Security == "tls" {
		secured := tls.Client(conn, secure)
		if err := secured.HandshakeContext(ctx); err != nil {
			return errors.New("Could not connect securely to the mail server. Check the connection type, or its certificate may not match its name.")
		}
		conn = secured
	}
	client, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return errors.New("The mail server did not answer as an SMTP server.")
	}
	defer client.Close()
	if s.Security == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("The mail server does not offer STARTTLS on this port. Choose TLS or check the port.")
		}
		if err := client.StartTLS(secure); err != nil {
			return errors.New("Could not start an encrypted connection. The mail server's certificate may not match its name.")
		}
	}
	if s.Username != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return errors.New("The mail server does not accept a username and password on this port.")
		}
		if err := client.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return errors.New("The mail server rejected the SMTP username or password.")
		}
	}
	if err := client.Mail(s.From); err != nil {
		return errors.New("The mail server rejected the sender address.")
	}
	if err := client.Rcpt(s.To); err != nil {
		return errors.New("The mail server rejected the alert address.")
	}
	writer, err := client.Data()
	if err == nil {
		_, err = writer.Write(alertMessage(s, subject, text, time.Now()))
		if closeErr := writer.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return errors.New("The mail server did not accept the message.")
	}
	_ = client.Quit()
	return nil
}

// linkWatch remembers, for each account, whether a "disconnected" e-mail was
// sent for the current outage, so each outage sends at most one e-mail and
// one "connected again" e-mail.
type linkWatch struct {
	mu      sync.Mutex
	alerted map[string]bool
	send    func(context.Context, alertSettings, string, string) error
}

type linkSample struct {
	id, label string
	status    liveStatus
	offline   time.Duration
}

func alertLabel(row accountStatus) string {
	label := row.FriendlyName
	if label == "" {
		label = "WhatsApp account " + strconv.Itoa(row.Number)
	}
	if row.Name != "" {
		label += " (" + row.Name + ")"
	}
	return label
}

// check sends the e-mails due now and returns their subjects, for tests.
func (w *linkWatch) check(ctx context.Context, settings alertSettings, samples []linkSample) []string {
	w.mu.Lock()
	if w.alerted == nil {
		w.alerted = make(map[string]bool)
	}
	type pending struct{ id, subject, text string }
	var outbox []pending
	seen := make(map[string]bool, len(samples))
	for _, sample := range samples {
		seen[sample.id] = true
		switch {
		case sample.status.WhatsApp == "Connected":
			if w.alerted[sample.id] {
				outbox = append(outbox, pending{sample.id, "WhatsSIP: " + sample.label + " is connected again",
					sample.label + " is connected to WhatsApp again.\n\nWhatsApp calls to this number ring your phones again.\n\nThis message was sent by WhatsSIP."})
			}
			delete(w.alerted, sample.id)
		case sample.status.LinkWarning && !w.alerted[sample.id] && settings.ready() && sample.offline >= settings.delay():
			w.alerted[sample.id] = true
			what := "WhatsSIP keeps trying to reconnect."
			if sample.status.LinkRemoved {
				what = "The link was removed on the phone. Open the WhatsSIP Dashboard, choose WhatsApp accounts and pair this number again."
			}
			outbox = append(outbox, pending{sample.id, "WhatsSIP: " + sample.label + " is disconnected from WhatsApp",
				sample.label + " has been disconnected from WhatsApp since " + sample.status.OfflineSince + ".\n\nWhatsApp calls to this number cannot ring your phones until it connects again. " + what + "\n\nYou will get another e-mail when it connects again.\n\nThis message was sent by WhatsSIP."})
		}
	}
	for id := range w.alerted {
		if !seen[id] {
			delete(w.alerted, id)
		}
	}
	w.mu.Unlock()
	var subjects []string
	for _, message := range outbox {
		subjects = append(subjects, message.subject)
		if !settings.ready() {
			continue
		}
		if err := w.send(ctx, settings, message.subject, message.text); err != nil {
			log.Print("Could not send a WhatsApp connection alert e-mail: ", err)
			if strings.HasSuffix(message.subject, "disconnected from WhatsApp") {
				w.mu.Lock()
				delete(w.alerted, message.id) // try again at the next check
				w.mu.Unlock()
			}
		}
	}
	return subjects
}

func linkSamples(accounts *whatsappAccounts, passwords *adminPasswords, now time.Time) []linkSample {
	settings := passwords.snapshot()
	var samples []linkSample
	for i, pair := range accounts.list() {
		status := pair.statusSnapshot(nil)
		if status.Hidden {
			continue
		}
		pair.mu.Lock()
		offline := time.Duration(0)
		if !pair.offlineSince.IsZero() {
			offline = now.Sub(pair.offlineSince)
		}
		pair.mu.Unlock()
		row := accountStatus{Number: i + 1, FriendlyName: settings.AccountNames[pair.sipIdentity()], liveStatus: status}
		samples = append(samples, linkSample{id: pair.id, label: alertLabel(row), status: status, offline: offline})
	}
	return samples
}

// watchWhatsAppLinks checks the linked accounts every minute until ctx ends.
func watchWhatsAppLinks(ctx context.Context, accounts *whatsappAccounts, passwords *adminPasswords) {
	watch := &linkWatch{send: sendAlertEmail}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			watch.check(ctx, passwords.snapshot().Alerts, linkSamples(accounts, passwords, now))
		}
	}
}
