package main

import (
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
	if err := saveGreeting(ctx, db, voicemailWAV(make([]byte, 64000), 16000)); err != nil {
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
	if greeting, err := loadGreeting(ctx, copied); err != nil || len(greeting) != 64044 {
		t.Fatal("the backup has no greeting:", len(greeting), err)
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

	// While a call is in progress it waits, and goes as soon as it has ended.
	busy.Store(true)
	runCtx, stop := context.WithCancel(ctx)
	ticks := make(chan time.Time)
	done := make(chan struct{})
	now := morning.AddDate(0, 0, 11)
	go func() { mailer.run(runCtx, func() time.Time { return now }, ticks); close(done) }()
	ticks <- now
	ticks <- now
	if count.Load() != 2 {
		t.Fatal("a backup was made during a call")
	}
	busy.Store(false)
	ticks <- now
	ticks <- now
	stop()
	<-done
	if len(sent) != 3 {
		t.Fatalf("%d backups after the call, want 3", len(sent))
	}
}
