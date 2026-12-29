package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/purpshell/meowcaller"
)

// Voicemail answers a WhatsApp call that nobody took, plays a greeting and
// records a message. Nothing it does during a call waits for a lock held by
// a save, for the disk or for the network: the settings and the greeting
// are read from memory, the message is kept in memory, and it is saved only
// after the call has ended.

// voicemailSettings are kept with the other settings and are in backups.
type voicemailSettings struct {
	On    bool `json:",omitempty"`
	After int  `json:",omitempty"` // seconds before it answers; 0 means the default
	Keep  int  `json:",omitempty"` // days a message is kept; 0 means the default
	// NightFrom and NightTo ("22:00"; "" when not used) are when the mobiles
	// are in night mode. WhatsApp on them then declines a call, which ends it
	// for every linked device, so voicemail answers at once. NightOff has the
	// accounts this is not for. Replaced, never changed.
	NightFrom string          `json:",omitempty"`
	NightTo   string          `json:",omitempty"`
	NightOff  map[string]bool `json:",omitempty"`
	Mail      bool            `json:",omitempty"` // e-mail each message, with the Alerts e-mail settings
	// MailTo is where an account's messages go; without one, they go to the
	// address under Alerts. Replaced, never changed.
	MailTo map[string]string `json:",omitempty"`
	// Off has the accounts voicemail does not answer for. Replaced, never
	// changed.
	Off map[string]bool `json:",omitempty"`
	// PhoneOff: home phones cannot listen, and show no message light.
	PhoneOff bool   `json:",omitempty"`
	Dial     string `json:",omitempty"` // what they dial; "" means 1571
	// PINs has the accounts whose messages need a PIN on a home phone.
	// Replaced, never changed.
	PINs map[string]phonePIN `json:",omitempty"`
}

const (
	defaultVoicemailAfter = 25
	defaultVoicemailKeep  = 30
	// maxVoicemails is how many messages are kept; the oldest goes first,
	// a heard one before a new one.
	maxVoicemails = 100
	// voicemailRate is the sample rate messages are kept at: telephone
	// quality, about 1 MB a minute, and playable everywhere.
	voicemailRate = 8000
	maxGreeting   = 60 * time.Second
)

var (
	voicemailAfters = []int{10, 15, 20, 25, 30, 40}
	voicemailKeeps  = []int{7, 14, 30, 90, 365}
)

func (s voicemailSettings) AfterSeconds() int {
	if s.After == 0 {
		return defaultVoicemailAfter
	}
	return s.After
}

func (s voicemailSettings) KeepDays() int {
	if s.Keep == 0 {
		return defaultVoicemailKeep
	}
	return s.Keep
}

func (s voicemailSettings) validate() (voicemailSettings, error) {
	if !slices.Contains(voicemailAfters, s.AfterSeconds()) {
		return s, errors.New("Choose how long to wait before voicemail answers.")
	}
	if !slices.Contains(voicemailKeeps, s.KeepDays()) {
		return s, errors.New("Choose how long to keep messages.")
	}
	if s.Dial = strings.TrimSpace(s.Dial); s.Dial == defaultVoicemailDial {
		s.Dial = ""
	}
	if s.Dial != "" && !validVoicemailDial(s.Dial) {
		return s, errors.New("Choose a voicemail number of 2 to 6 digits, such as 1571 or *97, that is not an emergency number.")
	}
	if s.NightFrom != "" || s.NightTo != "" {
		from, wrong := time.Parse("15:04", s.NightFrom)
		to, wrongTo := time.Parse("15:04", s.NightTo)
		if wrong != nil || wrongTo != nil || from.Equal(to) {
			return s, errors.New("Enter when night mode starts and ends, such as 22:00 and 07:00.")
		}
		s.NightFrom, s.NightTo = from.Format("15:04"), to.Format("15:04")
	}
	to := make(map[string]string)
	for account, address := range s.MailTo {
		if strings.TrimSpace(address) == "" {
			continue
		}
		plain, err := plainAddress(address)
		if err != nil {
			return s, errors.New("Enter each voicemail e-mail address like you@example.com, or leave it blank.")
		}
		to[account] = plain
	}
	s.MailTo = to
	return s, nil
}

// voicemailTimes are the limits of one voicemail call. Tests shorten them.
type voicemailTimes struct {
	ready   time.Duration // wait for the caller's audio before greeting anyway
	longest time.Duration // the longest message
	silence time.Duration // hang up after this much silence
	save    time.Duration // for keeping a message that cannot be saved at once
}

var defaultVoicemailTimes = voicemailTimes{ready: 5 * time.Second, longest: 2 * time.Minute, silence: 10 * time.Second, save: 20 * time.Second}

// minVoicemailSpeech is how much sound a message needs to be kept, in
// 20 ms pieces: less is a click or someone hanging up.
const minVoicemailSpeech = 15

// voicemailBox holds the settings, the greeting and the saved messages.
type voicemailBox struct {
	settings atomic.Pointer[voicemailSettings]
	// greetings holds each greeting with its tone, ready to play: by
	// account, and "" for every account without its own. An account that is
	// not there, or no "", means the ready-made one. Replaced, never changed.
	greetings atomic.Pointer[map[string][]float32]
	readyMade []float32
	times     voicemailTimes
	db        *sql.DB
	pins      pinGuard
	// changing is held, by one value in it, while a change is saved and put
	// into use: see change.
	changing chan struct{}
	// changed wakes the message lights on the phones.
	changed chan struct{}
	// counted wakes the webhook that says how many messages there are.
	counted chan struct{}
	// saving counts messages being saved, so stopping Ringmeow waits for them.
	saving sync.WaitGroup
	// mailNow wakes the e-mail worker.
	mailNow     chan struct{}
	mailStopped bool // see startVoicemail
	// notMailed is told about a message whose e-mail was given up.
	notMailed func(voicemailMessage)
	// line gives an account's name without waiting.
	line func(account string) string
}

func newVoicemailBox(db *sql.DB) *voicemailBox {
	v := &voicemailBox{db: db, times: defaultVoicemailTimes, mailNow: make(chan struct{}, 1), changing: make(chan struct{}, 1), changed: make(chan struct{}, 1), counted: make(chan struct{}, 1), line: func(string) string { return "" }}
	v.settings.Store(&voicemailSettings{})
	v.readyMade = withBeep(readyMadeGreeting())
	v.greetings.Store(&map[string][]float32{})
	return v
}

// change saves a change and puts it into use, one after another: what is
// saved and what is in use must stay the same, with changes from the Dashboard
// and from phones at once. Whoever waits for it gives up when ctx ends, and
// then nothing changes. WhatsApp calls never take part.
func (v *voicemailBox) change(ctx context.Context, do func(context.Context) error) error {
	select {
	case v.changing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-v.changing }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return do(ctx)
}

// changeSettings is change for what is kept with the other settings. It
// returns the voicemail settings now in use.
func (v *voicemailBox) changeSettings(ctx context.Context, passwords *adminPasswords, edit func(*passwordValues) error) (wanted voicemailSettings, err error) {
	err = v.change(ctx, func(ctx context.Context) error {
		if err := passwords.updateBefore(ctx, func(p *passwordValues) error {
			err := edit(p)
			wanted = p.Voicemail
			return err
		}); err != nil {
			return err
		}
		used := wanted
		v.settings.Store(&used)
		return nil
	})
	return wanted, err
}

// on reports whether voicemail answers calls. It never waits.
func (v *voicemailBox) on() bool { return v != nil && v.db != nil && v.settings.Load().On }

// takes reports whether voicemail answers calls to this account.
func (v *voicemailBox) takes(account string) bool {
	if v == nil || v.db == nil {
		return false
	}
	settings := v.settings.Load() // once: both answers from the same settings
	return settings.On && !settings.Off[account]
}

func (v *voicemailBox) after() time.Duration {
	return time.Duration(v.settings.Load().AfterSeconds()) * time.Second
}

// night reports whether the account's mobile is in night mode at now, by this
// computer's clock. It never waits.
func (s voicemailSettings) night(account string, now time.Time) bool {
	from, to := s.NightFrom, s.NightTo
	if from == "" || to == "" || s.NightOff[account] {
		return false
	}
	at := now.Format("15:04")
	if from < to {
		return from <= at && at < to
	}
	return from <= at || at < to
}

// useGreeting sets an account's greeting from 16 kHz mono samples; none
// removes it. The account "" stands for every account without its own.
func (v *voicemailBox) useGreeting(account string, own []float32) {
	next := maps.Clone(*v.greetings.Load())
	if len(own) == 0 {
		delete(next, account)
	} else {
		next[account] = withBeep(own)
	}
	v.greetings.Store(&next)
}

// noGreetings has every account use the ready-made greeting.
func (v *voicemailBox) noGreetings() { v.greetings.Store(&map[string][]float32{}) }

// greeting is what callers of an account hear, with the tone. It never waits.
func (v *voicemailBox) greeting(account string) []float32 {
	own := *v.greetings.Load()
	if greeting, ok := own[account]; ok {
		return greeting
	}
	if greeting, ok := own[""]; ok {
		return greeting
	}
	return v.readyMade
}

// withBeep adds the tone after a greeting.
func withBeep(greeting []float32) []float32 {
	full := make([]float32, 0, len(greeting)+meowcaller.SampleRate)
	full = append(full, greeting...)
	full = append(full, make([]float32, meowcaller.SampleRate/5)...)
	return append(full, voicemailBeep()...)
}

// The ready-made greeting: "Hi! Sorry, we can't come to the phone right
// now. Please leave a message after the beep, and we'll call you back." It is
// the Isabella voice (bf_isabella) of the Kokoro speech model, Apache 2.0.
var readyMadeGreetingWAV, _ = dashboardFiles.ReadFile("admin_assets/voicemail-greeting.wav")

func readyMadeGreeting() []float32 {
	samples, err := parseGreeting(readyMadeGreetingWAV)
	if err != nil {
		// Never in a release (a test checks the file); a meow is better
		// than silence.
		return samplesFromPCM(testTone(meowcaller.SampleRate, 1))
	}
	return samples
}

// voicemailBeep is the tone after which the message is recorded.
func voicemailBeep() []float32 {
	n := meowcaller.SampleRate * 2 / 5
	out := make([]float32, n)
	edge := meowcaller.SampleRate / 100
	for i := range out {
		level := min(1, float64(i)/float64(edge), float64(n-i)/float64(edge))
		out[i] = float32(0.25 * level * math.Sin(2*math.Pi*880*float64(i)/meowcaller.SampleRate))
	}
	return out
}

func pcmFromSamples(samples []float32) []byte {
	out := make([]byte, 2*len(samples))
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(min(1, max(-1, sample))*32767))) // #nosec G115 -- splits a 16-bit audio sample into two bytes on purpose
	}
	return out
}

func samplesFromPCM(pcm []byte) []float32 {
	out := make([]float32, len(pcm)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768 // #nosec G115 -- a 16-bit audio sample
	}
	return out
}

// memorySource plays samples from memory and closes done after the last.
type memorySource struct {
	samples []float32
	once    sync.Once
	done    chan struct{}
}

func (m *memorySource) ReadFrame() ([]float32, error) {
	if len(m.samples) == 0 {
		m.finish()
		return nil, io.EOF
	}
	frame := make([]float32, meowcaller.FrameSamples)
	m.samples = m.samples[copy(frame, m.samples):]
	return frame, nil
}

func (m *memorySource) finish()      { m.once.Do(func() { close(m.done) }) }
func (m *memorySource) Close() error { m.finish(); return nil }

// voicemailRecorder keeps the caller's audio in memory. Its buffer is made
// before the call is answered, and its lock is only ever held for a copy.
type voicemailRecorder struct {
	mu      sync.Mutex
	on      bool
	pcm     []byte
	speech  int // 20 ms pieces with sound
	last    int // length of pcm at the last sound
	lastAt  time.Time
	full    chan struct{}
	stopped bool
}

func newVoicemailRecorder(longest time.Duration) *voicemailRecorder {
	size := int(longest.Seconds()*voicemailRate) * 2
	return &voicemailRecorder{pcm: make([]byte, 0, size), full: make(chan struct{})}
}

func (r *voicemailRecorder) start() {
	r.mu.Lock()
	r.on, r.lastAt = true, time.Now()
	r.mu.Unlock()
}

func (r *voicemailRecorder) write(frame []float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.on || r.stopped {
		return
	}
	for offset := 0; offset+sipSamples*2 <= len(frame); offset += sipSamples * 2 {
		piece := frame[offset : offset+sipSamples*2]
		if len(r.pcm)+sipSamples*2 > cap(r.pcm) {
			r.stopped = true
			close(r.full)
			return
		}
		pcm := toNarrowband(piece)
		r.pcm = append(r.pcm, pcm[:]...)
		if hasAudioSignal(piece) {
			r.speech++
			r.last, r.lastAt = len(r.pcm), time.Now()
		}
	}
}

func (r *voicemailRecorder) quietFor() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.lastAt)
}

// finish stops recording and returns the message without the silence at its
// end, or nil when nothing was said.
func (r *voicemailRecorder) finish() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	if r.speech < minVoicemailSpeech {
		return nil
	}
	return r.pcm[:min(len(r.pcm), r.last+voicemailRate)] // half a second more
}

type voicemailCall interface {
	pcmCall
	OnReady(func())
	Answer() error
}

// take answers the call, plays the account's greeting and records until the caller
// hangs up (ctx ends), stops talking or reaches the limit. It returns the
// message (8 kHz 16-bit mono), or nil when none was left. answered reports
// whether WhatsApp accepted the answer.
func (v *voicemailBox) take(ctx context.Context, call voicemailCall, account string) (pcm []byte, answered bool) {
	ready := make(chan struct{})
	var once sync.Once
	call.OnReady(func() { once.Do(func() { close(ready) }) })
	recorder := newVoicemailRecorder(v.times.longest)
	call.Receive(meowcaller.SinkFunc(recorder.write))
	if err := call.Answer(); err != nil {
		return nil, false
	}
	wait := func(done <-chan struct{}, limit time.Duration) bool {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-done:
		case <-timer.C:
		}
		return true
	}
	if !wait(ready, v.times.ready) {
		return nil, true
	}
	greeting := v.greeting(account)
	source := &memorySource{samples: greeting, done: make(chan struct{})}
	call.Play(source)
	length := time.Duration(len(greeting)) * time.Second / meowcaller.SampleRate
	if !wait(source.done, length+5*time.Second) {
		return nil, true
	}
	recorder.start()
	limit := time.NewTimer(v.times.longest)
	defer limit.Stop()
	check := time.NewTicker(max(v.times.silence/20, time.Millisecond))
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-recorder.full:
		case <-limit.C:
		case <-check.C:
			if recorder.quietFor() < v.times.silence {
				continue
			}
		}
		return recorder.finish(), true
	}
}

// voicemailMessage is a saved message, without its audio.
type voicemailMessage struct {
	ID      string
	At      time.Time
	Account string
	Caller  string
	Number  string
	Seconds int
	Heard   bool
}

const voicemailTable = `CREATE TABLE IF NOT EXISTS voicemail (
	id TEXT PRIMARY KEY, at INTEGER NOT NULL, account TEXT NOT NULL, caller TEXT NOT NULL, number TEXT NOT NULL,
	seconds INTEGER NOT NULL, heard INTEGER NOT NULL DEFAULT 0, mail INTEGER NOT NULL DEFAULT 0, audio BLOB NOT NULL)`

// openVoicemail opens the messages. They are in a file of their own,
// encrypted with the same key, so that saving a long message never holds up
// the settings and backups stay small: messages are not in them.
func openVoicemail(ctx context.Context, path, key string) (*sql.DB, error) {
	db, err := openSessionDB(path, key)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{"PRAGMA auto_vacuum = INCREMENTAL", "PRAGMA secure_delete = ON", voicemailTable} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// keptMessage is a message being saved. The rest is known once done is
// closed.
type keptMessage struct {
	seconds int
	done    chan struct{}
	kept    bool // it is on the Voicemail page
	mailed  bool // and will be e-mailed
}

// save keeps a message after its call has ended, without holding up
// anything else.
func (v *voicemailBox) save(message voicemailMessage, pcm []byte) *keptMessage {
	mail := v.settings.Load().Mail && !v.mailStopped
	kept := &keptMessage{seconds: message.Seconds, done: make(chan struct{})}
	v.saving.Go(func() {
		defer close(kept.done)
		// Its own time limit: a restart that waits for calls to end must
		// not lose the message that ended last.
		ctx, cancel := context.WithTimeout(context.Background(), v.times.save)
		defer cancel()
		for err := v.store(ctx, message, pcm, mail); err != nil; err = v.store(ctx, message, pcm, mail) {
			select {
			case <-ctx.Done():
				log.Print("A voicemail message could not be saved. ", err)
				return
			case <-time.After(v.times.save / 7):
			}
		}
		kept.kept, kept.mailed = true, mail
		log.Print("New voicemail message.")
		v.wakeLights()
		select {
		case v.mailNow <- struct{}{}:
		default:
		}
	})
	return kept
}

// dropMails takes the messages that wait to be e-mailed off the list. They
// were meant for the address before the restore, and stay on the Voicemail
// page. marker goes once that is done, so a power cut only makes the next
// start do it again.
func (v *voicemailBox) dropMails(ctx context.Context, marker string) error {
	if _, err := v.db.ExecContext(ctx, `UPDATE voicemail SET mail = 0 WHERE mail != 0`); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncFolder(filepath.Dir(marker))
}

func (v *voicemailBox) store(ctx context.Context, m voicemailMessage, pcm []byte, mail bool) error {
	if _, err := v.db.ExecContext(ctx, `INSERT INTO voicemail (id, at, account, caller, number, seconds, mail, audio) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		m.ID, m.At.Unix(), m.Account, m.Caller, m.Number, m.Seconds, mail, voicemailWAV(pcm, voicemailRate)); err != nil {
		return err
	}
	if _, err := v.db.ExecContext(ctx, `DELETE FROM voicemail WHERE id IN (SELECT id FROM voicemail WHERE id != ? ORDER BY heard ASC, at DESC, rowid DESC LIMIT -1 OFFSET ?)`, m.ID, maxVoicemails-1); err != nil {
		log.Print("Old voicemail messages could not be deleted to make room.")
	}
	return nil
}

// list returns the messages, newest first.
// private reports whether an account has a PIN. Someone signed in with the
// household password then does not get its messages, greeting or settings in
// the Dashboard: they are for whoever knows the PIN, and for the admin.
func (v *voicemailBox) private(account string) bool {
	return len(v.settings.Load().PINs[account].Hash) != 0
}

// listFor is list without what is private, for the household.
func (v *voicemailBox) listFor(ctx context.Context, household bool) ([]voicemailMessage, error) {
	messages, err := v.list(ctx)
	if household {
		messages = slices.DeleteFunc(messages, func(m voicemailMessage) bool { return v.private(m.Account) })
	}
	return messages, err
}

// unheard is the number of new messages and the newest message's ID.
func (v *voicemailBox) unheard(ctx context.Context, household bool) (count int, latest string, err error) {
	if v == nil || v.db == nil {
		return 0, "", nil
	}
	if household {
		messages, err := v.listFor(ctx, true)
		for _, m := range messages {
			if !m.Heard {
				count++
			}
		}
		if len(messages) != 0 {
			latest = messages[0].ID
		}
		return count, latest, err
	}
	err = v.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM voicemail WHERE heard=0), coalesce((SELECT id FROM voicemail ORDER BY at DESC, rowid DESC LIMIT 1), '')`).Scan(&count, &latest)
	return count, latest, err
}

func (v *voicemailBox) list(ctx context.Context) ([]voicemailMessage, error) {
	if v == nil || v.db == nil {
		return nil, nil
	}
	rows, err := v.db.QueryContext(ctx, `SELECT id, at, account, caller, number, seconds, heard FROM voicemail ORDER BY at DESC, rowid DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []voicemailMessage
	for rows.Next() {
		var m voicemailMessage
		var at int64
		if err := rows.Scan(&m.ID, &at, &m.Account, &m.Caller, &m.Number, &m.Seconds, &m.Heard); err != nil {
			return nil, err
		}
		m.At = time.Unix(at, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// audio returns a message's WAV file.
func (v *voicemailBox) audio(ctx context.Context, id string) (wav []byte, at time.Time, err error) {
	var unix int64
	err = v.db.QueryRowContext(ctx, `SELECT audio, at FROM voicemail WHERE id = ?`, id).Scan(&wav, &unix)
	return wav, time.Unix(unix, 0), err
}

func (v *voicemailBox) markHeard(ctx context.Context, id string) error {
	_, err := v.db.ExecContext(ctx, `UPDATE voicemail SET heard = 1 WHERE id = ?`, id)
	v.wakeLights()
	return err
}

// remove deletes one message, or every one for the ID "all".
func (v *voicemailBox) remove(ctx context.Context, id string) error {
	query, args := `DELETE FROM voicemail WHERE id = ?`, []any{id}
	if id == "all" {
		query, args = `DELETE FROM voicemail`, nil
	}
	if _, err := v.db.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	v.shrink(ctx)
	v.wakeLights()
	return nil
}

// wakeLights is called whenever a message came, was played or went.
func (v *voicemailBox) wakeLights() {
	select {
	case v.counted <- struct{}{}:
	default:
	}
	select {
	case v.changed <- struct{}{}:
	default:
	}
}

// expire deletes messages older than the chosen number of days.
func (v *voicemailBox) expire(ctx context.Context, now time.Time) error {
	result, err := v.db.ExecContext(ctx, `DELETE FROM voicemail WHERE at < ?`, now.AddDate(0, 0, -v.settings.Load().KeepDays()).Unix())
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n > 0 {
		v.shrink(ctx)
	}
	return nil
}

// shrink gives the space of deleted messages back to the disk.
func (v *voicemailBox) shrink(ctx context.Context) {
	rows, err := v.db.QueryContext(ctx, "PRAGMA incremental_vacuum")
	if err != nil {
		return
	}
	for rows.Next() {
	}
	_ = rows.Err()
	rows.Close()
}

// run deletes old messages every hour and sends the e-mails, until ctx ends.
func (v *voicemailBox) run(ctx context.Context, alerts func() alertSettings, send func(context.Context, alertSettings, string, string, mailFile) error) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	retry := time.NewTicker(5 * time.Minute)
	defer retry.Stop()
	for first := true; ; first = false {
		if first {
			v.tidy(ctx)
			v.sendMails(ctx, alerts, send, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
			v.tidy(ctx)
		case <-retry.C:
			v.sendMails(ctx, alerts, send, time.Now())
		case <-v.mailNow:
			v.sendMails(ctx, alerts, send, time.Now())
		}
	}
}

func (v *voicemailBox) tidy(ctx context.Context) {
	if err := v.expire(ctx, time.Now()); err != nil && ctx.Err() == nil {
		log.Print("Old voicemail messages could not be deleted yet; trying again in an hour.")
	}
}

// voicemailMailAge is how long an e-mail that cannot be sent is tried again.
const voicemailMailAge = 24 * time.Hour

// sendMails sends the messages waiting to be e-mailed. What is waiting is
// kept with the message, so a restart loses none. Unticking the box stops
// those already waiting.
func (v *voicemailBox) sendMails(ctx context.Context, alerts func() alertSettings, send func(context.Context, alertSettings, string, string, mailFile) error, now time.Time) {
	if v.mailStopped {
		return
	}
	failed := make(map[string]bool) // addresses that did not work in this round
	for last := int64(0); ; {
		// Read again before each message: a new address, or a box unticked
		// while one is being sent, counts from the next one on.
		if !v.settings.Load().Mail {
			_, _ = v.db.ExecContext(ctx, `UPDATE voicemail SET mail = 0 WHERE mail != 0`)
			return
		}
		var m voicemailMessage
		var at int64
		// In the order they came. One that cannot be sent waits for the next
		// round, and holds up only those for the same address.
		err := v.db.QueryRowContext(ctx, `SELECT rowid, id, at, account, caller, number, seconds FROM voicemail WHERE mail != 0 AND rowid > ? ORDER BY rowid LIMIT 1`, last).
			Scan(&last, &m.ID, &at, &m.Account, &m.Caller, &m.Number, &m.Seconds)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
				log.Print("The voicemail messages could not be read for e-mail; trying again shortly.")
			}
			return
		}
		m.At = time.Unix(at, 0)
		var wav []byte
		if !failed[v.mailAddress(m.Account, alerts())] {
			if err := v.db.QueryRowContext(ctx, `SELECT audio FROM voicemail WHERE id = ?`, m.ID).Scan(&wav); err != nil {
				continue // deleted meanwhile
			}
		}
		subject, text := voicemailMail(m, v.line(m.Account), time.Local)
		// Reading a long message can take a moment, so these are last.
		settings := alerts()
		if !settings.mailReady() {
			return
		}
		if !v.settings.Load().Mail {
			continue
		}
		settings.To = v.mailAddress(m.Account, settings)
		err = errMailWaits
		if !failed[settings.To] {
			if wav == nil {
				continue // the address was changed this moment: next round
			}
			err = send(ctx, settings, subject, text, mailFile{Name: voicemailFileName(m, time.Local), Type: "audio/wav", Data: wav})
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failed[settings.To] = true
			if now.Sub(m.At) < voicemailMailAge {
				if err != errMailWaits {
					log.Print("A voicemail e-mail could not be sent; trying again in 5 minutes. ", err)
				}
				continue
			}
			log.Print("A voicemail e-mail could not be sent for a day, so Ringmeow stopped trying. The message is still in the Dashboard. ", err)
			if v.notMailed != nil {
				v.notMailed(m)
			}
		}
		if _, err := v.db.ExecContext(ctx, `UPDATE voicemail SET mail = 0 WHERE id = ?`, m.ID); err != nil {
			log.Print("Could not note that a voicemail e-mail was sent.")
			return
		}
	}
}

var errMailWaits = errors.New("An earlier one to the same address could not be sent.")

// mailAddress is where messages to an account are e-mailed.
func (v *voicemailBox) mailAddress(account string, settings alertSettings) string {
	if own := v.settings.Load().MailTo[account]; own != "" {
		return own
	}
	return settings.To
}

func voicemailMail(m voicemailMessage, line string, zone *time.Location) (subject, text string) {
	entry := callLogEntry{Caller: m.Caller, Number: m.Number}
	subject = "Ringmeow: voicemail from " + m.Caller
	var b strings.Builder
	b.WriteString("Voicemail from " + callWho(entry) + "\n\n")
	b.WriteString("When: " + m.At.In(zone).Format("Monday 2 January at 15:04") + "\n")
	if line != "" {
		b.WriteString("Line: " + line + "\n")
	}
	b.WriteString("Length: " + talkTime(m.Seconds) + "\n\n")
	b.WriteString("The message is attached. You can also listen to it under Voicemail in the Ringmeow Dashboard.\n\n")
	b.WriteString("You get this e-mail because voicemail e-mails are ticked under Voicemail in the Ringmeow Dashboard.\n")
	return subject, b.String()
}

func voicemailFileName(m voicemailMessage, zone *time.Location) string {
	return "Voicemail " + m.At.In(zone).Format("2006-01-02 15.04") + ".wav"
}

// voicemailWAV wraps 16-bit mono samples in a WAV file.
func voicemailWAV(pcm []byte, rate int) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	b.WriteString("RIFF")
	for _, field := range []any{uint32(36 + len(pcm)), []byte("WAVEfmt "), uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16), []byte("data"), uint32(len(pcm))} { // #nosec G115 -- a message is a few MB at most
		_ = binary.Write(&b, binary.LittleEndian, field)
	}
	b.Write(pcm)
	return b.Bytes()
}

var errGreetingFormat = errors.New("That sound file could not be used. Choose a recording of up to 60 seconds; if it still fails, try another browser.")

// parseGreeting reads the greeting the Dashboard sends: the browser has
// already turned whatever was chosen into a 16 kHz mono 16-bit WAV file.
func parseGreeting(wav []byte) ([]float32, error) {
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errGreetingFormat
	}
	formatOK := false
	for rest := wav[12:]; len(rest) >= 8; {
		size := int(binary.LittleEndian.Uint32(rest[4:]))
		body := rest[8:]
		if size < 0 || size > len(body) {
			return nil, errGreetingFormat
		}
		switch string(rest[:4]) {
		case "fmt ":
			formatOK = size >= 16 && binary.LittleEndian.Uint16(body) == 1 && binary.LittleEndian.Uint16(body[2:]) == 1 &&
				binary.LittleEndian.Uint32(body[4:]) == meowcaller.SampleRate && binary.LittleEndian.Uint16(body[14:]) == 16
		case "data":
			longest := int(maxGreeting.Seconds()) * meowcaller.SampleRate * 2
			if !formatOK || size%2 != 0 || size < meowcaller.SampleRate/2 || size > longest {
				return nil, errGreetingFormat
			}
			return samplesFromPCM(body[:size]), nil
		}
		rest = body[min(size+size%2, len(body)):]
	}
	return nil, errGreetingFormat
}

const greetingTable = `CREATE TABLE IF NOT EXISTS ringmeow_voicemail_greetings (account TEXT PRIMARY KEY, value BLOB NOT NULL)`

// loadGreetings reads your own greetings from the settings database, where
// backups include them: by account, and "" for all others.
func loadGreetings(ctx context.Context, db *sql.DB) (map[string][]byte, error) {
	if _, err := db.ExecContext(ctx, greetingTable); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT account, value FROM ringmeow_voicemail_greetings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	greetings := make(map[string][]byte)
	for rows.Next() {
		var account string
		var wav []byte
		if err := rows.Scan(&account, &wav); err != nil {
			return nil, err
		}
		greetings[account] = wav
	}
	return greetings, rows.Err()
}

// saveGreeting keeps an account's greeting, or removes it when wav is nil.
func saveGreeting(ctx context.Context, db *sql.DB, account string, wav []byte) error {
	if _, err := db.ExecContext(ctx, greetingTable); err != nil {
		return err
	}
	if wav == nil {
		_, err := db.ExecContext(ctx, `DELETE FROM ringmeow_voicemail_greetings WHERE account = ?`, account)
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO ringmeow_voicemail_greetings (account, value) VALUES (?, ?) ON CONFLICT(account) DO UPDATE SET value = excluded.value`, account, wav)
	return err
}

// clearGreetings removes every own greeting, an unlinked account's included.
func clearGreetings(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, greetingTable); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM ringmeow_voicemail_greetings`)
	return err
}

func newVoicemailID() string { return strings.ToLower(rand.Text()) }
