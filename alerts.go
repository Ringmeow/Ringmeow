package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/netip"
	"net/smtp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo/sip"
)

// alertSettings choose the optional alerts, phone ringing and e-mail, used to
// tell the owner when a linked WhatsApp account stays disconnected. They are kept with the other
// settings in the encrypted database and are never shown back in full.
type alertSettings struct {
	Ring     bool   `json:",omitempty"` // ring the account's SIP phones
	Enabled  bool   `json:",omitempty"` // send e-mail
	To       string `json:",omitempty"`
	From     string `json:",omitempty"`
	Host     string `json:",omitempty"`
	Port     int    `json:",omitempty"`
	Security string `json:",omitempty"` // "starttls" or "tls"
	Username string `json:",omitempty"`
	Password string `json:",omitempty"`
	Minutes  int    `json:",omitempty"`
	// RingSeconds is how long an alert call rings; 0 means the default.
	RingSeconds int `json:",omitempty"`
	// Call history e-mails (from 1.0.35), sent with the same e-mail settings.
	Missed         bool   `json:",omitempty"` // an e-mail for each missed call
	MissedSilenced bool   `json:",omitempty"` // also calls silenced by Do Not Disturb
	Blocked        bool   `json:",omitempty"` // an e-mail when a blocked caller tries to call
	PhoneOffline   bool   `json:",omitempty"` // an e-mail when a phone stops logging in, and when it is back
	Updates        bool   `json:",omitempty"` // an e-mail with what's new after an update
	Daily          bool   `json:",omitempty"` // a daily list of calls
	DailyAt        string `json:",omitempty"` // its time, "HH:MM"; "" means 08:00
	Weekly         bool   `json:",omitempty"` // a weekly list of calls
	WeeklyOn       string `json:",omitempty"` // its day, such as "Monday"; "" means Monday
	WeeklyAt       string `json:",omitempty"` // its time, "HH:MM"; "" means 08:00
	QuietDays      bool   `json:",omitempty"` // send the lists also when there were no calls
	BackupMail     bool   `json:",omitempty"` // e-mail encrypted backups (from 2.0.0)
	BackupMonthly  bool   `json:",omitempty"` // every month instead of every week
}

var alertDelays = []int{5, 10, 30, 60}

const defaultAlertMinutes = 10

// alertRingLengths are the choices for how long an alert call rings.
var alertRingLengths = []int{15, 30, 45, 60}

const defaultAlertRingSeconds = 30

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

// RingLength is how many seconds an alert call rings. The Dashboard uses it
// to show the saved choice.
func (s alertSettings) RingLength() int {
	if s.RingSeconds <= 0 {
		return defaultAlertRingSeconds
	}
	return s.RingSeconds
}

func (s alertSettings) ringDuration() time.Duration {
	return time.Duration(s.RingLength()) * time.Second
}

// mailReady reports whether e-mail settings are saved. ready reports whether
// disconnect e-mails are switched on as well.
func (s alertSettings) mailReady() bool {
	return s.To != "" && s.From != "" && s.Host != "" && s.Port != 0
}

func (s alertSettings) ready() bool {
	return s.Enabled && s.mailReady()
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
	valid := false
	for _, minutes := range alertDelays {
		valid = valid || s.Minutes == minutes
	}
	if !valid {
		return s, errors.New("Choose how long to wait before sending an alert.")
	}
	if s.RingSeconds != 0 && !slices.Contains(alertRingLengths, s.RingSeconds) {
		return s, errors.New("Choose how long the phones should ring.")
	}
	if s.DailyAt == defaultCallListTime {
		s.DailyAt = ""
	}
	if s.WeeklyAt == defaultCallListTime {
		s.WeeklyAt = ""
	}
	if s.WeeklyOn == defaultCallListDay {
		s.WeeklyOn = ""
	}
	if (s.DailyAt != "" && !callListTime.MatchString(s.DailyAt)) || (s.WeeklyAt != "" && !callListTime.MatchString(s.WeeklyAt)) {
		return s, errors.New("Choose a time for the call list, such as 08:00.")
	}
	if s.WeeklyOn != "" && !slices.Contains(callListDays, s.WeeklyOn) {
		return s, errors.New("Choose a day for the weekly call list.")
	}
	if !s.Enabled && !s.callMails() && strings.TrimSpace(s.To+s.From+s.Host+s.Username) == "" {
		return alertSettings{Ring: s.Ring, Minutes: s.Minutes, RingSeconds: s.RingSeconds,
			MissedSilenced: s.MissedSilenced, DailyAt: s.DailyAt, WeeklyOn: s.WeeklyOn, WeeklyAt: s.WeeklyAt, QuietDays: s.QuietDays, BackupMonthly: s.BackupMonthly}, nil
	}
	var err error
	if strings.TrimSpace(s.To+s.From+s.Host) == "" {
		return s, errors.New("Fill in the e-mail settings first: Ringmeow sends its e-mails with them.")
	}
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
	return s, nil
}

// errAlertPasswordNeeded is shown when the saved SMTP password no longer
// belongs to the server and username in the form.
var errAlertPasswordNeeded = errors.New("Not saved yet. The mail server or SMTP username is different from before, so enter the SMTP password again. Ringmeow never sends a saved password to a different server.")

// saveAlerts stores new alert settings. A blank password keeps the saved one,
// but only for the same server and username, so a saved password is never
// sent to a different server. When either changed it asks for the password
// instead of saving without one.
// mailAccount is the part of the settings that needs the admin password. A
// form that was never filled in still sends the usual port.
func (s alertSettings) mailAccount() [6]string {
	if s.To == "" && s.From == "" && s.Host == "" && s.Username == "" {
		return [6]string{}
	}
	return [6]string{s.To, s.From, strings.ToLower(s.Host), strconv.Itoa(s.Port), s.Security, s.Username}
}

func errAlertAdmin(typed string) error {
	if typed == "" {
		return errors.New("Enter your admin password as well: it is needed to change the e-mail details or the backup password.")
	}
	return errors.New("The current admin password is incorrect.")
}

func (p *adminPasswords) saveAlerts(ctx context.Context, requested alertSettings, admin string) error {
	return p.saveAlertsAndBackupKey(ctx, requested, admin, nil)
}

// saveAlertsAndBackupKey also saves a new key for e-mailed backups, in one
// go: a new address never gets backups that open with the old password.
func (p *adminPasswords) saveAlertsAndBackupKey(ctx context.Context, requested alertSettings, admin string, key *backupMail) error {
	p.mu.Lock()
	defer p.unlock()
	saved := p.values.Alerts
	// Ticking a box or sending a test needs no more than being signed in.
	// Where the e-mails go, and what they are sent with, does.
	protected := requested.Password != "" || key != nil
	if requested.Password == "" {
		if strings.EqualFold(strings.TrimSpace(requested.Host), saved.Host) && strings.TrimSpace(requested.Username) == saved.Username {
			requested.Password = saved.Password
		} else if saved.Password != "" && strings.TrimSpace(requested.Username) != "" {
			return errAlertPasswordNeeded
		}
	}
	checked, err := requested.validate()
	if err != nil {
		return err
	}
	if (protected || checked.mailAccount() != saved.mailAccount()) && !p.values.matchesAdmin(admin) {
		return errAlertAdmin(admin)
	}
	next := p.values
	next.Alerts = checked
	if key != nil {
		next.BackupMail = *key
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the alert settings.")
	}
	p.values = next
	return nil
}

// mailFile is a file attached to an e-mail.
type mailFile struct {
	Name string // plain letters, digits, spaces, dots and dashes
	Type string
	Data []byte
}

func alertMessage(s alertSettings, subject, text string, now time.Time, files ...mailFile) []byte {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	domain := s.From[strings.LastIndex(s.From, "@")+1:]
	var message bytes.Buffer
	fmt.Fprintf(&message, "From: Ringmeow <%s>\r\n", s.From)
	fmt.Fprintf(&message, "To: <%s>\r\n", s.To)
	fmt.Fprintf(&message, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&message, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&message, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id), domain)
	message.WriteString("Auto-Submitted: auto-generated\r\nMIME-Version: 1.0\r\n")
	boundary := "ringmeow-" + hex.EncodeToString(id)
	if len(files) > 0 {
		fmt.Fprintf(&message, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n--%s\r\n", boundary, boundary)
	}
	message.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	body := quotedprintable.NewWriter(&message)
	_, _ = body.Write([]byte(strings.ReplaceAll(text, "\n", "\r\n")))
	_ = body.Close()
	for _, file := range files {
		fmt.Fprintf(&message, "\r\n--%s\r\nContent-Type: %s; name=%q\r\nContent-Disposition: attachment; filename=%q\r\nContent-Transfer-Encoding: base64\r\n\r\n", boundary, file.Type, file.Name, file.Name)
		encoded := base64.StdEncoding.EncodeToString(file.Data)
		for len(encoded) > 76 {
			message.WriteString(encoded[:76] + "\r\n")
			encoded = encoded[76:]
		}
		message.WriteString(encoded)
	}
	if len(files) > 0 {
		fmt.Fprintf(&message, "\r\n--%s--\r\n", boundary)
	}
	return message.Bytes()
}

// sendAlertEmail delivers one message. The connection is always encrypted
// and the server certificate checked before any password or message is sent.
var sendAlertEmail = func(ctx context.Context, s alertSettings, subject, text string) error {
	return deliverMail(ctx, s, 30*time.Second, subject, text)
}

// sendMailWithFile sends an e-mail with one file. It may take longer than
// an ordinary one, as home connections often send slowly.
func sendMailWithFile(ctx context.Context, s alertSettings, subject, text string, file mailFile) error {
	return deliverMail(ctx, s, 5*time.Minute, subject, text, file)
}

func deliverMail(ctx context.Context, s alertSettings, limit time.Duration, subject, text string, files ...mailFile) error {
	// Settings can come from the database or a restored backup, not only from
	// the form: check them again and refuse anything but a known secure mode
	// before opening any connection.
	check := s
	check.Minutes = defaultAlertMinutes
	if _, err := check.validate(); err != nil || !s.mailReady() || (s.Security != "tls" && s.Security != "starttls") {
		return errors.New("The saved e-mail settings are not valid. Open Alerts, check them and save them again.")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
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
	if _, encrypted := client.TLSConnectionState(); !encrypted {
		return errors.New("Could not start an encrypted connection to the mail server.")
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
		_, err = writer.Write(alertMessage(s, subject, text, time.Now(), files...))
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

// linkWatch remembers, for each account, which alerts were sent for the
// current outage, so each outage rings the phones at most once and sends at
// most one "disconnected" and one "connected again" e-mail. An e-mail that
// cannot be sent is tried again at the next checks, up to alertMailTries times.
type linkWatch struct {
	mu    sync.Mutex
	state map[string]*alertState
	send  func(context.Context, alertSettings, string, string) error
	ring  func(context.Context, string) error
}

const alertMailTries = 5

type alertState struct {
	emailed  bool // the "disconnected" e-mail is sent or being sent
	gaveUp   bool // the "disconnected" e-mail failed alertMailTries times
	rang     bool
	recovery bool // a "connected again" e-mail is still to be sent
	failures int  // failed tries of the e-mail now due
}

func (s *alertState) idle() bool {
	return !s.emailed && !s.gaveUp && !s.rang && !s.recovery && s.failures == 0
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
	} else if row.RemovedName != "" {
		label += " (" + row.RemovedName + ")"
	}
	return label
}

// check sends the alerts due now. It returns what it did, for tests.
func (w *linkWatch) check(ctx context.Context, settings alertSettings, samples []linkSample) []string {
	w.mu.Lock()
	if w.state == nil {
		w.state = make(map[string]*alertState)
	}
	type pending struct {
		id, subject, text string
		recovery          bool
	}
	var mails []pending
	var rings []string
	seen := make(map[string]bool, len(samples))
	for _, sample := range samples {
		seen[sample.id] = true
		state := w.state[sample.id]
		if state == nil {
			state = &alertState{}
			w.state[sample.id] = state
		}
		if sample.status.WhatsApp == "Connected" {
			if state.emailed || state.gaveUp || state.rang {
				// This outage just ended. If its "disconnected" e-mail went out,
				// owe a "connected again" e-mail until it is sent or given up.
				state.recovery, state.failures = state.emailed, 0
			}
			state.emailed, state.gaveUp, state.rang = false, false, false
			if !settings.ready() {
				state.recovery, state.failures = false, 0
			}
			if state.recovery {
				mails = append(mails, pending{sample.id, "Ringmeow: " + sample.label + " is connected again",
					sample.label + " is connected to WhatsApp again.\n\nWhatsApp calls to this number ring your phones again.\n\nThis message was sent by Ringmeow.", true})
			}
			if state.idle() {
				delete(w.state, sample.id)
			}
			continue
		}
		if state.recovery {
			// Down again before "connected again" went out: that news is stale.
			state.recovery, state.failures = false, 0
		}
		if !sample.status.LinkWarning || sample.offline < settings.delay() {
			continue
		}
		if settings.Ring && !state.rang {
			state.rang = true
			rings = append(rings, sample.id)
		}
		if settings.ready() && !state.emailed && !state.gaveUp {
			state.emailed = true
			what := "Ringmeow keeps trying to reconnect."
			if sample.status.LinkRemoved {
				what = "The link was removed on the phone. Open the Ringmeow Dashboard, choose WhatsApp accounts and pair this number again. If it had its own SIP login, pairing it within 30 days brings it back."
			}
			mails = append(mails, pending{sample.id, "Ringmeow: " + sample.label + " is disconnected from WhatsApp",
				sample.label + " has been disconnected from WhatsApp since " + sample.status.OfflineSince + ".\n\nWhatsApp calls to this number cannot ring your phones until it connects again. " + what + "\n\nYou will get another e-mail when it connects again.\n\nThis message was sent by Ringmeow.", false})
		}
	}
	for id := range w.state {
		if !seen[id] {
			delete(w.state, id)
		}
	}
	w.mu.Unlock()
	var done []string
	for _, id := range rings {
		done = append(done, "ring "+id)
		if w.ring != nil {
			if err := w.ring(ctx, id); err != nil && !errors.Is(err, errAlertSilenced) {
				log.Print("Could not ring the SIP phones for a WhatsApp connection alert: ", err)
			}
		}
	}
	for _, message := range mails {
		done = append(done, message.subject)
		err := w.send(ctx, settings, message.subject, message.text)
		w.mu.Lock()
		state := w.state[message.id]
		switch {
		case state == nil:
		case err == nil && message.recovery:
			state.recovery, state.failures = false, 0
			if state.idle() {
				delete(w.state, message.id)
			}
		case err == nil:
			state.failures = 0
		default:
			state.failures++
			last := state.failures >= alertMailTries
			if message.recovery {
				state.recovery = state.recovery && !last
			} else {
				state.emailed = false // try again at the next check
				state.gaveUp = last
			}
			if last {
				log.Printf("Gave up sending a WhatsApp connection alert e-mail after %d tries: %v", alertMailTries, err)
			} else {
				log.Print("Could not send a WhatsApp connection alert e-mail, trying again in a minute: ", err)
			}
			if state.idle() {
				delete(w.state, message.id)
			}
		}
		w.mu.Unlock()
	}
	return done
}

// alertCallerName is the caller name an alert call shows. Many desk phones
// and DECT handsets show at most 20 characters, so keep it within that.
const alertCallerName = "WhatsApp offline"

// testCallerName is shown when the Dashboard's "Ring my phones" button
// rings the phones to check setup.
const testCallerName = "Ringmeow test"

// phoneTestRingFor is how long the "Ring my phones" test rings.
const phoneTestRingFor = 20 * time.Second

// phoneTestActive stops a second test from starting while one still rings.
var phoneTestActive atomic.Bool

// startPhoneTest rings every phone line that can ring now, once each, in the
// background, showing testCallerName. Accounts that share a line ring it
// once. route says which line an account uses, or why it cannot ring; ring
// rings one line. more are phones that ring for no account, or besides its
// own line. ok is false when nothing was rung.
func startPhoneTest(pairs []*pairing, route func(*pairing) (*registrar, error), ring func(context.Context, *registrar) error, more ...*registrar) (message string, ok bool) {
	if route == nil || ring == nil {
		return "Ringing cannot be tested here.", false
	}
	if !phoneTestActive.CompareAndSwap(false, true) {
		return "Your phones are already ringing for a test. Wait for it to finish.", false
	}
	var reason error
	var lines []*registrar
	seen := make(map[*registrar]bool)
	for _, pair := range pairs {
		if pair.sipIdentity() == "" {
			continue
		}
		line, err := route(pair)
		if err != nil {
			if reason == nil {
				reason = err
			}
			continue
		}
		if !seen[line] {
			seen[line] = true
			lines = append(lines, line)
		}
	}
	for _, line := range more {
		if !seen[line] {
			seen[line] = true
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		phoneTestActive.Store(false)
		switch {
		case reason == nil:
			return "Nothing was rung: link a WhatsApp account and connect a phone first.", false
		case errors.Is(reason, errAlertSilenced):
			return "Nothing was rung because Do Not Disturb is on. Turn it off to test your phones.", false
		}
		return "Nothing was rung: " + reason.Error() + ".", false
	}
	var wg sync.WaitGroup
	for _, line := range lines {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), phoneTestRingFor+15*time.Second)
			defer cancel()
			if err := ring(ctx, line); err != nil {
				log.Print("Phone test ring failed: ", err)
			}
		})
	}
	go func() {
		wg.Wait()
		phoneTestActive.Store(false)
	}()
	if len(lines) == 1 {
		return "Your phone should ring now for 20 seconds, showing " + testCallerName + ". Answer it to hear a cat meow, or let it ring.", true
	}
	return fmt.Sprintf("Your phones on %d lines should ring now for 20 seconds, showing %s. Answer one to hear a cat meow, or let them ring.", len(lines), testCallerName), true
}

// errAlertSilenced marks a ring alert skipped on purpose, such as during Do Not Disturb.
var errAlertSilenced = errors.New("ringing is silenced")

// errNoAnswerFromPhone means the INVITE got no SIP response at all, so the
// phones cannot have rung.
var errNoAnswerFromPhone = errors.New("the SIP phone did not respond")

// errUnexpectedMedia means the phone answered with a media address other than
// the registered phone; the call was hung up without using it.
var errUnexpectedMedia = errors.New("the SIP phone answered with an unexpected media address, so the call was ended")

// ringForAlert rings the SIP phone or PBX on route for up to ringFor with
// caller as the name shown ("WhatsApp offline" for alerts). If someone answers, it hangs up
// after two seconds. No audio is sent. A call that rang but was not answered,
// was declined or was busy is a success: the phones rang, which is the alert.
func ringForAlert(ctx context.Context, phone *diago.Diago, dialogs *sipDialogPeers, route *registrar, ringFor time.Duration, caller string) error {
	target, ok := route.target()
	peer, _ := netip.ParseAddr(target.Host) // this call's device, even if the line learns a new address meanwhile
	if !ok || !peer.IsValid() {
		return errors.New("no SIP phone is registered for this account")
	}
	from := &sip.FromHeader{DisplayName: caller, Address: sip.Uri{User: "ringmeow", Host: "ringmeow.local"}}
	if ringFor <= 0 || ringFor > time.Minute {
		ringFor = defaultAlertRingSeconds * time.Second
	}
	ring, stopRing := context.WithTimeout(ctx, ringFor)
	defer stopRing()
	callID := sip.CallIDHeader(rand.Text() + "@ringmeow.local")
	if dialogs != nil {
		dialogs.active.Store(callID.Value(), peer)
		defer dialogs.active.Delete(callID.Value())
	}
	secure := route.protocol == "tls"
	var responded, rejected atomic.Bool
	dialog, med, err := phone.Invite(ring, target, diago.InviteOptions{
		Transport: route.protocol, Headers: []sip.Header{from, &callID},
		OnResponse: func(response *sip.Response) error {
			responded.Store(true)
			if !response.IsSuccess() {
				// Early media is never used; drop any provisional session description.
				if response.IsProvisional() {
					response.SetBody(nil)
				}
				return nil
			}
			// Only the registered phone may be the media peer. An answer that
			// names anything else is replaced by an empty description, which
			// diago refuses before creating any RTP session: it then sends ACK
			// and BYE itself, so the phone is not left with an open call.
			body, valid := normalizeSIPAudioSDP(response.Body(), peer, secure)
			if !valid {
				rejected.Store(true)
				response.SetBody([]byte{})
				return nil
			}
			response.SetBody(body)
			return nil
		},
	})
	if err != nil {
		switch {
		case rejected.Load():
			return errUnexpectedMedia
		case !responded.Load():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: %v", errNoAnswerFromPhone, err)
		}
		return nil // rang, then no answer, declined, busy or cancelled after ringFor
	}
	defer dialog.Close()
	bye := func() {
		end, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = dialog.Hangup(end)
	}
	// The same checks as a bridged call, after diago has applied the answer.
	remote, ok := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	if !ok || remote.Unmap() != peer || !validAnswer(dialog.InviteResponse.Body(), peer, secure) {
		bye()
		return errUnexpectedMedia
	}
	if caller == testCallerName {
		playTestTone(ctx, med)
	} else {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	bye()
	return nil
}

// playTestTone plays the test meow into an answered test call, so Ring my phones checks that sound reaches the handset as well
// as the ringing. It returns when the tone ends or ctx is done; ending
// the call afterwards stops any playback still running.
func playTestTone(ctx context.Context, med *diago.DialogMedia) {
	playback, err := med.PlaybackCreate()
	if err != nil {
		log.Print("Test call tone could not start: ", err)
		return
	}
	codec := playback.Codec()
	tone := testTone(int(codec.SampleRate), max(int(codec.NumChannels), 1))
	done := make(chan error, 1)
	go func() {
		_, err := playback.Play(bytes.NewReader(tone), "audio/pcm")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			log.Print("Test call tone stopped early: ", err)
		}
	case <-ctx.Done():
	}
}

// testTone returns about four seconds of 16-bit little-endian PCM: three
// cat meows ("mee-ow"), made here rather than recorded, so no sound file is
// shipped. Each meow is a rising then falling voice whose vowel slides from
// "ee" to "ow", softened at each edge to avoid clicks. The loudest sample is
// about a third of full scale.
func testTone(sampleRate, channels int) []byte {
	if sampleRate <= 0 {
		sampleRate = 8000
	}
	type part struct {
		seconds float64
		pitch   float64 // 0 is a pause; otherwise scales the meow's pitch
	}
	// "Meow", a short "mew?", then a long "meeoow".
	pattern := []part{{0.75, 1}, {0.4, 0}, {0.45, 1.15}, {0.45, 0}, {1.2, 0.9}, {0.4, 0}}
	var samples []float64
	for _, p := range pattern {
		n := int(p.seconds * float64(sampleRate))
		if p.pitch == 0 {
			samples = append(samples, make([]float64, n)...)
			continue
		}
		samples = append(samples, meow(n, sampleRate, p.pitch, uint32(len(samples)+1))...) // #nosec G115 -- a few seconds of audio, far below 2^32 samples
	}
	var peak float64
	for _, v := range samples {
		peak = max(peak, math.Abs(v))
	}
	out := make([]byte, 0, len(samples)*2*channels)
	for _, v := range samples {
		sample := int16(0.3 * v / peak * math.MaxInt16)
		for range channels {
			out = append(out, byte(sample), byte(uint16(sample)>>8)) // #nosec G115 -- splits a 16-bit audio sample into two bytes on purpose
		}
	}
	return out
}

// meow returns n samples of one meow, before scaling. It is made the way a
// cat makes one: a buzzing voice with a little breath in it, shaped by a
// small mouth that opens ("mi-aa") and then closes ("-ow").
func meow(n, sampleRate int, pitch float64, seed uint32) []float64 {
	// glide moves smoothly through (time, value) points, time from 0 to 1.
	glide := func(t float64, points ...[2]float64) float64 {
		for i := 1; i < len(points); i++ {
			if t <= points[i][0] {
				a, b := points[i-1], points[i]
				x := (t - a[0]) / (b[0] - a[0])
				x = (1 - math.Cos(math.Pi*x)) / 2
				return a[1] + (b[1]-a[1])*x
			}
		}
		return points[len(points)-1][1]
	}
	// noise is repeatable, so every call sounds the same.
	noise := func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(seed>>8)/float64(1<<23) - 1
	}
	rate := float64(sampleRate)
	// A resonator is one resonance of the mouth (a Klatt resonator).
	type resonator struct{ y1, y2 float64 }
	resonate := func(r *resonator, x, centre, width float64) float64 {
		centre = min(centre, 0.42*rate)
		c := -math.Exp(-2 * math.Pi * width / rate)
		b := 2 * math.Exp(-math.Pi*width/rate) * math.Cos(2*math.Pi*centre/rate)
		y := (1-b-c)*x + b*r.y1 + c*r.y2
		r.y2, r.y1 = r.y1, y
		return y
	}
	var r1, r2, r3 resonator
	out := make([]float64, n)
	phase, wobble := 0.0, 0.0
	for i := range out {
		t := float64(i) / float64(n)
		// Pitch rises on "mi", holds through "aa" and falls on "ow".
		f0 := pitch * glide(t, [2]float64{0, 620}, [2]float64{0.25, 900}, [2]float64{0.55, 820}, [2]float64{1, 480})
		wobble = 0.995*wobble + 0.005*noise() // a cat's voice is never perfectly steady
		f0 *= 1 + 0.4*wobble + 0.01*math.Sin(2*math.Pi*5.5*float64(i)/rate)
		phase += 2 * math.Pi * f0 / rate
		// The voice: harmonics up to the limit of the line, softer as they rise.
		var voice float64
		for k := 1; float64(k)*f0 < 0.45*rate; k++ {
			voice += math.Sin(float64(k)*phase) / float64(k)
		}
		breath := glide(t, [2]float64{0, 0.35}, [2]float64{0.2, 0.12}, [2]float64{0.75, 0.15}, [2]float64{1, 0.5})
		source := voice*(1-breath) + 2.5*breath*noise()
		// The mouth: a cat's is small, so its resonances sit higher than a person's.
		// m, ee, aa, ow, w.
		f1 := glide(t, [2]float64{0, 500}, [2]float64{0.12, 750}, [2]float64{0.45, 1250}, [2]float64{0.8, 950}, [2]float64{1, 700})
		f2 := glide(t, [2]float64{0, 1500}, [2]float64{0.12, 2600}, [2]float64{0.45, 2100}, [2]float64{0.8, 1500}, [2]float64{1, 1200})
		f3 := glide(t, [2]float64{0, 3000}, [2]float64{0.12, 3600}, [2]float64{0.45, 3400}, [2]float64{1, 3000})
		v := resonate(&r1, source, f1, 130)
		v = resonate(&r2, v, f2, 170)
		v = 0.6*v + 0.4*resonate(&r3, v, f3, 260)
		level := glide(t, [2]float64{0, 0}, [2]float64{0.05, 0.35}, [2]float64{0.15, 1}, [2]float64{0.65, 0.85}, [2]float64{1, 0})
		out[i] = level * v
	}
	return out
}

// startTestRing rings the phones of the first linked account that can ring
// now, in the background, and says what happened. ok is false when nothing
// was rung.
func startTestRing(accounts *whatsappAccounts) (message string, ok bool) {
	if accounts == nil || accounts.ringAlert == nil || accounts.ringReady == nil {
		return "Ringing cannot be tested here.", false
	}
	var reason error
	for _, pair := range accounts.list() {
		if pair.sipIdentity() == "" {
			continue
		}
		if err := accounts.ringReady(pair); err != nil {
			if reason == nil {
				reason = err
			}
			continue
		}
		go func() {
			// Longest ring choice plus time to set up and end the call.
			ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
			defer cancel()
			if err := accounts.ringAlert(ctx, pair); err != nil {
				log.Print("Test alert ring failed: ", err)
			}
		}()
		return "Your phones should ring now, showing WhatsApp offline.", true
	}
	if reason == nil {
		return "The phones were not rung: link a WhatsApp account and register a SIP phone first.", false
	}
	if errors.Is(reason, errAlertSilenced) {
		return "The phones were not rung because Do Not Disturb is on. Turn it off to test ringing.", false
	}
	return "The phones were not rung: " + reason.Error() + ".", false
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
	watch := &linkWatch{send: sendAlertEmail, ring: func(ctx context.Context, id string) error {
		if accounts.ringAlert == nil {
			return nil
		}
		pair := accounts.find(id)
		if pair == nil {
			return nil
		}
		return accounts.ringAlert(ctx, pair)
	}}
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
