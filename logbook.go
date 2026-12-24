package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The Dashboard log keeps Ringmeow's latest messages, the same ones the
// systemd journal gets, so the owner can see them without a terminal. It is
// kept in the encrypted database, survives restarts and is left out of
// backups, because it belongs to this computer.

const (
	maxLogEntries   = 200
	maxLogLine      = 500
	logFlushEvery   = 10 * time.Second
	logTable        = "ringmeow_log"
	logLevelError   = "error"
	logLevelWarning = "warning"
	logLevelInfo    = "info"
)

type logEntry struct {
	At    time.Time
	Level string
	Text  string
}

// logBook writes every message to out (the journal) and keeps the newest
// maxLogEntries of them.
type logBook struct {
	mu sync.Mutex
	// flushing is held for a whole save, from taking the copy to the
	// database write, so an older copy can never overwrite a newer one (such
	// as a cleared log) and detach waits for a save in progress.
	flushing sync.Mutex
	out      io.Writer
	entries  []logEntry // newest first
	db       *sql.DB
	dirty    bool
	now      func() time.Time
}

// systemLog receives everything written with the log package once main
// points the log output at it.
var systemLog = newLogBook(io.Discard)

func newLogBook(out io.Writer) *logBook {
	return &logBook{out: out, now: time.Now}
}

// logURL matches a web address. Only the scheme and host (with port) are
// kept: user information, the path, the query and the fragment can all hold
// a secret, such as a password or a webhook ID.
var logURL = regexp.MustCompile(`(?i)\b(https?)://(?:[^/?#\s"'<>]*@)?([^/?#@\s"'<>]+)[^\s"'<>]*`)

// errLogNotSaved means the log has no database to be saved in yet.
var errLogNotSaved = errors.New("the log could not be saved")

// logSecretNames are names whose value is likely a secret.
const logSecretNames = `(token|password|passwd|secret|api[_-]?key|key|auth|code)`

// logSecretQuoted matches a secret-looking name followed by = or : and a
// quoted value (which may contain spaces), as in password="a b" or the JSON
// "token": "x". A backslash escapes the next character, so an escaped quote
// does not end the value. A value with no closing quote is removed up to the
// end of the line. logSecret matches the same names with an unquoted value
// after =.
var (
	logSecretQuoted = regexp.MustCompile(`(?i)\b` + logSecretNames + `(["']?\s*[=:]\s*)(?:"(?:[^"\\\n]|\\.)*"?|'(?:[^'\\\n]|\\.)*'?)`)
	logSecret       = regexp.MustCompile(`(?i)\b` + logSecretNames + `=[^\s&"'<>]+`)
)

// redactLog removes web address details and secret-looking values. It keeps
// line breaks, so the journal still gets readable multi-line messages. It
// catches the common forms, not every way a secret could be written, so
// Ringmeow's own messages also avoid including secrets at all.
func redactLog(text string) string {
	// Quoted values go first: shortening a web address inside one could
	// remove an escape and end the quoted value early.
	text = logSecretQuoted.ReplaceAllString(text, "$1$2…")
	text = logURL.ReplaceAllString(text, "$1://$2")
	return logSecret.ReplaceAllString(text, "$1=…")
}

// cleanLogLine makes one short, single-line message for the Dashboard log.
func cleanLogLine(text string) string {
	text = redactLog(text)
	text = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " "))
	if len(text) > maxLogLine {
		cut := maxLogLine
		for cut > 0 && !utf8Start(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// logLevel sorts a message for colouring. Ringmeow's messages are plain
// sentences, so their wording says how serious they are.
func logLevel(text string) string {
	lower := strings.ToLower(text)
	for _, word := range []string{"could not", "cannot", "failed", "gave up", "error", "refused", "invalid", "peer rejected", "paused"} {
		if strings.Contains(lower, word) {
			return logLevelError
		}
	}
	for _, word := range []string{"unavailable", "skipped", "trying again", "still trying", "retry", "disconnected", "logged out", "not sent", "warning", "ignored", "stopped", "timed out", "busy", "in use", "rate limited", "not rung", "silenced"} {
		if strings.Contains(lower, word) {
			return logLevelWarning
		}
	}
	return logLevelInfo
}

// Write is called by the log package once per message. The journal gets the
// message with the same secrets removed as the Dashboard log; a journal that
// is unavailable never stops logging.
func (b *logBook) Write(p []byte) (int, error) {
	_, _ = io.WriteString(b.out, redactLog(string(p)))
	text := cleanLogLine(string(p))
	if text == "" {
		return len(p), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := b.entries
	if len(entries) >= maxLogEntries {
		entries = entries[:maxLogEntries-1]
	}
	b.entries = append([]logEntry{{At: b.now().UTC(), Level: logLevel(text), Text: text}}, entries...)
	b.dirty = true
	return len(p), nil
}

// list returns the kept messages, newest first.
func (b *logBook) list() []logEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]logEntry(nil), b.entries...)
}

// attach loads the messages saved before this start, keeps the ones written
// since, and saves changes every logFlushEvery until ctx ends. Call detach
// before closing db.
func (b *logBook) attach(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+logTable+` (id INTEGER PRIMARY KEY CHECK(id=1), value BLOB NOT NULL)`); err != nil {
		return err
	}
	var saved []logEntry
	var blob []byte
	switch err := db.QueryRowContext(ctx, `SELECT value FROM `+logTable+` WHERE id = 1`).Scan(&blob); err {
	case nil:
		if json.Unmarshal(blob, &saved) != nil {
			saved = nil
		}
	case sql.ErrNoRows:
	default:
		return err
	}
	b.mu.Lock()
	merged := append(append([]logEntry(nil), b.entries...), saved...)
	if len(merged) > maxLogEntries {
		merged = merged[:maxLogEntries]
	}
	b.entries, b.db, b.dirty = merged, db, true
	b.mu.Unlock()
	go func() { // #nosec G118 -- the save loop lives as long as Ringmeow, not one request
		ticker := time.NewTicker(logFlushEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = b.flush(context.Background())
			}
		}
	}()
	return nil
}

// flush saves the messages if they changed.
// flush saves the messages if they changed. It returns an error only when the
// database write failed; the save is then tried again later.
func (b *logBook) flush(ctx context.Context) error {
	b.flushing.Lock()
	defer b.flushing.Unlock()
	b.mu.Lock()
	db, dirty := b.db, b.dirty
	entries := append([]logEntry(nil), b.entries...)
	b.dirty = false
	b.mu.Unlock()
	if !dirty {
		return nil
	}
	if db == nil {
		// Kept dirty, so it is saved once the database is attached.
		b.mu.Lock()
		b.dirty = true
		b.mu.Unlock()
		return errLogNotSaved
	}
	blob, err := json.Marshal(entries)
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err = db.ExecContext(ctx, `INSERT INTO `+logTable+` (id, value) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value`, blob)
	}
	if err != nil {
		// Not logged with the log package, which would only add another
		// unsaved message; try again at the next flush.
		b.mu.Lock()
		b.dirty = true
		b.mu.Unlock()
	}
	return err
}

// detach saves the messages one last time and stops using db.
func (b *logBook) detach() {
	_ = b.flush(context.Background())
	b.mu.Lock()
	b.db = nil
	b.mu.Unlock()
}

// clear forgets every kept message. An error means the empty log could not be
// saved yet (it is tried again later), so old messages could reappear after
// a restart in the meantime.
func (b *logBook) clear(ctx context.Context) error {
	b.mu.Lock()
	b.entries, b.dirty = nil, true
	b.mu.Unlock()
	return b.flush(ctx)
}

// logRow is a message as the Dashboard shows it.
type logRow struct {
	Time  string
	Level string
	Text  string
}

func logRows(entries []logEntry, zone *time.Location, now time.Time) []logRow {
	today := now.In(zone).Format("2006-01-02")
	yesterday := now.In(zone).AddDate(0, 0, -1).Format("2006-01-02")
	rows := make([]logRow, 0, len(entries))
	for _, entry := range entries {
		at := entry.At.In(zone)
		when := at.Format("Mon 2 Jan 15:04:05")
		switch at.Format("2006-01-02") {
		case today:
			when = "Today " + at.Format("15:04:05")
		case yesterday:
			when = "Yesterday " + at.Format("15:04:05")
		}
		rows = append(rows, logRow{Time: when, Level: entry.Level, Text: entry.Text})
	}
	return rows
}

// dropLogFromBackup removes the log from a backup copy of the database, then
// compacts the copy so the log's old pages are not left in the file.
func dropLogFromBackup(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS `+logTable); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `VACUUM`)
	return err
}
