package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/polymorfa/hypermeow/store/sqlstore"
)

// backupMail is what Ringmeow keeps to e-mail encrypted backups by itself.
// The backup password is never kept: only the key made from it, which opens
// backups made with it and nothing else. It is the same key a restore makes
// from the password, so an e-mailed backup opens like a downloaded one.
type backupMail struct {
	Salt    []byte    `json:",omitempty"`
	Key     []byte    `json:",omitempty"`
	Sent    time.Time `json:",omitzero"`
	Checked string    `json:",omitempty"` // date of the last morning check
	// Settings is a fingerprint of the settings in the last backup, to see
	// whether they have changed since.
	Settings string `json:",omitempty"`
}

func (b backupMail) ready() bool { return len(b.Key) == 32 && len(b.Salt) == 16 }

const (
	// backupMailHour is when the morning check runs, by the clock here.
	backupMailHour = 5
	// maxBackupMail is the largest backup sent: most mail providers refuse
	// more than about 25 MB, and e-mail makes a file a third larger.
	maxBackupMail = 18 << 20
)

// newBackupMailKey makes the key for a new backup password.
func newBackupMailKey(password string) (backupMail, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return backupMail{}, err
	}
	key, err := backupKey(password, salt)
	if err != nil {
		return backupMail{}, err
	}
	return backupMail{Salt: salt, Key: key}, nil
}

// checkBackupMailPassword checks the form's backup password before anything
// is saved. A blank one keeps the saved one.
func checkBackupMailPassword(on, saved bool, password, confirmation string) error {
	switch {
	case !on || (password == "" && confirmation == "" && saved):
		return nil
	case password == "" && confirmation == "":
		return errors.New("Not saved yet. Choose a backup password for the e-mailed backups. You need it to open them.")
	case password != confirmation:
		return errors.New("Not saved yet. The two backup passwords are not the same.")
	case len(password) < 16 || len(password) > 256:
		return errors.New("Not saved yet. The backup password needs 16 to 256 characters.")
	}
	return nil
}

// backupMailer e-mails encrypted backups.
type backupMailer struct {
	backup    *backupManager
	passwords *adminPasswords
	callers   *allowedCallers
	ports     servicePorts
	send      func(context.Context, alertSettings, string, string, mailFile) error
	// busy reports, without waiting, whether a call is in progress: copying
	// the settings waits until it has ended.
	busy func() bool
}

// fingerprint is a checksum of the settings a backup holds, without what
// changes by itself, such as Call history. Everything comes from copied, the
// copy of the database the backup is made from, so it says exactly what that
// backup holds, and reading it holds up nothing. key makes the checksum
// useless to anyone without it.
func fingerprint(ctx context.Context, copied *sql.DB, key []byte, lists backupLists) (string, error) {
	var saved []byte
	if err := copied.QueryRowContext(ctx, `SELECT value FROM ringmeow_credentials WHERE id=1`).Scan(&saved); err != nil {
		return "", err
	}
	var values passwordValues
	if err := json.Unmarshal(saved, &values); err != nil {
		return "", err
	}
	values.RecentCalls, values.DNDHistory, values.CallListsSent = nil, nil, callListsSent{}
	values.LastBackup, values.SeenVersion, values.UpdateMailVersion = time.Time{}, "", ""
	values.MFA.LastStep, values.GuidePending, values.BackupMail, values.Menu = 0, false, backupMail{}, values.Menu.everyday()
	if !values.Household.set() { // then the pages only say what the menu shows
		values.Menu = menuSettings{}
	}
	greetings, err := loadGreetings(ctx, copied)
	if err != nil {
		return "", err
	}
	devices, err := sqlstore.NewWithDB(copied, "sqlite3", nil).GetAllDevices(ctx)
	if err != nil {
		return "", err
	}
	var linked []string
	for _, device := range devices {
		if device.ID != nil {
			linked = append(linked, device.ID.String())
		}
	}
	data, err := json.Marshal([]any{values, lists, greetings, linked})
	if err != nil {
		return "", err
	}
	sum := hmac.New(sha256.New, key)
	sum.Write(data)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// backupMailDue says whether the morning check has to send a backup: a week
// or a month after the last one, or when the settings have changed since.
func backupMailDue(s alertSettings, saved backupMail, fingerprint string, now time.Time) bool {
	next := saved.Sent.In(now.Location())
	if s.BackupMonthly {
		next = next.AddDate(0, 1, 0)
	} else {
		next = next.AddDate(0, 0, 7)
	}
	day := func(t time.Time) string { return t.Format(time.DateOnly) }
	return saved.Sent.IsZero() || day(now) >= day(next) || !hmac.Equal([]byte(saved.Settings), []byte(fingerprint))
}

// check runs the morning check once a day from backupMailHour, also later in
// the day if this computer was off. It reports whether to try again soon.
func (m *backupMailer) check(ctx context.Context, now time.Time) (retry bool) {
	values := m.passwords.snapshot()
	today := now.Format(time.DateOnly)
	if !values.Alerts.BackupMail || !values.Alerts.mailReady() || !values.BackupMail.ready() || values.BackupMail.Checked == today || now.Hour() < backupMailHour {
		return false
	}
	_, err := m.make(ctx, now, false)
	if err != nil && ctx.Err() == nil {
		log.Print("The backup could not be e-mailed; trying again in 30 minutes. ", err)
	}
	return err != nil
}

// mail makes a backup and e-mails it now. to is where it went.
func (m *backupMailer) mail(ctx context.Context, now time.Time) (to string, err error) {
	return m.make(ctx, now, true)
}

// make copies the settings, and e-mails them as a backup if one is due or
// wanted now.
func (m *backupMailer) make(ctx context.Context, now time.Time, wanted bool) (to string, err error) {
	if !m.backup.mu.TryLock() {
		return "", errors.New("A backup or restore is already in progress.")
	}
	defer m.backup.mu.Unlock()
	values := m.passwords.snapshot()
	if !values.BackupMail.ready() {
		return "", errors.New("Choose a backup password first.")
	}
	if m.callers.invalidFile() || m.callers.blocked.invalidFile() {
		return "", errors.New("A caller list cannot be read. Correct it under Call forwarding.")
	}
	copied, dir, close, err := m.backup.liveCopy(ctx)
	if err != nil {
		return "", errors.New("The settings could not be copied. Check the free storage under System.")
	}
	defer close()
	// The caller lists too: dir holds no list files, so only the copy is read.
	callers, err := openCallerLists(ctx, copied, dir)
	if err != nil {
		return "", errors.New("The caller lists could not be read.")
	}
	lists := backupLists{Allow: callers.list(), Block: callers.blocked.list()}
	settings, err := fingerprint(ctx, copied, values.BackupMail.Key, lists)
	if err != nil {
		return "", errors.New("The settings could not be read.")
	}
	today := now.Format(time.DateOnly)
	if !wanted && !backupMailDue(values.Alerts, values.BackupMail, settings, now) {
		return "", m.passwords.update(ctx, func(v *passwordValues) {
			// A new password or address saved meanwhile still needs its first
			// backup today.
			if bytes.Equal(v.BackupMail.Key, values.BackupMail.Key) && v.Alerts.To == values.Alerts.To {
				v.BackupMail.Checked = today
			}
		})
	}
	payload, err := m.backup.payloadFrom(ctx, copied, dir, lists, m.ports)
	if err != nil {
		return "", errors.New("The backup could not be made. Check the free storage under System.")
	}
	data, err := sealBackupWithKey(payload, values.BackupMail.Key, values.BackupMail.Salt)
	if err != nil {
		return "", err
	}
	if len(data) > maxBackupMail {
		return "", fmt.Errorf("The backup is %d MB, too large to e-mail. Download it under Backup and restore instead.", len(data)>>20)
	}
	// Making the backup takes a moment: send it by the settings as they are
	// now, or not at all if it was turned off or has a new password.
	latest := m.passwords.snapshot()
	if !latest.Alerts.BackupMail || !latest.Alerts.mailReady() || !bytes.Equal(latest.BackupMail.Key, values.BackupMail.Key) {
		return "", errors.New("The e-mail settings were changed while the backup was being made.")
	}
	subject, text := backupMailText(now, latest.Alerts.BackupMonthly)
	file := mailFile{Name: "ringmeow-" + now.UTC().Format("20060102-150405") + ".ringmeow-backup", Type: "application/octet-stream", Data: data}
	if err := m.send(ctx, latest.Alerts, subject, text, file); err != nil {
		return "", err
	}
	if err := m.passwords.update(ctx, func(v *passwordValues) {
		// Sending can take minutes. A new password or address saved
		// meanwhile has not had a backup yet, so the next check sends one.
		if bytes.Equal(v.BackupMail.Key, values.BackupMail.Key) && v.Alerts.To == latest.Alerts.To {
			v.BackupMail.Sent, v.BackupMail.Checked, v.BackupMail.Settings = now.UTC(), today, settings
		}
	}); err != nil {
		log.Print("The backup was e-mailed, but that could not be noted.")
	}
	return latest.Alerts.To, nil
}

func backupMailText(now time.Time, monthly bool) (subject, text string) {
	often := "week"
	if monthly {
		often = "month"
	}
	return "Ringmeow: backup of " + now.Format("2 January 2006"),
		"Your encrypted Ringmeow backup is attached.\n\n" +
			"To use it: in the Ringmeow Dashboard open Backup and restore, choose this file under Restore a backup and enter your backup password. " +
			"WhatsApp may need linking again.\n\n" +
			"The backup cannot be opened without the backup password, and nobody can recover it for you. Voicemail messages are not in it.\n\n" +
			"You get a backup every " + often + ", and the morning after you change a setting, because backup e-mails are ticked under Alerts in the Ringmeow Dashboard.\n"
}

// run checks every minute whether the morning check is due, until ctx ends.
func (m *backupMailer) run(ctx context.Context, now func() time.Time, tick <-chan time.Time) {
	var failed time.Time
	for {
		current := now()
		// While a call is in progress it looks again every minute; after a
		// failure, every 30 minutes.
		if (failed.IsZero() || current.Sub(failed).Abs() >= 30*time.Minute) && !m.busy() {
			failed = time.Time{}
			if m.check(ctx, current) {
				failed = current
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}
