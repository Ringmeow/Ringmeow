package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow/store/sqlstore"
)

func TestBackupMailDue(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, time.Local) }
	saved := backupMail{Sent: at(1, 5), Settings: "same"}
	for name, c := range map[string]struct {
		s       alertSettings
		saved   backupMail
		print   string
		now     time.Time
		wantDue bool
	}{
		"never sent":            {saved: backupMail{}, print: "same", now: at(1, 5), wantDue: true},
		"six days":              {saved: saved, print: "same", now: at(7, 23)},
		"a week":                {saved: saved, print: "same", now: at(8, 5), wantDue: true},
		"a setting changed":     {saved: saved, print: "other", now: at(2, 5), wantDue: true},
		"monthly, after a week": {s: alertSettings{BackupMonthly: true}, saved: saved, print: "same", now: at(20, 5)},
		"monthly, after a month": {s: alertSettings{BackupMonthly: true}, saved: saved, print: "same", now: time.Date(2027, 1, 1, 5, 0, 0, 0, time.Local),
			wantDue: true},
	} {
		if due := backupMailDue(c.s, c.saved, c.print, c.now); due != c.wantDue {
			t.Errorf("%s: due %v", name, due)
		}
	}
}

func TestBackupMailPassword(t *testing.T) {
	long := "four random words here"
	for name, c := range map[string]struct {
		on, saved         bool
		password, confirm string
		ok                bool
	}{
		"off":              {ok: true, password: "x"},
		"kept":             {on: true, saved: true, ok: true},
		"none yet":         {on: true},
		"new":              {on: true, password: long, confirm: long, ok: true},
		"different":        {on: true, saved: true, password: long, confirm: long + "x"},
		"only the second":  {on: true, saved: true, confirm: long},
		"too short":        {on: true, password: "short", confirm: "short"},
		"changed and long": {on: true, saved: true, password: strings.Repeat("a", 257), confirm: strings.Repeat("a", 257)},
	} {
		if err := checkBackupMailPassword(c.on, c.saved, c.password, c.confirm); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An e-mailed backup opens with the backup password, like a downloaded one,
// is sent once a morning at most and again after a setting changed.
func TestBackupMailSendsABackupThatOpens(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := sqlstore.NewWithDB(db, "sqlite3", nil).Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	admin := "admin password for backup mail test"
	passwords, err := loadAdminPasswords(ctx, db, "", "6001", admin, "shared SIP password for backup mail")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveGreeting(ctx, db, "", voicemailWAV(make([]byte, 64000), 16000)); err != nil {
		t.Fatal(err)
	}
	password := "four random words here"
	key, err := newBackupMailKey(password)
	if err != nil {
		t.Fatal(err)
	}
	alerts := alertSettings{To: "a@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10, BackupMail: true}
	if err := passwords.saveAlerts(ctx, alerts, admin); err != nil {
		t.Fatal(err)
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.BackupMail = key }); err != nil {
		t.Fatal(err)
	}
	var sent []mailFile
	var count atomic.Int32
	var problem error
	var busy atomic.Bool
	mailer := &backupMailer{backup: &backupManager{db: db, state: filepath.Join(t.TempDir(), "state.db"), key: strings.Repeat("a1", 32), user: "6001"},
		passwords: passwords, callers: &allowedCallers{blocked: &allowedCallers{}}, busy: busy.Load,
		send: func(_ context.Context, _ alertSettings, _, _ string, file mailFile) error {
			if problem == nil {
				sent = append(sent, file)
				count.Add(1)
			}
			return problem
		}}
	morning := time.Date(2026, 12, 29, 5, 1, 0, 0, time.Local)
	if mailer.check(ctx, morning.Add(-time.Hour)); len(sent) != 0 {
		t.Fatal("sent before the morning")
	}
	problem = errors.New("mail server away")
	if !mailer.check(ctx, morning) {
		t.Fatal("a failed e-mail must be tried again")
	}
	problem = nil
	if mailer.check(ctx, morning) || len(sent) != 1 {
		t.Fatal("the backup was not sent on the next try")
	}
	mailer.check(ctx, morning.Add(time.Hour))
	mailer.check(ctx, morning.AddDate(0, 0, 1))
	if len(sent) != 1 {
		t.Fatal("a backup was sent although nothing changed and no week had passed")
	}

	data, err := unsealBackup(sent[0].Data, password)
	if err != nil || len(data.Database) == 0 {
		t.Fatal("the e-mailed backup does not open with its password:", err)
	}
	if _, err := unsealBackup(sent[0].Data, "another long password"); err == nil {
		t.Fatal("the e-mailed backup opens with another password")
	}
	if saved, _ := passwords.snapshot(), 0; strings.Contains(string(saved.BackupMail.Key), password) {
		t.Fatal("the backup password itself is kept")
	}
	path := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(path, data.Database, 0o600); err != nil {
		t.Fatal(err)
	}
	copied, err := openSessionDB(path, data.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if greetings, err := loadGreetings(ctx, copied); err != nil || len(greetings[""]) != 64044 {
		t.Fatal("the backup has no greeting:", len(greetings), err)
	}

	// Calls and other things that change by themselves do not count; a
	// setting does, the morning after.
	if err := passwords.noteCall(ctx, callLogEntry{At: morning, Caller: "Mum", Outcome: callNotAnswered}); err != nil {
		t.Fatal(err)
	}
	mailer.check(ctx, morning.AddDate(0, 0, 2))
	if len(sent) != 1 {
		t.Fatal("a call counted as a changed setting")
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.Voicemail.On = true }); err != nil {
		t.Fatal(err)
	}
	mailer.check(ctx, morning.AddDate(0, 0, 2).Add(time.Hour))
	if len(sent) != 1 {
		t.Fatal("a changed setting was sent the same day")
	}
	mailer.check(ctx, morning.AddDate(0, 0, 3))
	if len(sent) != 2 {
		t.Fatal("a changed setting was not sent the morning after")
	}

	// A new password saved while a backup is being sent has had no backup.
	other, err := newBackupMailKey("another four random words")
	if err != nil {
		t.Fatal(err)
	}
	during := mailer.send
	mailer.send = func(ctx context.Context, s alertSettings, subject, text string, file mailFile) error {
		if err := passwords.saveAlertsAndBackupKey(ctx, alerts, admin, &other); err != nil {
			t.Error(err)
		}
		return during(ctx, s, subject, text, file)
	}
	if to, err := mailer.mail(ctx, morning.AddDate(0, 0, 4)); err != nil || to != alerts.To {
		t.Fatal(to, err)
	}
	mailer.send = during
	if saved := passwords.snapshot().BackupMail; !saved.Sent.IsZero() || saved.Checked != "" || !bytes.Equal(saved.Key, other.Key) {
		t.Fatal("a backup with the old password counted for the new one")
	}
	if mailer.check(ctx, morning.AddDate(0, 0, 4)); len(sent) != 4 {
		t.Fatalf("%d backups, want one with the new password straight away", len(sent))
	}
	if _, err := unsealBackup(sent[3].Data, "another four random words"); err != nil {
		t.Fatal(err)
	}

	// While a call is in progress it waits, and goes as soon as it has ended.
	busy.Store(true)
	runCtx, stop := context.WithCancel(ctx)
	ticks := make(chan time.Time)
	done := make(chan struct{})
	now := morning.AddDate(0, 0, 11)
	go func() { mailer.run(runCtx, func() time.Time { return now }, ticks); close(done) }()
	ticks <- now
	ticks <- now
	if count.Load() != 4 {
		t.Fatal("a backup was made during a call")
	}
	busy.Store(false)
	ticks <- now
	ticks <- now
	stop()
	<-done
	if len(sent) != 5 {
		t.Fatalf("%d backups after the call, want 5", len(sent))
	}
}

// The new address, settings and backup password are saved together or not
// at all.
func TestAlertsAndBackupKeyAreSavedTogether(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	admin := "admin password for saving together"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for together")
	if err != nil {
		t.Fatal(err)
	}
	before := alertSettings{To: "old@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10, BackupMail: true}
	key := backupMail{Salt: make([]byte, 16), Key: bytes.Repeat([]byte{1}, 32)}
	if err := p.saveAlertsAndBackupKey(t.Context(), before, admin, &key); err != nil {
		t.Fatal(err)
	}
	db.Close() // from here on nothing can be saved
	after := before
	after.To = "new@example.com"
	if err := p.saveAlertsAndBackupKey(t.Context(), after, admin, &backupMail{Salt: make([]byte, 16), Key: bytes.Repeat([]byte{2}, 32)}); err == nil {
		t.Fatal("a save that failed was reported as done")
	}
	if now := p.snapshot(); now.Alerts.To != "old@example.com" || now.BackupMail.Key[0] != 1 {
		t.Fatal("half of a failed save is in use")
	}
}

// Copying the settings for a backup holds up neither reading nor writing
// them, so a call that comes in during the copy does not wait.
func TestACallNeverWaitsForABackup(t *testing.T) {
	ctx := t.Context()
	path, key := filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32)
	db, err := openSessionDB(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "CREATE TABLE filler (value BLOB); CREATE TABLE calls (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		if _, err := db.ExecContext(ctx, "INSERT INTO filler VALUES (randomblob(262144))"); err != nil {
			t.Fatal(err)
		}
	}
	manager := &backupManager{db: db, state: path, key: key}
	copied := filepath.Join(t.TempDir(), "copy.db")
	steps, slowest := 0, time.Duration(0)
	err = manager.copyLive(ctx, copied, func() {
		steps++
		if steps > 3 { // later writes would start the copy again each time
			return
		}
		begin := time.Now()
		if _, err := db.ExecContext(ctx, "INSERT INTO calls VALUES (?)", steps); err != nil {
			t.Error("a call could not save during the copy:", err)
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM calls").Scan(&n); err != nil || n != steps {
			t.Error("a call could not read during the copy:", n, err)
		}
		slowest = max(slowest, time.Since(begin))
	})
	if err != nil {
		t.Fatal(err)
	}
	if steps < 5 || slowest > time.Second {
		t.Fatalf("%d steps, a call waited %v", steps, slowest)
	}
	check, err := openSessionDB(copied, key)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var calls, filler int
	var state string
	if err := check.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM calls), (SELECT count(*) FROM filler)").Scan(&calls, &filler); err != nil || calls != 3 || filler != 8 {
		t.Fatal("the copy is not whole:", calls, filler, err)
	}
	if err := check.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&state); err != nil || state != "ok" {
		t.Fatal(state, err)
	}
	if other, err := openSessionDB(copied, strings.Repeat("b2", 32)); err == nil {
		if err := other.QueryRowContext(ctx, "SELECT count(*) FROM calls").Scan(&calls); err == nil {
			t.Fatal("the copy is not encrypted with the same key")
		}
		other.Close()
	}
}

// The checksum that decides whether to send comes from the same copy as the
// backup: a change to a caller list counts, what changes by itself does not,
// and nobody can work out the settings from it without the backup key.
func TestBackupFingerprint(t *testing.T) {
	ctx, key := t.Context(), []byte("a key made from the backup password")
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(ctx, db, "", "6001", "admin password for the checksum", "shared SIP password for the sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlstore.NewWithDB(db, "sqlite3", nil).Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	sum := func(key []byte) string {
		t.Helper()
		callers, err := openCallerLists(ctx, db, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		made, err := fingerprint(ctx, db, key, backupLists{Allow: callers.list(), Block: callers.blocked.list()})
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	first := sum(key)
	if err := passwords.noteCall(ctx, callLogEntry{At: time.Now(), Caller: "Mum"}); err != nil {
		t.Fatal(err)
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.Menu.Simple = true }); err != nil {
		t.Fatal(err)
	}
	if sum(key) != first {
		t.Fatal("a call or the menu counts as a changed setting")
	}
	if sum([]byte("another key")) == first {
		t.Fatal("the checksum does not depend on the key")
	}
	callers, err := openCallerLists(ctx, db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := callers.blocked.change("", &caller{Phone: "+447700900999"}); err != nil {
		t.Fatal(err)
	}
	second := sum(key)
	if second == first {
		t.Fatal("a newly blocked caller does not count")
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.OutgoingCalls = !v.OutgoingCalls }); err != nil {
		t.Fatal(err)
	}
	if sum(key) == second {
		t.Fatal("a changed setting does not count")
	}
	// Who may open which page is more than a menu (CodeRabbit, PR #32).
	household, err := newHouseholdPassword("three little words")
	if err != nil {
		t.Fatal(err)
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.Household = household }); err != nil {
		t.Fatal(err)
	}
	third := sum(key)
	if err := passwords.update(ctx, func(v *passwordValues) { v.Menu.Simple = !v.Menu.Simple }); err != nil {
		t.Fatal(err)
	}
	if sum(key) != third {
		t.Fatal("showing every page counts as a changed setting")
	}
	if err := passwords.update(ctx, func(v *passwordValues) { v.Menu.Chosen, v.Menu.Pages = true, []string{"callers"} }); err != nil {
		t.Fatal(err)
	}
	if sum(key) == third {
		t.Fatal("a page closed to the household does not count")
	}
}
