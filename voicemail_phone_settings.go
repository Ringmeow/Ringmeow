package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/purpshell/meowcaller"
)

// From 1571, key 4 changes an account's greeting and PIN. Whoever got this
// far knows the account's PIN, if it has one; the Dashboard can always undo
// both. opened is the PIN the call began with: once it is another one, for
// example to keep this caller out, the call may no longer change anything.
type mailboxSettings interface {
	setGreeting(ctx context.Context, account string, opened phonePIN, wav []byte) error // nil: no own one
	setPIN(ctx context.Context, account string, opened phonePIN, pin *phonePIN) error   // nil: none
}

var errPINChanged = errors.New("the PIN was changed during the call")

type phoneSettings struct {
	passwords *adminPasswords
	box       *voicemailBox
}

// opened reports whether the account's PIN is still the one the call began
// with. The caller holds box.changing.
func (s phoneSettings) opened(account string, pin phonePIN) error {
	if !bytes.Equal(s.box.settings.Load().PINs[account].Hash, pin.Hash) {
		return errPINChanged
	}
	return nil
}

func (s phoneSettings) setGreeting(ctx context.Context, account string, opened phonePIN, wav []byte) error {
	var samples []float32
	if wav != nil {
		var err error
		if samples, err = parseGreeting(wav); err != nil {
			return err
		}
	}
	return s.box.change(ctx, func(ctx context.Context) error {
		if err := s.opened(account, opened); err != nil {
			return err
		}
		if err := saveGreeting(ctx, s.passwords.db, account, wav); err != nil {
			return err
		}
		s.box.useGreeting(account, samples)
		return nil
	})
}

func (s phoneSettings) setPIN(ctx context.Context, account string, opened phonePIN, pin *phonePIN) error {
	_, err := s.box.changeSettings(ctx, s.passwords, func(p *passwordValues) error {
		if err := s.opened(account, opened); err != nil {
			return err
		}
		pins := maps.Clone(p.Voicemail.PINs)
		if pins == nil {
			pins = make(map[string]phonePIN)
		}
		if pin == nil {
			delete(pins, account)
		} else {
			pins[account] = *pin
		}
		p.Voicemail.PINs = pins
		return nil
	})
	return err
}

// tell says something. A key pressed meanwhile answers the next question.
func (m *mailbox) tell(names ...string) (ok bool) {
	m.early, ok = m.words(names...)
	return ok
}

// ask says something and waits for a key.
func (m *mailbox) ask(names ...string) (rune, bool) {
	if key := m.early; key != 0 {
		m.early = 0
		return key, true
	}
	key, ok := m.words(names...)
	if ok && key == 0 {
		key, ok = m.phone.wait(keyWait)
	}
	return key, ok
}

// change is the menu behind key 4. * goes back a step everywhere in it
// without changing anything. It reports false when the call is over, and true
// when the caller went back to the messages.
func (m *mailbox) change(ctx context.Context, accounts []string) bool {
	for {
		account, ok := m.which(accounts)
		if !ok || account == "" {
			return ok
		}
		for back := false; !back; {
			key, ok := m.ask("settings", "back")
			switch {
			case !ok:
				return false
			case key == '1':
				ok = m.changeGreeting(ctx, account)
			case key == '2':
				ok = m.changePIN(ctx, account)
			case key == '*':
				back = true
			case key == 0:
				m.words("goodbye")
				return false
			}
			if !ok {
				return false
			}
		}
		if len(accounts) == 1 {
			return true
		}
	}
}

// which asks for the account, if the messages of several were open; "" goes
// back.
func (m *mailbox) which(accounts []string) (string, bool) {
	if len(accounts) == 1 {
		return accounts[0], true
	}
	accounts = accounts[:min(len(accounts), 9)]
	var names []string
	for i, account := range accounts {
		names = append(append(names, lineEnding(account)...), "press"+strconv.Itoa(i+1), ",")
	}
	for {
		key, ok := m.ask(append(names, "back")...)
		switch n := int(key - '1'); {
		case !ok:
			return "", false
		case n >= 0 && n < len(accounts):
			return accounts[n], true
		case key == '*':
			return "", true
		case key == 0:
			m.words("goodbye")
			return "", false
		}
	}
}

// lineEnding says the end of an account's own number.
func lineEnding(account string) []string {
	number, _, _ := strings.Cut(account, "@")
	if len(number) < 3 {
		return nil
	}
	names := []string{"line"}
	for _, c := range number[len(number)-3:] {
		names = append(names, "n"+string(c))
	}
	return append(names, ",")
}

// keep saves a change, also when the phone hangs up right after the key.
func (m *mailbox) keep(ctx context.Context, done string, save func(context.Context) error) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := save(ctx); err != nil {
		log.Print("A voicemail setting changed on a home phone could not be saved.")
		done = "sorry"
	} else {
		log.Print("A voicemail greeting or PIN was changed on a home phone.")
	}
	return m.tell(done, ",")
}

const shortestGreeting = voicemailRate // samples: a second

func (m *mailbox) changeGreeting(ctx context.Context, account string) bool {
	for {
		key, ok := m.ask("greeting", "back")
		back := false // to this menu
		switch key {
		case '1':
			m.early, ok = m.phone.say(greetingUlaw(m.box.greeting(account)))
			back = true
		case '2':
			for again := true; ok && again; {
				again, back, ok = m.recordGreeting(ctx, account)
			}
		case '3':
			ok = m.keep(ctx, "greetgone", func(ctx context.Context) error { return m.settings.setGreeting(ctx, account, m.pins[account], nil) })
		}
		if !ok || !back {
			return ok
		}
	}
}

// recordGreeting records one, plays it back and keeps it when told to.
// again: record another. back: nothing was kept, and * was pressed.
func (m *mailbox) recordGreeting(ctx context.Context, account string) (again, back, ok bool) {
	if key, ok := m.words("record"); !ok || key == '*' {
		return false, true, ok
	}
	if key, ok := m.phone.say(greetingUlaw(voicemailBeep())); !ok || key == '*' {
		return false, true, ok
	}
	pcm, key, ok := m.phone.record(maxGreeting)
	if !ok || key == '*' {
		return false, true, ok
	}
	if pcm = spokenPart(pcm); len(pcm) < shortestGreeting*2 {
		return false, true, m.tell("nothing", ",")
	}
	key, ok = m.phone.say(toUlaw(pcm))
	for range 2 {
		if ok && key == 0 {
			key, ok = m.ask(",", "useit", "back")
		}
	}
	if ok && key == '1' {
		ok = m.keep(ctx, "greetsaved", func(ctx context.Context) error {
			return m.settings.setGreeting(ctx, account, m.pins[account], greetingWAV(pcm))
		})
	}
	return key == '2', key != '1', ok
}

// changePIN asks for a new one twice; # alone means none. Whoever has come
// this far knew the old one.
func (m *mailbox) changePIN(ctx context.Context, account string) bool {
	typed, again := "", "*"
	for ok := true; again == "*"; { // * at the second question asks the first again
		typed, ok = m.askPIN("newpin", "back")
		switch {
		case !ok || typed == "*":
			return ok
		case typed == "":
			return m.keep(ctx, "pinremoved", func(ctx context.Context) error { return m.setPIN(ctx, account, nil) })
		case !pinDigits.MatchString(typed):
			// More digits may follow. They must not choose from the menu.
			for key := rune(1); ok && key != 0; {
				key, ok = m.phone.wait(time.Second)
			}
			if ok {
				ok = m.tell("pinlength", ",")
			}
			return ok
		}
		if again, ok = m.askPIN("pinagain"); !ok {
			return false
		}
	}
	if again != typed {
		return m.tell("pindiffer", ",")
	}
	return m.keep(ctx, "pinsaved", func(ctx context.Context) error {
		pin, err := newPhonePIN(typed)
		if err != nil {
			return err
		}
		return m.setPIN(ctx, account, &pin)
	})
}

func (m *mailbox) setPIN(ctx context.Context, account string, pin *phonePIN) error {
	if err := m.settings.setPIN(ctx, account, m.pins[account], pin); err != nil {
		return err
	}
	m.pins = maps.Clone(m.pins) // the one it had is also read by other calls
	if m.pins == nil {
		m.pins = make(map[string]phonePIN)
	}
	delete(m.pins, account)
	if pin != nil {
		m.pins[account] = *pin
	}
	return nil
}

func sampleAt(pcm []byte, i int) int {
	return int(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) // #nosec G115 -- the bits of a 16-bit sample
}

func appendSample(pcm []byte, sample int) []byte {
	return binary.LittleEndian.AppendUint16(pcm, uint16(int16(max(-32768, min(32767, sample))))) // #nosec G115 -- limited to 16 bits
}

// greetingUlaw is a greeting (16 kHz) as a phone call carries it.
func greetingUlaw(samples []float32) []byte {
	pcm := make([]byte, 0, len(samples))
	for i := 0; i+1 < len(samples); i += 2 {
		pcm = appendSample(pcm, int((samples[i]+samples[i+1])/2*32767))
	}
	return toUlaw(pcm)
}

// greetingWAV turns a recording from a phone (8 kHz) into the 16 kHz file
// that greetings are kept as.
func greetingWAV(pcm []byte) []byte {
	n := len(pcm) / 2
	wide := make([]byte, 0, n*4)
	for i := range n {
		here := sampleAt(pcm, i)
		wide = appendSample(appendSample(wide, here), (here+sampleAt(pcm, min(i+1, n-1)))/2)
	}
	return voicemailWAV(wide, meowcaller.SampleRate)
}

// spokenPart cuts the quiet before and after what was said, and makes a
// quiet voice louder. Nothing is left of a recording without a voice.
func spokenPart(pcm []byte) []byte {
	const (
		piece = voicemailRate / 50 // samples: 20 ms
		quiet = 500                // of 32767
	)
	n := len(pcm) / 2
	first, last, loudest := -1, 0, 0
	for i := range n {
		if level := max(sampleAt(pcm, i), -sampleAt(pcm, i)); level >= quiet {
			if first < 0 {
				first = i
			}
			last, loudest = i, max(loudest, level)
		}
	}
	if first < 0 {
		return nil
	}
	first, last = max(0, first-5*piece), min(n, last+10*piece)
	out := make([]byte, 0, (last-first)*2)
	gain := max(1, min(4, 24000/float64(loudest)))
	for i := first; i < last; i++ {
		out = appendSample(out, int(float64(sampleAt(pcm, i))*gain))
	}
	return out
}
