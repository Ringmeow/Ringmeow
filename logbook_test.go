package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogBookKeepsNewestMessagesAndWritesTheJournal(t *testing.T) {
	var journal bytes.Buffer
	b := newLogBook(&journal)
	for i := range maxLogEntries + 10 {
		fmt.Fprintf(b, "message %d\n", i)
	}
	entries := b.list()
	if len(entries) != maxLogEntries || entries[0].Text != fmt.Sprint("message ", maxLogEntries+9) || entries[len(entries)-1].Text != "message 10" {
		t.Fatalf("kept %d, newest %q, oldest %q", len(entries), entries[0].Text, entries[len(entries)-1].Text)
	}
	if !strings.Contains(journal.String(), "message 0\n") {
		t.Fatal("every message must still reach the journal")
	}
	fmt.Fprint(b, "\n  \n")
	if len(b.list()) != maxLogEntries || b.list()[0].Text != fmt.Sprint("message ", maxLogEntries+9) {
		t.Fatal("blank messages must not be kept")
	}
}

func TestLogLinesHideWebAddressPathsAndStayShort(t *testing.T) {
	got := cleanLogLine("Sent to http://192.168.1.20:8123/api/webhook/secret-id?x=1 and HTTPS://ha.local/a/b ok\n")
	if got != "Sent to http://192.168.1.20:8123 and HTTPS://ha.local ok" {
		t.Fatalf("%q", got)
	}
	long := cleanLogLine(strings.Repeat("é", maxLogLine))
	if len(long) > maxLogLine+len("…") || !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, "é") {
		t.Fatalf("long line %d bytes", len(long))
	}
	for _, r := range strings.TrimSuffix(long, "…") {
		if r != 'é' {
			t.Fatal("a long line was cut inside a character")
		}
	}
	if cleanLogLine("two\nlines\r\n") != "two lines" {
		t.Fatal("a message must stay on one line")
	}
}

func TestLogLevelsFromRealMessages(t *testing.T) {
	cases := map[string]string{
		"Ringmeow 1.0.20-1 started":                                                          logLevelInfo,
		"Home is connected to WhatsApp.":                                                     logLevelInfo,
		"SIP phone at 192.168.1.60 is online (logged in as 6001).":                           logLevelInfo,
		"Refreshed the WhatsApp linked-device version.":                                      logLevelInfo,
		"Home was disconnected from WhatsApp; Ringmeow is reconnecting.":                     logLevelWarning,
		"SIP phone at 192.168.1.60 logged out (6001).":                                       logLevelWarning,
		"Optional Dashboard port 443 is unavailable; the selected port 80 remains active.":   logLevelWarning,
		"Default SIP port 5060 is in use. Ringmeow will use 15061.":                          logLevelWarning,
		"Ringmeow Dashboard authentication rate limited from 192.168.1.9":                    logLevelWarning,
		"Call webhook: too many calls are waiting to be sent, so one was skipped.":           logLevelWarning,
		"Ringmeow Dashboard authentication failed from 192.168.1.9":                          logLevelError,
		"Could not save the recent call list":                                                logLevelError,
		"Call webhook to 192.168.1.20:8123 failed after 3 tries: it answered 404 Not Found":  logLevelError,
		"SIP TLS: peer rejected the certificate":                                             logLevelError,
		"Saved SIP address unavailable. SIP paused until the network settings are repaired.": logLevelError,
	}
	for text, want := range cases {
		if got := logLevel(text); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}

func TestLogBookSurvivesRestartsButNotBackups(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("e5", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first := newLogBook(&bytes.Buffer{})
	fmt.Fprintln(first, "before the database opened")
	if err := first.attach(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(first, "after the database opened")
	first.detach()
	fmt.Fprintln(first, "after closing: kept in memory only")

	second := newLogBook(&bytes.Buffer{})
	fmt.Fprintln(second, "new start")
	if err := second.attach(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, entry := range second.list() {
		texts = append(texts, entry.Text)
	}
	if strings.Join(texts, "|") != "new start|after the database opened|before the database opened" {
		t.Fatalf("after restart: %v", texts)
	}
	if err := second.clear(t.Context()); err != nil {
		t.Fatal(err)
	}
	second.detach()
	third := newLogBook(&bytes.Buffer{})
	if err := third.attach(t.Context(), db); err != nil || len(third.list()) != 0 {
		t.Fatalf("cleared log came back: %v %v", third.list(), err)
	}
	third.detach()
	// Give the log some pages, so dropping it frees them.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO `+logTable+` (id, value) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value`, bytes.Repeat([]byte("old log "), 4096)); err != nil {
		t.Fatal(err)
	}
	if err := dropLogFromBackup(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var free int
	if err := db.QueryRowContext(t.Context(), "PRAGMA freelist_count").Scan(&free); err != nil || free != 0 {
		t.Fatalf("the backup copy kept %d free pages with old log content (%v)", free, err)
	}
	var tables int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name = ?", logTable).Scan(&tables); err != nil || tables != 0 {
		t.Fatal("the log must be left out of backups")
	}
}

func TestLogRowsSayTodayAndYesterday(t *testing.T) {
	zone := time.FixedZone("GMT", 0)
	now := time.Date(2026, 12, 24, 18, 0, 0, 0, zone)
	rows := logRows([]logEntry{
		{At: now.Add(-time.Hour), Level: logLevelError, Text: "a"},
		{At: now.Add(-20 * time.Hour), Level: logLevelInfo, Text: "b"},
		{At: now.Add(-50 * time.Hour), Level: logLevelWarning, Text: "c"},
	}, zone, now)
	if rows[0].Time != "Today 17:00:00" || rows[1].Time != "Yesterday 22:00:00" || rows[2].Time != "Tue 22 Dec 16:00:00" || rows[0].Level != logLevelError {
		t.Fatalf("%+v", rows)
	}
}

func TestDashboardLogSection(t *testing.T) {
	var buf bytes.Buffer
	view := dashboardView{Version: "1.0.20-1", DNDOverview: "Off", LogRows: []logRow{{Time: "Today 17:00:00", Level: logLevelError, Text: "Could not <b>save</b>"}}}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{`data-dashboard-view="log"`, `<a href="#log">`, `<li class="log-error">`, "Could not &lt;b&gt;save&lt;/b&gt;", `action="/log/clear"`, "not in backups"} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
	if dashboardSection("/log/clear", "") != "log" {
		t.Fatal("clearing the log must return to the log page")
	}
}

// Secrets in user information, query strings and name=value pairs never
// reach the Dashboard log or the journal. The values are made up.
func TestLogRemovesSecretsBeforeBothOutputs(t *testing.T) {
	inputs := []string{
		"Could not reach https://device.local?token=SAMPLE1 just now",
		"Could not reach https://user:SAMPLE2@device.local/path today",
		"Could not reach http://SAMPLE3@192.168.1.20:8123/x#SAMPLE4",
		"Login failed: password=SAMPLE5 api_key=SAMPLE6\nsecond line token=SAMPLE7",
		`Account Home password="SAMPLE8 with spaces" and secret='SAMPLE9'`,
		`Reply {"token": "SAMPLE10", "ok": true}`,
		`Escaped password="ab\"SAMPLE11" end`,
		`JSON {"password":"a\\\"SAMPLE12\\\\", "ok": true}`,
		`Single secret='it\'s SAMPLE13' end`,
		`Unclosed token="SAMPLE14 and more`,
		`Backslash password="SAMPLE15\\" end`,
		`URL {"password":"https://device.local/path\"SAMPLE16","ok":true}`,
	}
	var journal bytes.Buffer
	b := newLogBook(&journal)
	for _, in := range inputs {
		if n, err := b.Write([]byte(in + "\n")); err != nil || n != len(in)+1 {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	all := journal.String()
	for _, e := range b.list() {
		all += "\n" + e.Text
	}
	for i := 16; i >= 1; i-- { // highest first, so SAMPLE16 is not reported as SAMPLE1
		if secret := fmt.Sprintf("SAMPLE%d", i); strings.Contains(all, secret) {
			t.Fatalf("%s survived:\n%s", secret, all)
		}
	}
	for _, want := range []string{"https://device.local just now", "https://device.local today", "http://192.168.1.20:8123", "password=… api_key=…", "second line token=…", "Account Home password=… and secret=…", `Reply {"token": …, "ok": true}`,
		"Escaped password=… end", `JSON {"password":…, "ok": true}`, "Single secret=… end", "Unclosed token=…", "Backslash password=… end", `URL {"password":…,"ok":true}`} {
		if !strings.Contains(all, want) {
			t.Fatalf("want %q in:\n%s", want, all)
		}
	}
	if !strings.Contains(journal.String(), "\nsecond line") {
		t.Fatalf("the journal should keep line breaks: %q", journal.String())
	}
}

// A save in progress holds its copy until it is written, so a log cleared
// meanwhile is never overwritten by the older copy.
func TestLogSavesNeverOverwriteANewerCopy(t *testing.T) {
	b := newLogBook(&bytes.Buffer{})
	b.flushing.Lock() // an older save is in progress
	cleared := make(chan struct{})
	go func() {
		_ = b.clear(t.Context()) // must wait for the save in progress
		close(cleared)
	}()
	select {
	case <-cleared:
		t.Fatal("clear did not wait for the save in progress")
	case <-time.After(100 * time.Millisecond):
	}
	b.flushing.Unlock()
	<-cleared
}

// Clearing a log that has no database yet must not report success.
func TestLogClearWithoutDatabaseSaysNotSaved(t *testing.T) {
	b := newLogBook(&bytes.Buffer{})
	if _, err := b.Write([]byte("a message\n")); err != nil {
		t.Fatal(err)
	}
	if err := b.clear(t.Context()); !errors.Is(err, errLogNotSaved) {
		t.Fatalf("clear without a database = %v, want errLogNotSaved", err)
	}
}
