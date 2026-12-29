package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/purpshell/meowcaller"
)

// fakeVoicemailCall plays the caller's side: it hears the greeting, then
// speaks for a while.
type fakeVoicemailCall struct {
	mu       sync.Mutex
	sink     meowcaller.AudioSink
	ready    func()
	answered bool
	refuse   bool
	heard    int           // samples of greeting played
	greeted  chan struct{} // the greeting has ended
}

func (c *fakeVoicemailCall) Receive(sink meowcaller.AudioSink) { c.sink = sink }
func (c *fakeVoicemailCall) OnReady(fn func())                 { c.ready = fn }
func (c *fakeVoicemailCall) Answer() error {
	if c.refuse {
		return errors.New("already answered elsewhere")
	}
	c.answered = true
	c.ready()
	c.ready() // may come more than once
	return nil
}
func (c *fakeVoicemailCall) Play(source meowcaller.AudioSource) *meowcaller.Player {
	go func() {
		for {
			frame, err := source.ReadFrame()
			if err != nil {
				close(c.greeted)
				return
			}
			c.mu.Lock()
			c.heard += len(frame)
			c.mu.Unlock()
		}
	}()
	return meowcaller.NewPlayer()
}

func (c *fakeVoicemailCall) say(frames int, level float32) {
	frame := make([]float32, meowcaller.FrameSamples)
	for i := range frame {
		frame[i] = level
	}
	for range frames {
		_ = c.sink.WriteFrame(frame)
	}
}

func voicemailTestBox(t *testing.T) *voicemailBox {
	t.Helper()
	db, err := openVoicemail(t.Context(), filepath.Join(t.TempDir(), "voicemail.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box := newVoicemailBox(db)
	box.times = voicemailTimes{ready: time.Second, longest: 2 * time.Second, silence: 150 * time.Millisecond, save: 5 * time.Second}
	box.settings.Store(&voicemailSettings{On: true})
	return box
}

func TestVoicemailRecordsAfterTheGreeting(t *testing.T) {
	box := voicemailTestBox(t)
	call := &fakeVoicemailCall{greeted: make(chan struct{})}
	go func() {
		<-call.greeted
		time.Sleep(20 * time.Millisecond)
		call.say(10, 0.2) // 0.6 s of speech, then silence
	}()
	pcm, answered := box.take(t.Context(), call, "")
	if !answered || call.heard < len(box.greeting("")) {
		t.Fatalf("answered %v, greeting played %d of %d samples", answered, call.heard, len(box.greeting("")))
	}
	if want := 6 * voicemailRate * 2 / 10; len(pcm) != want {
		t.Fatalf("message is %d bytes, want %d", len(pcm), want)
	}
	if samples := samplesFromPCM(pcm); samples[100] < 0.19 || samples[100] > 0.21 {
		t.Fatalf("message volume changed: %v", samples[100])
	}
}

// What is said over the greeting is not kept, and a call with nothing said
// leaves no message.
func TestVoicemailKeepsNothingWhenNothingWasSaid(t *testing.T) {
	box := voicemailTestBox(t)
	call := &fakeVoicemailCall{greeted: make(chan struct{})}
	inner := call.greeted
	go func() { <-inner; time.Sleep(20 * time.Millisecond); call.say(5, 0.001); call.say(1, 0.2) }()
	if pcm, answered := box.take(t.Context(), call, ""); !answered || pcm != nil {
		t.Fatalf("kept %d bytes of silence and a click", len(pcm))
	}

	refused := &fakeVoicemailCall{greeted: make(chan struct{}), refuse: true}
	if pcm, answered := box.take(t.Context(), refused, ""); answered || pcm != nil {
		t.Fatal("a call WhatsApp did not let voicemail answer counted as answered")
	}

	hungUp, cancel := context.WithCancel(t.Context())
	early := &fakeVoicemailCall{greeted: make(chan struct{})}
	cancel()
	if pcm, _ := box.take(hungUp, early, ""); pcm != nil {
		t.Fatal("a caller who hung up during the greeting left a message")
	}
}

func TestVoicemailStopsAtTheLongestMessageAndWhenTheCallerHangsUp(t *testing.T) {
	box := voicemailTestBox(t)
	box.times.silence = 10 * time.Second
	call := &fakeVoicemailCall{greeted: make(chan struct{})}
	go func() { <-call.greeted; time.Sleep(20 * time.Millisecond); call.say(100, 0.2) }() // 6 s in one go
	pcm, _ := box.take(t.Context(), call, "")
	if len(pcm) == 0 || len(pcm) > 2*voicemailRate*2 {
		t.Fatalf("message of %d bytes, want at most 2 seconds", len(pcm))
	}

	ctx, hangUp := context.WithCancel(t.Context())
	call = &fakeVoicemailCall{greeted: make(chan struct{})}
	go func() { <-call.greeted; time.Sleep(20 * time.Millisecond); call.say(10, 0.2); hangUp() }()
	if pcm, _ := box.take(ctx, call, ""); len(pcm) != 6*voicemailRate*2/10 {
		t.Fatalf("message of %d bytes after the caller hung up", len(pcm))
	}
}

func TestVoicemailMessagesAreKeptAndExpire(t *testing.T) {
	box := voicemailTestBox(t)
	ctx := t.Context()
	now := time.Now()
	pcm := make([]byte, 1600)
	old := voicemailMessage{ID: "old", At: now.AddDate(0, 0, -31), Caller: "Mum", Seconds: 1}
	if err := box.store(ctx, old, pcm, false); err != nil {
		t.Fatal(err)
	}
	box.save(voicemailMessage{ID: "new", At: now, Account: "441", Caller: "Mum", Number: "+447700900111", Seconds: 1}, pcm)
	box.saving.Wait()
	if err := box.expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	list, err := box.list(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "new" || list[0].Heard || list[0].Number != "+447700900111" {
		t.Fatalf("%+v, %v", list, err)
	}
	wav, _, err := box.audio(ctx, "new")
	if err != nil || len(wav) != 44+len(pcm) || string(wav[:4]) != "RIFF" {
		t.Fatalf("audio: %d bytes, %v", len(wav), err)
	}
	if err := box.markHeard(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	// When full, a heard message goes before a new one, and the message
	// just saved always stays.
	for i := range maxVoicemails {
		if err := box.store(ctx, voicemailMessage{ID: newVoicemailID(), At: now.Add(time.Duration(i+1) * time.Second), Caller: "x"}, pcm, false); err != nil {
			t.Fatal(err)
		}
	}
	list, _ = box.list(ctx)
	if len(list) != maxVoicemails {
		t.Fatalf("%d messages kept, want %d", len(list), maxVoicemails)
	}
	for _, m := range list {
		if m.ID == "new" {
			t.Fatal("the heard message was kept instead of a new one")
		}
	}
	if err := box.store(ctx, voicemailMessage{ID: "late", At: now.AddDate(0, 0, -1), Caller: "x"}, pcm, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.audio(ctx, "late"); err != nil {
		t.Fatal("the message just saved was deleted to make room")
	}
	if err := box.remove(ctx, "all"); err != nil {
		t.Fatal(err)
	}
	if list, _ := box.list(ctx); len(list) != 0 {
		t.Fatal("delete all left messages")
	}
}

func TestVoicemailMailsCarryTheMessageAndSurviveARestart(t *testing.T) {
	box := voicemailTestBox(t)
	box.line = func(string) string { return "Home" }
	ctx, now := t.Context(), time.Now()
	box.settings.Store(&voicemailSettings{On: true, Mail: true})
	alerts := alertSettings{To: "a@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls"}
	pcm := bytes.Repeat([]byte{1, 2}, 900)
	if err := box.store(ctx, voicemailMessage{ID: "one", At: now, Caller: "Mum", Number: "+447700900111", Seconds: 65}, pcm, true); err != nil {
		t.Fatal(err)
	}
	fail := true
	var sent []mailFile
	var texts []string
	send := func(_ context.Context, _ alertSettings, subject, text string, file mailFile) error {
		if fail {
			return errors.New("mail server away")
		}
		sent, texts = append(sent, file), append(texts, subject+"\n"+text)
		return nil
	}
	current := func() alertSettings { return alerts }
	box.sendMails(ctx, current, send, now)
	fail = false
	again := newVoicemailBox(box.db) // as after a restart
	again.line = box.line
	again.settings.Store(&voicemailSettings{On: true, Mail: true})
	again.sendMails(ctx, current, send, now)
	again.sendMails(ctx, current, send, now)
	if len(sent) != 1 || !strings.Contains(texts[0], "voicemail from Mum") || !strings.Contains(texts[0], "1 min 5 s") || !strings.Contains(texts[0], "Line: Home") {
		t.Fatalf("sent %d: %v", len(sent), texts)
	}

	// Unticking the box stops an e-mail already waiting.
	if err := box.store(ctx, voicemailMessage{ID: "two", At: now, Caller: "Mum"}, pcm, true); err != nil {
		t.Fatal(err)
	}
	again.settings.Store(&voicemailSettings{On: true})
	again.sendMails(ctx, current, send, now)
	again.settings.Store(&voicemailSettings{On: true, Mail: true})
	again.sendMails(ctx, current, send, now)
	if len(sent) != 1 {
		t.Fatal("an e-mail was sent after its box was unticked")
	}

	// The e-mail itself: text first, then the sound file, whole.
	parsed, err := mail.ReadMessage(bytes.NewReader(alertMessage(alerts, "Ringmeow: voicemail", "Hello\nthere", now, sent[0])))
	if err != nil {
		t.Fatal(err)
	}
	kind, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || kind != "multipart/mixed" {
		t.Fatal(kind, err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	text, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(text); string(body) != "Hello\r\nthere" {
		t.Fatalf("text part %q", body)
	}
	file, err := parts.NextPart()
	if err != nil || file.FileName() != voicemailFileName(voicemailMessage{At: now}, time.Local) {
		t.Fatalf("%v, %v", file, err)
	}
	body, _ := io.ReadAll(file)
	for _, line := range strings.Split(string(body), "\r\n") {
		if len(line) > 76 {
			t.Fatal("a line of the attachment is too long for e-mail")
		}
	}
	wav, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(body), "\r\n", ""))
	if err != nil || !bytes.Equal(wav, voicemailWAV(pcm, voicemailRate)) {
		t.Fatal("the attachment is not the message", err)
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatal("the e-mail does not end properly", err)
	}
}

// Settings changed while one e-mail is being sent count for the next one.
func TestVoicemailMailsFollowTheSettingsBetweenMessages(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	pcm := make([]byte, 1600)
	fill := func() *voicemailBox {
		box := voicemailTestBox(t)
		box.settings.Store(&voicemailSettings{On: true, Mail: true})
		for i, id := range []string{"one", "two"} {
			if err := box.store(ctx, voicemailMessage{ID: id, At: now.Add(time.Duration(i) * time.Second), Caller: id}, pcm, true); err != nil {
				t.Fatal(err)
			}
		}
		return box
	}
	alerts := alertSettings{To: "old@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls"}
	var to []string
	send := func(_ context.Context, s alertSettings, _, _ string, _ mailFile) error {
		to = append(to, s.To)
		alerts.To = "new@example.com"
		return nil
	}
	fill().sendMails(ctx, func() alertSettings { return alerts }, send, now)
	if len(to) != 2 || to[0] != "old@example.com" || to[1] != "new@example.com" {
		t.Fatalf("sent to %v", to)
	}

	box := fill()
	count := 0
	box.sendMails(ctx, func() alertSettings { return alerts }, func(context.Context, alertSettings, string, string, mailFile) error {
		count++
		box.settings.Store(&voicemailSettings{On: true})
		return nil
	}, now)
	box.settings.Store(&voicemailSettings{On: true, Mail: true})
	box.sendMails(ctx, func() alertSettings { return alerts }, func(context.Context, alertSettings, string, string, mailFile) error { count++; return nil }, now)
	if count != 1 {
		t.Fatalf("%d e-mails sent, want only the one before the box was unticked", count)
	}

	// Settings emptied in between: the second waits.
	box, count = fill(), 0
	box.sendMails(ctx, func() alertSettings { return alerts }, func(context.Context, alertSettings, string, string, mailFile) error {
		count++
		alerts.To = ""
		return nil
	}, now)
	if count != 1 {
		t.Fatalf("%d e-mails sent without an address", count)
	}
}

// CodeRabbit, PR #32: an address that does not work must not hold up the
// messages for others, and a message nobody was told about still gets its
// missed-call e-mail.
func TestOneBadVoicemailAddress(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	box := voicemailTestBox(t)
	box.settings.Store(&voicemailSettings{On: true, Mail: true, MailTo: map[string]string{"441": "wrong@example.com"}})
	store := func(id, account string, at time.Time) {
		t.Helper()
		if err := box.store(ctx, voicemailMessage{ID: id, Account: account, At: at}, make([]byte, 1600), true); err != nil {
			t.Fatal(err)
		}
	}
	store("a", "441", now)
	store("b", "441", now)
	store("c", "442", now)
	alerts := alertSettings{To: "me@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls"}
	var tried, given []string
	box.notMailed = func(m voicemailMessage) { given = append(given, m.ID) }
	round := func(now time.Time) {
		t.Helper()
		tried = nil
		box.sendMails(ctx, func() alertSettings { return alerts }, func(_ context.Context, s alertSettings, _, _ string, file mailFile) error {
			tried = append(tried, s.To)
			if len(file.Data) != wavHeader+1600 {
				t.Error("without its recording")
			}
			if s.To == "wrong@example.com" {
				return errors.New("no such mailbox")
			}
			return nil
		}, now)
	}
	round(now)
	if !slices.Equal(tried, []string{"wrong@example.com", "me@example.com"}) || len(given) != 0 {
		t.Fatal(tried, given)
	}
	round(now.Add(5 * time.Minute))
	if !slices.Equal(tried, []string{"wrong@example.com"}) {
		t.Fatal("the next round:", tried)
	}
	round(now.Add(voicemailMailAge + time.Minute))
	if !slices.Equal(given, []string{"a", "b"}) {
		t.Fatal("given up:", given)
	}
	if round(now.Add(voicemailMailAge + time.Hour)); len(tried) != 0 {
		t.Fatal("tried for ever")
	}
}

// CodeRabbit and Codex, PR #32: a restored backup may name another address.
// Nothing recorded before the restore goes there, however late it was saved.
func TestWaitingVoicemailMailsEndWithARestore(t *testing.T) {
	ctx, now, folder := t.Context(), time.Now(), t.TempDir()
	passwords, _ := testPasswords(t)
	state, path, key := filepath.Join(folder, "session.db"), filepath.Join(folder, "voicemail.db"), strings.Repeat("a1", 32)
	alerts := alertSettings{To: "restored@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls"}
	if err := passwords.update(ctx, func(p *passwordValues) { p.Voicemail = voicemailSettings{On: true, Mail: true} }); err != nil {
		t.Fatal(err)
	}
	sent := 0
	start := func() *voicemailBox {
		t.Helper()
		sent = 0
		box := startVoicemail(ctx, passwords, path, key, state+restoredMarker)
		box.sendMails(ctx, func() alertSettings { return alerts }, func(context.Context, alertSettings, string, string, mailFile) error { sent++; return nil }, now)
		return box
	}
	leave := func(box *voicemailBox, id string) {
		t.Helper()
		if message := box.save(voicemailMessage{ID: id, At: now}, make([]byte, 1600)); true {
			<-message.done
			if !message.kept {
				t.Fatal("not saved")
			}
		}
	}
	box := start()
	leave(box, "before")
	for name, data := range map[string]string{state: "old", state + ".restore": "from the backup"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	leave(box, "after the restore was prepared")
	box.close()
	if err := activateRestore(state, folder); err != nil {
		t.Fatal(err)
	}
	if now, err := os.ReadFile(state); err != nil || string(now) != "from the backup" {
		t.Fatal("not restored:", err)
	}
	// They cannot be taken off the list: no e-mails at all, also at the next
	// start.
	break_ := func(sql string) {
		t.Helper()
		db, err := openVoicemail(ctx, path, key)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	break_(`CREATE TRIGGER stuck BEFORE UPDATE ON voicemail BEGIN SELECT RAISE(ABORT, 'disk'); END`)
	for range 2 {
		if box = start(); sent != 0 {
			t.Fatal("sent to the restored address")
		}
		box.close()
	}
	break_(`DROP TRIGGER stuck`)
	box = start()
	if sent != 0 {
		t.Fatal("sent to the restored address once it worked again")
	}
	if messages, err := box.list(ctx); err != nil || len(messages) != 2 {
		t.Fatal("the messages must stay in the Dashboard:", len(messages), err)
	}
	// From now on as usual, also after another start.
	leave(box, "later")
	box.close()
	box = start()
	if sent != 1 {
		t.Fatal("new messages are not e-mailed after a restore:", sent)
	}
	box.close()
}

// CodeRabbit, PR #32: Call history must not name a message that is not
// there, and the missed-call e-mail goes by what this message was saved with.
func TestCallHistoryWaitsForTheMessage(t *testing.T) {
	type entry struct {
		outcome string
		seconds int
		mailed  bool
	}
	box, entries := voicemailTestBox(t), make(chan entry, 1)
	saving := time.Duration(0) // at least
	b := &bridge{voicemail: box, logCall: func(_ string, _ caller, outcome string, seconds int, mailed bool, ended time.Time) {
		if late := time.Since(ended); late < saving {
			t.Errorf("logged %v after the end of the call, but it was still being saved then", late)
		}

		entries <- entry{outcome, seconds, mailed}
	}}
	keep := func(id string) entry {
		t.Helper()
		b.recordMessage("id", caller{}, box.save(voicemailMessage{ID: id, At: time.Now(), Seconds: 7}, make([]byte, 1600)))
		box.settings.Store(&voicemailSettings{On: true, Mail: true}) // too late for this one
		select {
		case e := <-entries:
			return e
		case <-time.After(20 * time.Second):
			t.Fatal("no entry")
			return entry{}
		}
	}
	if got := keep("one"); got != (entry{callVoicemail, 7, false}) {
		t.Error(got)
	}
	if got := keep("two"); got != (entry{callVoicemail, 7, true}) {
		t.Error(got)
	}
	// Busy for a moment: saved on the next try.
	box.times.save = 3 * time.Second
	break_ := func(sql string) {
		t.Helper()
		if _, err := box.db.ExecContext(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	break_(`ALTER TABLE voicemail RENAME TO away`)
	time.AfterFunc(600*time.Millisecond, func() { _, _ = box.db.Exec(`ALTER TABLE away RENAME TO voicemail`) })
	saving = 400 * time.Millisecond
	if got := keep("three"); got != (entry{callVoicemail, 7, true}) {
		t.Error("after a retry:", got)
	}
	saving = 0
	break_(`DROP TABLE voicemail`)
	box.times.save = 200 * time.Millisecond
	if got := keep("four"); got != (entry{callNotAnswered, 0, false}) {
		t.Error("never saved:", got)
	}
}

type ringingCall struct{ phase meowcaller.CallPhase }

func (c ringingCall) State() meowcaller.CallPhase { return c.phase }

// The wait is shared by calls that ring the phones and calls that do not.
func TestVoicemailTurnedOffWhileACallRings(t *testing.T) {
	box := voicemailTestBox(t)
	b := &bridge{voicemail: box}
	offered := time.Now().Add(-box.after() + 60*time.Millisecond) // due in 60 ms
	if !b.untilVoicemail(t.Context(), ringingCall{meowcaller.CallPhaseRinging}, offered, b.voicemail.after()) {
		t.Fatal("voicemail did not take a ringing call")
	}
	if time.Since(offered) < box.after() {
		t.Fatal("voicemail did not wait its full time")
	}
	if b.untilVoicemail(t.Context(), ringingCall{meowcaller.CallPhaseEnded}, offered, b.voicemail.after()) {
		t.Fatal("voicemail took a call that had ended")
	}
	offered = time.Now().Add(-box.after() + 60*time.Millisecond)
	time.AfterFunc(20*time.Millisecond, func() { box.settings.Store(&voicemailSettings{}) })
	if b.untilVoicemail(t.Context(), ringingCall{meowcaller.CallPhaseRinging}, offered, b.voicemail.after()) {
		t.Fatal("voicemail took a call after it was turned off")
	}
}

func TestGreetingFormat(t *testing.T) {
	if samples, err := parseGreeting(readyMadeGreetingWAV); err != nil || len(samples) < 4*16000 || len(readyMadeGreeting()) != len(samples) {
		t.Fatal("the ready-made greeting cannot be used:", len(samples), err)
	}
	second := make([]byte, 32000)
	good := voicemailWAV(second, 16000)
	if samples, err := parseGreeting(good); err != nil || len(samples) != 16000 {
		t.Fatal(len(samples), err)
	}
	// A file with another block before the sound.
	extra := append(append(append([]byte{}, good[:36]...), "LIST\x03\x00\x00\x00abc\x00"...), good[36:]...)
	if samples, err := parseGreeting(extra); err != nil || len(samples) != 16000 {
		t.Fatal(len(samples), err)
	}
	stereo := bytes.Clone(good)
	stereo[22] = 2
	for name, bad := range map[string][]byte{
		"empty": nil, "not sound": []byte("hello, this is not a sound file"), "another rate": voicemailWAV(second, 44100), "stereo": stereo,
		"cut short": good[:1000], "too short": voicemailWAV(second[:1000], 16000), "too long": voicemailWAV(make([]byte, 61*32000), 16000),
		"no format": append(append([]byte{}, good[:12]...), good[36:]...),
	} {
		if _, err := parseGreeting(bad); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Each account's messages go to its own address, or to the one under Alerts.
func TestVoicemailMailsGoToEachAccountsAddress(t *testing.T) {
	box := voicemailTestBox(t)
	wanted, err := voicemailSettings{On: true, Mail: true, MailTo: map[string]string{"441": " shop@example.com ", "442": ""}}.validate()
	if err != nil || len(wanted.MailTo) != 1 {
		t.Fatal(wanted, err)
	}
	if _, err := (voicemailSettings{MailTo: map[string]string{"441": "not an address"}}).validate(); err == nil {
		t.Fatal("something that is not an address was accepted")
	}
	box.settings.Store(&wanted)
	for i, account := range []string{"441", "442"} {
		if err := box.store(t.Context(), voicemailMessage{ID: account, Account: account, At: time.Unix(int64(i), 0)}, make([]byte, 1600), true); err != nil {
			t.Fatal(err)
		}
	}
	var to []string
	alerts := alertSettings{To: "me@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls"}
	box.sendMails(t.Context(), func() alertSettings { return alerts }, func(_ context.Context, s alertSettings, _, _ string, _ mailFile) error {
		to = append(to, s.To)
		return nil
	}, time.Unix(1, 0))
	if len(to) != 2 || to[0] != "shop@example.com" || to[1] != "me@example.com" {
		t.Fatal(to)
	}
}

// Codex, 2026-12-28: a message waiting for an account's own address must not
// go to another mailbox because the account was unlinked meanwhile.
func TestVoicemailAddressSurvivesUnlinking(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(ctx, db, "", "6001", "admin password for voicemail test", "shared SIP password for voicemail")
	if err != nil {
		t.Fatal(err)
	}
	alerts := alertSettings{To: "me@example.com", From: "b@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Minutes: 10}
	if err := passwords.update(ctx, func(v *passwordValues) { v.Alerts = alerts }); err != nil {
		t.Fatal(err)
	}
	box := voicemailTestBox(t)
	linked := []voicemailAccount{{ID: "p1", Name: "Home", identity: "441"}, {ID: "p2", Name: "Shop", identity: "442"}}
	mux := http.NewServeMux()
	var status int
	voicemailRoutes(mux, box, passwords, func() []voicemailAccount { return linked }, func(_ http.ResponseWriter, _ *http.Request, code int, _ string, _ bool, _ ...string) { status = code })
	save := func(extra url.Values) {
		t.Helper()
		form := url.Values{"voicemail": {"yes"}, "voicemail-after": {"25"}, "voicemail-keep": {"30"}, "voicemail-mail": {"yes"}}
		for name, value := range extra {
			form[name] = value
			if id, ok := strings.CutPrefix(name, "voicemail-to-"); ok {
				form.Add("voicemail-account", id)
			}
		}
		r := httptest.NewRequest("POST", "/voicemail", nil)
		r.PostForm = form
		if mux.ServeHTTP(httptest.NewRecorder(), r); status != http.StatusOK {
			t.Fatal(status)
		}
	}
	save(url.Values{"voicemail-to-p1": {"home@example.com"}, "voicemail-to-p2": {""}, "voicemail-for-p2": {"yes"}})
	if !box.takes("442") || box.takes("441") {
		t.Fatal("only the ticked account must take messages")
	}
	if err := box.store(ctx, voicemailMessage{ID: "a", Account: "441", At: time.Unix(1, 0)}, make([]byte, 1600), true); err != nil {
		t.Fatal(err)
	}
	var to []string
	online := false
	send := func(_ context.Context, s alertSettings, _, _ string, _ mailFile) error {
		if !online {
			return errors.New("offline")
		}
		to = append(to, s.To)
		return nil
	}
	current := func() alertSettings { return passwords.snapshot().Alerts }
	box.sendMails(ctx, current, send, time.Unix(1, 0))
	linked = linked[1:]
	save(url.Values{"voicemail-to-p2": {"shop@example.com"}})
	if box.takes("441") || box.takes("442") {
		t.Fatal("an account that is not on the form must keep its choice")
	}
	online = true
	box.sendMails(ctx, current, send, time.Unix(2, 0))
	if len(to) != 1 || to[0] != "home@example.com" {
		t.Fatal("the waiting message went to", to)
	}
	// A PIN per account: kept when left blank, changed, and removed.
	pin := func(account string) phonePIN { return box.settings.Load().PINs[account] }
	save(url.Values{"voicemail-to-p2": {"shop@example.com"}, "voicemail-pin-p2": {"1234"}, "voicemail-phone": {"yes"}, "voicemail-dial": {"*97"}})
	if !pin("442").matches("1234") || box.settings.Load().DialNumber() != "*97" {
		t.Fatal("the PIN or the number was not saved")
	}
	linked = []voicemailAccount{{ID: "p1", Name: "Home", identity: "441"}}
	save(url.Values{"voicemail-to-p1": {"home@example.com"}})
	if !pin("442").matches("1234") || box.settings.Load().DialNumber() != "" {
		t.Fatal("an account that is not on the form must keep its PIN, and unticked means off")
	}
	linked = []voicemailAccount{{ID: "p2", Name: "Shop", identity: "442"}}
	save(url.Values{"voicemail-to-p2": {"shop@example.com"}, "voicemail-pin-p2": {"5678"}})
	if pin("442").matches("1234") || !pin("442").matches("5678") {
		t.Fatal("the PIN was not changed")
	}
	save(url.Values{"voicemail-to-p2": {"shop@example.com"}, "voicemail-no-pin-p2": {"yes"}})
	if len(pin("442").Hash) != 0 {
		t.Fatal("the PIN was not removed")
	}
	// Back to the usual times: nothing else on the page changes.
	save(url.Values{"voicemail-after": {"40"}, "voicemail-keep": {"90"}, "voicemail-to-p2": {"shop@example.com"}})
	before := passwords.snapshot().Voicemail
	save(url.Values{"voicemail": {""}, "voicemail-after": {"10"}, "voicemail-mail": {""}, "usual": {"yes"}})
	usual := passwords.snapshot().Voicemail
	if before.AfterSeconds() != 40 || before.KeepDays() != 90 || usual.AfterSeconds() != 25 || usual.KeepDays() != 30 || box.settings.Load().AfterSeconds() != 25 {
		t.Fatal("the usual times:", before, usual)
	}
	if !usual.On || !usual.Mail || usual.MailTo["442"] != "shop@example.com" || usual.MailTo["441"] != "home@example.com" || !usual.Off["442"] {
		t.Fatal("more than the times changed:", usual)
	}
	// Linked again, and emptied on the form: now it is gone.
	linked = []voicemailAccount{{ID: "p1", Name: "Home", identity: "441"}}
	save(url.Values{"voicemail-to-p1": {""}, "voicemail-for-p1": {"yes"}})
	if !box.takes("441") || box.takes("442") || !passwords.snapshot().Voicemail.Off["442"] {
		t.Fatal("the choice per account was not saved")
	}
	if left := box.settings.Load().MailTo; len(left) != 1 || left["442"] != "shop@example.com" {
		t.Fatal(left)
	}
	if left := passwords.snapshot().Voicemail.MailTo; len(left) != 1 || left["442"] != "shop@example.com" {
		t.Fatal("saved differently from what is in use:", left)
	}
}

// John, 2026-12-28: "anyone who uses that password can also see each others
// voicemails too". Not those of an account with a PIN.
func TestVoicemailOfAnAccountWithAPINIsPrivate(t *testing.T) {
	ctx := t.Context()
	linked := func() []voicemailAccount {
		return []voicemailAccount{{ID: "p1", Name: "Home", identity: "441"}, {ID: "p2", Name: "Shop", identity: "442"}}
	}
	passwords, _ := testPasswords(t)
	box := voicemailTestBox(t)
	pin, err := newPhonePIN("2580")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.changeSettings(ctx, passwords, func(p *passwordValues) error {
		p.Voicemail = voicemailSettings{On: true, PINs: map[string]phonePIN{"442": pin}, MailTo: map[string]string{"442": "shop@example.com"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "c"} { // the newest is private
		account := map[string]string{"a": "441", "b": "441", "c": "442"}[id]
		if err := box.store(ctx, voicemailMessage{ID: id, Account: account, At: time.Unix(int64(1000+i), 0), Caller: "Caller " + id}, make([]byte, 1600), false); err != nil {
			t.Fatal(err)
		}
	}
	own := voicemailWAV(make([]byte, 64000), 16000)
	samples, err := parseGreeting(own)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"", "441", "442"} {
		if err := saveGreeting(ctx, passwords.db, account, own); err != nil {
			t.Fatal(err)
		}
		box.useGreeting(account, samples)
	}
	mux, status := http.NewServeMux(), 0
	voicemailRoutes(mux, box, passwords, linked, func(_ http.ResponseWriter, _ *http.Request, code int, _ string, _ bool, _ ...string) { status = code })
	send := func(household bool, method, path string, form url.Values) int {
		r := httptest.NewRequest(method, path, nil)
		r.PostForm = form
		if household {
			r = asHousehold(r)
		}
		w := httptest.NewRecorder()
		status = 0
		mux.ServeHTTP(w, r)
		return max(status, w.Code)
	}
	show := func(household bool) string {
		t.Helper()
		var page bytes.Buffer
		if err := dashboardTemplate.Execute(&page, dashboardView{Version: "test", DNDOverview: "Off", Household: household, Menu: menuSettings{}.everyday(), Voicemail: box.view(ctx, passwords.snapshot(), linked(), household, time.UTC)}); err != nil {
			t.Fatal(err)
		}
		return page.String()
	}
	page := show(true)
	if strings.Contains(page, "Caller c") || strings.Contains(page, `value="p2"`) || strings.Contains(page, "account=p2") || strings.Contains(page, "shop@example.com") || !strings.Contains(page, "Caller a") || !strings.Contains(page, "Dial 1571 on a home phone and type the PIN") {
		t.Fatal("the page for the household")
	}
	if page = show(false); !strings.Contains(page, "Caller c") || !strings.Contains(page, `value="p2"`) || strings.Contains(page, "and type the PIN") {
		t.Fatal("the page for the admin")
	}
	if n, latest, err := box.unheard(ctx, true); n != 2 || latest != "b" || err != nil {
		t.Fatal("counted for the household:", n, latest, err)
	}
	if n, latest, err := box.unheard(ctx, false); n != 3 || latest != "c" || err != nil {
		t.Fatal("counted for the admin:", n, latest, err)
	}
	for path, want := range map[string]int{"/voicemail/audio?id=c": 404, "/voicemail/audio?id=a": 200, "/voicemail/greeting?account=p2": 404, "/voicemail/greeting?account=p1": 200} {
		if got := send(true, "GET", path, nil); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
		if got := send(false, "GET", path, nil); got != 200 {
			t.Errorf("%s for the admin: %d", path, got)
		}
	}
	// Forged forms change nothing of it.
	for _, action := range []string{"heard", "delete"} {
		if got := send(true, "POST", "/voicemail/message", url.Values{"action": {action}, "id": {"c"}}); got != 404 {
			t.Errorf("%s: %d", action, got)
		}
	}
	if got := send(true, "POST", "/voicemail/greeting", url.Values{"action": {"reset"}, "account": {"p2"}}); got != 400 {
		t.Error("greeting:", got)
	}
	if got := send(true, "POST", "/voicemail", url.Values{"voicemail": {"yes"}, "voicemail-phone": {"yes"}, "voicemail-dial": {"1571"}, "voicemail-after": {"15"}, "voicemail-keep": {"30"}, "voicemail-account": {"p1", "p2"}, "voicemail-for-p1": {"yes"}, "voicemail-no-pin-p2": {"yes"}, "voicemail-to-p2": {"me@example.com"}}); got != 200 {
		t.Fatal("settings:", got)
	}
	if now := passwords.snapshot().Voicemail; now.After != 15 || now.Off["442"] || now.MailTo["442"] != "shop@example.com" || !now.PINs["442"].matches("2580") {
		t.Fatalf("settings of the private account: %+v", now)
	}
	night := url.Values{"voicemail": {"yes"}, "voicemail-after": {"15"}, "voicemail-keep": {"30"}, "voicemail-night": {"yes"}, "voicemail-night-from": {""}, "voicemail-night-to": {""}}
	if got := send(true, "POST", "/voicemail", night); got != 400 || passwords.snapshot().Voicemail.NightFrom != "" {
		t.Error("night mode without times:", got)
	}
	// "All" means all they see.
	if got := send(true, "POST", "/voicemail/message", url.Values{"action": {"delete"}, "id": {"all"}}); got != 200 {
		t.Fatal(got)
	}
	if messages, _ := box.list(ctx); len(messages) != 1 || messages[0].ID != "c" || messages[0].Heard {
		t.Fatal("after deleting all:", messages)
	}
	if got := send(true, "POST", "/voicemail/greeting", url.Values{"action": {"reset-all"}}); got != 200 {
		t.Fatal(got)
	}
	if greetings, _ := loadGreetings(ctx, passwords.db); len(greetings) != 1 || greetings["442"] == nil || len(*box.greetings.Load()) != 1 {
		t.Fatal("after deleting all recordings:", len(greetings))
	}
	if send(false, "POST", "/voicemail/message", url.Values{"action": {"delete"}, "id": {"all"}}); len(must(box.list(ctx))) != 0 {
		t.Fatal("the admin's all is all")
	}
}

func must[T any](value T, _ error) T { return value }

func hasOwn(box *voicemailBox) bool { return (*box.greetings.Load())[""] != nil }

func TestVoicemailPage(t *testing.T) {
	ctx := t.Context()
	linked := func() []voicemailAccount {
		return []voicemailAccount{{ID: "p1", Name: "Home", identity: "441"}, {ID: "p2", Name: "Shop", identity: "442"}}
	}
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	passwords, err := loadAdminPasswords(ctx, db, "", "6001", "admin password for voicemail test", "shared SIP password for voicemail")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "voicemail.db")
	box := startVoicemail(ctx, passwords, path, strings.Repeat("a1", 32), path+restoredMarker)
	mux := http.NewServeMux()
	var status int
	var message string
	voicemailRoutes(mux, box, passwords, linked, func(_ http.ResponseWriter, _ *http.Request, code int, text string, _ bool, _ ...string) {
		status, message = code, text
	})
	post := func(path string, form url.Values) {
		r := httptest.NewRequest("POST", path, nil)
		r.PostForm = form
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	post("/voicemail", url.Values{"voicemail": {"yes"}, "voicemail-after": {"15"}, "voicemail-keep": {"90"}, "voicemail-mail": {"yes"}})
	if status != http.StatusBadRequest || box.on() {
		t.Fatal("e-mail was switched on without e-mail settings", message)
	}
	post("/voicemail", url.Values{"voicemail": {"yes"}, "voicemail-after": {"3"}, "voicemail-keep": {"90"}})
	if status != http.StatusBadRequest {
		t.Fatal("a wait that is not offered was accepted")
	}
	post("/voicemail", url.Values{"voicemail": {"yes"}, "voicemail-after": {"15"}, "voicemail-keep": {"90"}})
	if status != http.StatusOK || !box.on() || box.after() != 15*time.Second {
		t.Fatal(status, message)
	}

	// Your own greeting, kept over a restart, then the ready-made one.
	ready := len(box.greeting(""))
	upload := func(wav []byte) {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, _ := form.CreateFormFile("greeting", "greeting.wav")
		_, _ = part.Write(wav)
		form.Close()
		r := httptest.NewRequest("POST", "/voicemail/greeting", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		if err := r.ParseMultipartForm(maxGreetingUpload); err != nil {
			t.Fatal(err)
		}
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	upload([]byte("not a sound"))
	if status != http.StatusBadRequest || hasOwn(box) {
		t.Fatal("a file that is not sound became the greeting")
	}
	upload(voicemailWAV(make([]byte, 64000), 16000))
	if status != http.StatusOK || !hasOwn(box) || len(box.greeting("")) == ready {
		t.Fatal("the greeting was not saved:", message)
	}
	own := len(box.greeting(""))

	// One account with its own; the other keeps the one for all accounts.
	uploadFor := func(account string, wav []byte) {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		_ = form.WriteField("account", account)
		part, _ := form.CreateFormFile("greeting", "greeting.wav")
		_, _ = part.Write(wav)
		form.Close()
		r := httptest.NewRequest("POST", "/voicemail/greeting", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		if err := r.ParseMultipartForm(maxGreetingUpload); err != nil {
			t.Fatal(err)
		}
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	uploadFor("p2", voicemailWAV(make([]byte, 96000), 16000))
	if status != http.StatusOK || !strings.Contains(message, "Shop") || len(box.greeting("442")) != own+16000 || len(box.greeting("441")) != own {
		t.Fatal("the account's own greeting:", message, len(box.greeting("442")), len(box.greeting("441")), own)
	}
	uploadFor("gone", voicemailWAV(make([]byte, 96000), 16000))
	if status != http.StatusBadRequest || len(box.greeting("")) != own {
		t.Fatal("a greeting was saved for an account that is not linked")
	}
	box.close()
	box = startVoicemail(ctx, passwords, path, strings.Repeat("a1", 32), path+restoredMarker)
	if !box.on() || !hasOwn(box) || len(box.greeting("")) != own || len(box.greeting("442")) != own+16000 {
		t.Fatal("the settings or the greeting were lost in a restart")
	}
	// Backups hold the greeting, not the messages.
	var greetings int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_voicemail_greetings").Scan(&greetings); err != nil || greetings != 2 {
		t.Fatal(greetings, err)
	}
	mux = http.NewServeMux()
	voicemailRoutes(mux, box, passwords, linked, func(_ http.ResponseWriter, _ *http.Request, code int, text string, _ bool, _ ...string) {
		status, message = code, text
	})
	post("/voicemail/greeting", url.Values{"action": {"reset"}, "account": {"p2"}})
	if status != http.StatusOK || len(box.greeting("442")) != own {
		t.Fatal("the account did not go back to the greeting for all accounts:", message)
	}
	post("/voicemail/greeting", url.Values{"action": {"reset"}, "account": {"all"}})
	if status != http.StatusOK || hasOwn(box) || len(box.greeting("")) != ready {
		t.Fatal("the ready-made greeting did not come back:", message)
	}
	// John, 2026-12-28: deleting a recording left the other accounts' in use.
	version := func(account string) string { return greetingVersion(box.greeting(account)) }
	before := version("442")
	for _, account := range []string{"all", "p1", "p2"} {
		uploadFor(account, voicemailWAV(make([]byte, 64000), 16000))
	}
	if version("442") == before {
		t.Fatal("a browser could play the greeting it kept")
	}
	post("/voicemail/greeting", url.Values{"action": {"reset-all"}})
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_voicemail_greetings").Scan(&greetings); err != nil || greetings != 0 {
		t.Fatal("recordings left:", greetings, err)
	}
	for _, account := range []string{"", "441", "442"} {
		if status != http.StatusOK || len(box.greeting(account)) != ready || version(account) != before {
			t.Fatal("a recording is still in use for", account)
		}
	}
	if view := box.view(ctx, passwords.snapshot(), linked(), false, time.UTC); view.OwnGreetings {
		t.Fatal("still offers to delete recordings")
	}

	if err := box.store(ctx, voicemailMessage{ID: "abc", At: time.Now(), Caller: `<b>Mum</b>`, Number: "+447700900111", Seconds: 4}, make([]byte, 64000), false); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/voicemail/audio?id=abc", nil)
	r.Header.Set("Range", "bytes=0-1") // as an iPhone asks first
	reply := httptest.NewRecorder()
	mux.ServeHTTP(reply, r)
	if reply.Code != http.StatusPartialContent || reply.Header().Get("Content-Type") != "audio/wav" || reply.Body.String() != "RI" {
		t.Fatal(reply.Code, reply.Header(), reply.Body.Len())
	}
	reply = httptest.NewRecorder()
	mux.ServeHTTP(reply, httptest.NewRequest("GET", "/voicemail/audio?id=other", nil))
	if reply.Code != http.StatusNotFound {
		t.Fatal(reply.Code)
	}
	var page bytes.Buffer
	view := dashboardView{Version: "test", DNDOverview: "Off", Voicemail: box.view(ctx, passwords.snapshot(), linked(), false, time.UTC)}
	if err := dashboardTemplate.Execute(&page, view); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`&lt;b&gt;Mum&lt;/b&gt;`, `aria-label="1 new"`, `<option value="15" selected>15 seconds</option>`, `<option value="90" selected>90 days</option>`, `src="/voicemail/audio?id=abc"`} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("the page has no %s", want)
		}
	}
	post("/voicemail/message", url.Values{"action": {"heard"}, "id": {"abc"}})
	if box.view(ctx, passwords.snapshot(), linked(), false, time.UTC).New != 0 {
		t.Fatal("playing the message did not mark it as heard")
	}
	post("/voicemail/message", url.Values{"action": {"delete"}, "id": {"abc"}})
	if len(box.view(ctx, passwords.snapshot(), linked(), false, time.UTC).Messages) != 0 {
		t.Fatal("the message was not deleted")
	}
	box.close()
	if dashboardSection("/voicemail/message", "") != "voicemail" || dashboardSection("/voicemail", "") != "voicemail" {
		t.Fatal("form results are shown on another page")
	}
	// Without its file, voicemail is off and calls are as before.
	var none *voicemailBox
	if none.on() || newVoicemailBox(nil).on() || none.view(ctx, passwords.snapshot(), linked(), false, time.UTC).Available {
		t.Fatal("voicemail without its messages must be off")
	}
}
