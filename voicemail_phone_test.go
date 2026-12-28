package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
	"github.com/purpshell/meowcaller"
)

// scriptedPhone presses the next key each time the menu or a question ends.
type scriptedPhone struct {
	names  map[*byte]string
	heard  []string
	keys   []rune // 0 presses nothing
	hung   bool
	said   []byte          // what it records
	during map[string]rune // pressed while this is said, once
	before rune            // pressed as soon as it is answered
}

func newScriptedPhone(keys ...rune) *scriptedPhone {
	p := &scriptedPhone{names: make(map[*byte]string), keys: keys}
	for name, sound := range phoneWords() {
		p.names[&sound[0]] = name
	}
	return p
}

func (p *scriptedPhone) say(sound []byte) (rune, bool) {
	if len(sound) == 0 {
		p.heard = append(p.heard, "MISSING")
		return 0, true
	}
	name, ok := p.names[&sound[0]]
	if !ok {
		name = fmt.Sprintf("<%d>", len(sound)) // a message
	}
	p.heard = append(p.heard, name)
	key := p.during[name]
	delete(p.during, name)
	return key, !p.hung
}

func (p *scriptedPhone) wait(d time.Duration) (rune, bool) {
	if d < keyWait {
		key := p.before
		p.before = 0
		return key, !p.hung
	}
	if len(p.keys) == 0 {
		return 0, !p.hung
	}
	key := p.keys[0]
	p.keys = p.keys[1:]
	return key, !p.hung
}

func (p *scriptedPhone) record(time.Duration) ([]byte, rune, bool) {
	p.heard = append(p.heard, "REC")
	key, ok := p.wait(keyWait)
	return p.said, key, ok
}

// keptSettings notes what a phone changed.
type keptSettings struct {
	greetings map[string][]byte
	pins      map[string]*phonePIN
	fail      error
}

func (k *keptSettings) setGreeting(_ context.Context, account string, _ phonePIN, wav []byte) error {
	if k.fail == nil {
		k.greetings[account] = wav
	}
	return k.fail
}

func (k *keptSettings) setPIN(_ context.Context, account string, _ phonePIN, pin *phonePIN) error {
	if k.fail == nil {
		k.pins[account] = pin
	}
	return k.fail
}

func TestEverySpokenWordExists(t *testing.T) {
	words := phoneWords()
	need := []string{"youhave", "new1", "new", "saved1", "saved", "nonew", "none", "listen", "from", "withheld", "line", "menu", "sure", "kept", "deleted", "nomore", "goodbye", "pin", "pinwhose", "pinfree", "wrong", "locked", "sorry", "today", "yesterday", "oclock", "am", "pm",
		"options", "settings", "back", "greeting", "record", "useit", "greetsaved", "greetgone", "nothing", "newpin", "pinagain", "pindiffer", "pinlength", "pinsaved", "pinremoved"}
	for n := range 101 {
		need = append(need, fmt.Sprint("n", n))
	}
	for n := range 31 {
		need = append(need, fmt.Sprint("day", n+1))
	}
	for n := range 12 {
		need = append(need, fmt.Sprint("month", n+1), fmt.Sprint("at", n+1))
	}
	for n := range 9 {
		need = append(need, fmt.Sprint("oh", n+1), fmt.Sprint("press", n+1))
	}
	for n := range 7 {
		need = append(need, fmt.Sprint("week", n))
	}
	for _, name := range need {
		if sound := words[name]; len(sound) < 1200 || len(sound) > 8*8000 {
			t.Errorf("%s: %d samples", name, len(sound))
		}
	}
	if len(words) != len(need) {
		t.Errorf("%d words, %d of them used", len(words), len(need))
	}
}

func TestDescribeMessage(t *testing.T) {
	now := time.Date(2026, 12, 28, 17, 40, 0, 0, time.UTC) // a Monday
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		number string
		at     time.Time
		line   bool
		want   string
	}{
		{"+447700900111", at(0), false, "from n0 n7 n7 n0 n0 , n9 n0 n0 n1 n1 n1 , today at5 n40 pm ,"},
		{"+447700900111", at(17*time.Hour + 35*time.Minute), true, "from n0 n7 n7 n0 n0 , n9 n0 n0 n1 n1 n1 , today at12 oh5 am , line n1 n2 n3 ,"},
		{"+33123456789", at(24 * time.Hour), false, "from n0 n0 n3 n3 , n1 , n2 n3 , n4 n5 , n6 n7 , n8 n9 , yesterday at5 n40 pm ,"},
		{"", at(48*time.Hour + 40*time.Minute), false, "withheld , week6 at5 oclock pm ,"},
		{"Unknown caller", at(25 * 24 * time.Hour), false, "withheld , day3 month12 at5 n40 pm ,"},
	} {
		message := voicemailMessage{Number: c.number, At: c.at, Account: "447700900123@s.whatsapp.net"}
		got := describe(message, now, c.line)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%q\n got %s\nwant %s", c.number, strings.Join(got, " "), c.want)
		}
		for _, name := range got {
			if name != "," && phoneWords()[name] == nil {
				t.Errorf("%q is not a recording", name)
			}
		}
	}
}

func TestMailboxOnAPhone(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 12, 28, 17, 40, 0, 0, time.UTC)
	const home, shop, other = "447700900123@s.whatsapp.net", "447700900456@s.whatsapp.net", "447700900789@s.whatsapp.net"
	box := voicemailTestBox(t)
	fill := func() {
		t.Helper()
		if err := box.remove(ctx, "all"); err != nil {
			t.Fatal(err)
		}
		for i, m := range []voicemailMessage{{ID: "a", Account: home}, {ID: "b", Account: shop}, {ID: "c", Account: home}, {ID: "old", Account: home}, {ID: "x", Account: other}} {
			m.At, m.Number, m.Seconds = now.Add(-time.Duration(i+1)*time.Hour), "+447700900111", 1
			if err := box.store(ctx, m, make([]byte, 2*(8000+i)), false); err != nil { // each its own length
				t.Fatal(err)
			}
		}
		if err := box.markHeard(ctx, "old"); err != nil {
			t.Fatal(err)
		}
	}
	call := func(accounts []string, keys ...rune) string {
		t.Helper()
		p := newScriptedPhone(keys...)
		(&mailbox{box: box, accounts: accounts, line: "6001", now: func() time.Time { return now }, phone: p}).run(ctx)
		var told []string // without the details of each message
		for _, name := range p.heard {
			if strings.HasPrefix(name, "<") || slices.Contains([]string{"n1", "n2", "n3", "new", "new1", "nonew", "saved", "saved1", "none", "kept", "deleted", "nomore", "goodbye", "pin", "pinwhose", "pinfree", "wrong", "locked", "line"}, name) && !strings.HasPrefix(name, "n1") {
				told = append(told, name)
			}
			if name == "MISSING" {
				t.Fatal("silence where a word should be", p.heard)
			}
		}
		return strings.Join(told, " ")
	}
	left := func() (fresh, all int) {
		messages, err := box.list(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range messages {
			if !m.Heard {
				fresh++
			}
		}
		return fresh, len(messages)
	}
	expect := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", what, got, want)
		}
	}

	// Its own line: only its own messages, newest first. Nothing pressed.
	fill()
	expect("own line", call([]string{home}), "n2 new <8000> <8002> saved1 goodbye")
	if fresh, all := left(); fresh != 2 || all != 5 {
		t.Error("played means heard, and only those played:", fresh, all)
	}
	expect("heard all", call([]string{home}, '1', '3', 0, '1', '3', '3'), "nonew n3 saved <8000> kept <8002> <8002> deleted <8003> nomore goodbye")
	if _, all := left(); all != 4 {
		t.Error("3 once keeps a message, 3 twice deletes it:", all)
	}
	// The shared line: everyone's, saying which line.
	fill()
	expect("shared line", call([]string{home, shop}, '*'), "n3 new line n2 n3 <8000> goodbye")
	expect("nothing for it", call([]string{"447700900000@s.whatsapp.net"}), "none goodbye")
	if fresh, _ := left(); fresh != 3 {
		t.Error("* must leave the other messages new:", fresh)
	}

	// PINs: each its own; # alone is for accounts without one.
	fill()
	pin := func(digits string) phonePIN {
		p, err := newPhonePIN(digits)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	box.settings.Store(&voicemailSettings{On: true, PINs: map[string]phonePIN{home: pin("1234"), shop: pin("987654")}})
	expect("the shop's PIN", call([]string{home, shop}, '9', '8', '7', '6', '5', '4', '#'), "pinwhose new1 <8001> nomore goodbye")
	expect("home's PIN, without #", call([]string{home, shop}, '1', '2', '3', '4', 0), "pinwhose n2 new <8000> <8002> saved1 goodbye")
	expect("nothing typed", call([]string{home, shop}), "pinwhose goodbye")
	expect("# with nobody free", call([]string{home, shop}, '#', '#', '#'), "pinwhose wrong pinwhose wrong pinwhose wrong goodbye")
	expect("# for the free one", call([]string{home, other}, '#'), "pinwhose pinfree new1 <8004> nomore goodbye")
	expect("wrong until locked", call([]string{home}, '1', '#', '2', '#', '3', '#'), "pin wrong pin wrong pin wrong goodbye")
	expect("locked", call([]string{home}, '1', '2', '3', '4', '#'), "locked")
	now = now.Add(pinWait)
	if got := call([]string{home}, '1', '2', '3', '4', '#'); !strings.HasPrefix(got, "pin nonew") {
		t.Error("after the wait:", got)
	}
	// Typed before the question, or while "wrong" is still said: no digit is lost.
	early := func(before rune, during map[string]rune, keys ...rune) string {
		t.Helper()
		p := newScriptedPhone(keys...)
		p.before, p.during = before, during
		(&mailbox{box: box, accounts: []string{home, shop}, line: "6001", now: func() time.Time { return now }, phone: p}).run(ctx)
		return strings.Join(slices.DeleteFunc(p.heard, func(name string) bool {
			return !slices.Contains([]string{"pin", "pinwhose", "pinfree", "wrong", "new1", "nonew", "goodbye"}, name)
		}), " ")
	}
	expect("typed at once", early('9', nil, '8', '7', '6', '5', '4', '#'), "nonew goodbye")
	expect("typed during wrong", early(0, map[string]rune{"wrong": '9'}, '1', '#', '8', '7', '6', '5', '4', '#'), "pinwhose wrong nonew goodbye")
	for _, bad := range []string{"", "123", "12a4", "1234567890123"} {
		if _, err := newPhonePIN(bad); err == nil {
			t.Error("accepted as a PIN:", bad)
		}
	}
}

// John, 2026-12-28: change the PIN and the greeting from the phone.
func TestChangingTheMailboxOnAPhone(t *testing.T) {
	ctx := t.Context()
	const home, shop = "447700900123@s.whatsapp.net", "447700900456@s.whatsapp.net"
	box := voicemailTestBox(t)
	loud := make([]byte, 0, 4*voicemailRate)
	for i := range 2 * voicemailRate {
		loud = appendSample(loud, int(6000*math.Sin(2*math.Pi*400*float64(i)/voicemailRate)))
	}
	quiet := make([]byte, 2*voicemailRate)
	said := slices.Concat(quiet, loud, quiet)
	call := func(kept *keptSettings, said []byte, accounts []string, keys ...rune) string {
		t.Helper()
		kept.greetings, kept.pins = make(map[string][]byte), make(map[string]*phonePIN)
		p := newScriptedPhone(keys...)
		p.said = said
		(&mailbox{box: box, accounts: accounts, line: "6001", now: time.Now, phone: p, settings: kept}).run(ctx)
		var told []string
		for _, name := range p.heard {
			if name == "MISSING" {
				t.Fatal("silence where a word should be", p.heard)
			}
			if strings.HasPrefix(name, "<") {
				name = "SOUND"
			}
			told = append(told, name)
		}
		return strings.Join(told, " ")
	}
	one, both := []string{home}, []string{home, shop}
	const set, greet = "settings back ", "greeting back "
	const top, which = "none options " + set, "line n1 n2 n3 press1 line n4 n5 n6 press2 back "
	for _, c := range []struct {
		what     string
		accounts []string
		said     []byte
		fail     error
		keys     string // . presses nothing
		want     string
		greeting string // "saved", "removed" or ""
		pin      string // the new PIN, "removed" or ""
	}{
		{"nothing pressed", one, nil, nil, ".", "none options goodbye", "", ""},
		{"nothing changed", one, nil, nil, "4.", top + "goodbye", "", ""},
		{"a wrong key asks again", one, nil, nil, "47.", top + set + "goodbye", "", ""},
		{"hear the greeting", one, nil, nil, "411..", top + greet + "SOUND " + greet + set + "goodbye", "", ""},
		{"record", one, said, nil, "412#1.", top + greet + "record SOUND REC SOUND useit back greetsaved " + set + "goodbye", "saved", ""},
		{"record twice", one, said, nil, "412#2#1.", top + greet + "record SOUND REC SOUND useit back record SOUND REC SOUND useit back greetsaved " + set + "goodbye", "saved", ""},
		{"no answer", one, said, nil, "412#....", top + greet + "record SOUND REC SOUND useit back useit back " + greet + set + "goodbye", "", ""},
		{"no voice", one, quiet, nil, "412#..", top + greet + "record SOUND REC nothing " + greet + set + "goodbye", "", ""},
		{"not saved", one, said, errors.New("disk full"), "412#1.", top + greet + "record SOUND REC SOUND useit back sorry " + set + "goodbye", "", ""},
		{"remove", one, nil, nil, "413.", top + greet + "greetgone " + set + "goodbye", "removed", ""},
		{"new PIN", one, nil, nil, "422580#2580#.", top + "newpin back pinagain pinsaved " + set + "goodbye", "", "2580"},
		{"longest PIN", one, nil, nil, "42123456789012#123456789012#.", top + "newpin back pinagain pinsaved " + set + "goodbye", "", "123456789012"},
		{"too long", one, nil, nil, "421234567890123413#.", top + "newpin back pinlength " + set + "goodbye", "", ""},
		{"too long the second time", one, nil, nil, "42123456789012#1234567890123413#.", top + "newpin back pinagain pindiffer " + set + "goodbye", "", ""},
		{"too long, without #", one, nil, nil, "421234567890123413..", top + "newpin back pinlength " + set + "goodbye", "", ""},
		{"too short", one, nil, nil, "42258#.", top + "newpin back pinlength " + set + "goodbye", "", ""},
		{"typed differently", one, nil, nil, "422580#2581#.", top + "newpin back pinagain pindiffer " + set + "goodbye", "", ""},
		{"no PIN", one, nil, nil, "42#.", top + "newpin back pinremoved " + set + "goodbye", "", "removed"},
		{"PIN not saved", one, nil, errors.New("disk full"), "422580#2580#.", top + "newpin back pinagain sorry " + set + "goodbye", "", ""},
		{"nothing typed", one, nil, nil, "42.", top + "newpin back goodbye", "", ""},
		// John, 2026-12-28: a way to go back a step without changing anything.
		{"back to the messages", one, nil, nil, "4*.", top + "options goodbye", "", ""},
		{"and in again", one, nil, nil, "4*4**", top + "options " + set + "options goodbye", "", ""},
		{"back from a new PIN", one, nil, nil, "42*.", top + "newpin back " + set + "goodbye", "", ""},
		{"with some digits typed", one, nil, nil, "4225*.", top + "newpin back " + set + "goodbye", "", ""},
		{"back from typing it again", one, nil, nil, "422580#25*1111#1111#.", top + "newpin back pinagain newpin back pinagain pinsaved " + set + "goodbye", "", "1111"},
		{"back twice", one, nil, nil, "422580#**.", top + "newpin back pinagain newpin back " + set + "goodbye", "", ""},
		{"back from the greeting", one, nil, nil, "41*.", top + greet + set + "goodbye", "", ""},
		{"back while recording", one, said, nil, "412**.", top + greet + "record SOUND REC " + greet + set + "goodbye", "", ""},
		{"back after recording", one, said, nil, "412#**.", top + greet + "record SOUND REC SOUND useit back " + greet + set + "goodbye", "", ""},
		{"shared line, the second", both, nil, nil, "4213.", "none options " + which + set + greet + "greetgone " + set + "goodbye", "removed", ""},
		{"shared line, back to choose", both, nil, nil, "41*213.", "none options " + which + set + which + set + greet + "greetgone " + set + "goodbye", "removed", ""},
		{"shared line, back to the messages", both, nil, nil, "41***", "none options " + which + set + which + "options goodbye", "", ""},
		{"shared line, none chosen", both, nil, nil, "4.", "none options " + which + "goodbye", "", ""},
		{"no account on this line", nil, nil, nil, "4", "none goodbye", "", ""},
	} {
		kept := &keptSettings{fail: c.fail}
		keys := []rune(strings.ReplaceAll(c.keys, ".", "\x00"))
		if got := call(kept, c.said, c.accounts, keys...); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.what, got, c.want)
		}
		account := home
		if len(c.accounts) == 2 {
			account = shop
		}
		wav, changed := kept.greetings[account]
		if got := map[bool]string{true: "removed", false: ""}[changed && wav == nil]; c.greeting != "saved" && (got != c.greeting || wav != nil) || c.greeting == "saved" && wav == nil {
			t.Errorf("%s: the greeting: %d bytes, %v", c.what, len(wav), changed)
		}
		if wav != nil { // two seconds of voice, the quiet cut to 0.3 s
			samples, err := parseGreeting(wav)
			if err != nil || len(samples) < 21*meowcaller.SampleRate/10 || len(samples) > 24*meowcaller.SampleRate/10 {
				t.Errorf("%s: %d samples, %v", c.what, len(samples), err)
			}
			if top := slices.Max(samples); top < 0.6 || top > 0.8 {
				t.Errorf("%s: as loud as %v", c.what, top)
			}
		}
		pin, changed := kept.pins[account]
		switch {
		case c.pin == "" && changed, c.pin == "removed" && (!changed || pin != nil), len(c.pin) > 0 && c.pin != "removed" && (pin == nil || !pin.matches(c.pin)):
			t.Errorf("%s: the PIN: %v %v", c.what, pin, changed)
		}
		if len(kept.greetings)+len(kept.pins) > 1 {
			t.Errorf("%s: changed more than one thing", c.what)
		}
	}
}

// Codex, 2026-12-28: * during the beep went unheard, and the recording began.
func TestKeysWhileSomethingIsSaid(t *testing.T) {
	const home = "447700900123@s.whatsapp.net"
	box := voicemailTestBox(t)
	beep := fmt.Sprintf("<%d>", len(greetingUlaw(voicemailBeep())))
	greeting := fmt.Sprintf("<%d>", len(greetingUlaw(box.greeting(home))))
	for _, c := range []struct {
		during, keys, want string
		key                rune
	}{
		{"record", "412.", "record greeting back settings back goodbye", '*'},
		{beep, "412.", "record " + beep + " greeting back settings back goodbye", '*'},
		// A choice made before the menu was read out again counts.
		{greeting, "41" + "1*.", "greeting back " + greeting + " settings back goodbye", '*'},
		{"pinsaved", "422580#2580#.", "pinagain pinsaved goodbye", '*'},
		{"pindiffer", "422580#2581#1111#1111#.", "pinagain pindiffer newpin back pinagain pinsaved settings back goodbye", '2'},
	} {
		p := newScriptedPhone([]rune(strings.ReplaceAll(c.keys, ".", "\x00"))...)
		p.during = map[string]rune{c.during: c.key}
		kept := &keptSettings{greetings: make(map[string][]byte), pins: make(map[string]*phonePIN)}
		(&mailbox{box: box, accounts: []string{home}, line: "6001", now: time.Now, phone: p, settings: kept}).run(t.Context())
		if got := strings.Join(p.heard, " "); !strings.HasSuffix(strings.ReplaceAll(got, "options ", ""), c.want) || len(kept.greetings) != 0 || strings.Contains(got, "REC") {
			t.Errorf("%c during %s:\n got %s\nwant %s", c.key, c.during, got, c.want)
		}
	}
}

// What a phone changes is saved, in use at once, and does not touch what the
// Dashboard set.
func TestPhoneSettingsAreSaved(t *testing.T) {
	ctx := t.Context()
	const home, shop = "447700900123@s.whatsapp.net", "447700900456@s.whatsapp.net"
	passwords, _ := testPasswords(t)
	box := voicemailTestBox(t)
	shopPIN, err := newPhonePIN("987654")
	if err != nil {
		t.Fatal(err)
	}
	set := voicemailSettings{On: true, After: 30, MailTo: map[string]string{home: "home@example.com"}, PINs: map[string]phonePIN{shop: shopPIN}}
	if err := passwords.update(ctx, func(p *passwordValues) { p.Voicemail = set }); err != nil {
		t.Fatal(err)
	}
	box.settings.Store(&set)
	phone := phoneSettings{passwords, box}
	pin, err := newPhonePIN("2580")
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.setPIN(ctx, home, phonePIN{}, &pin); err != nil {
		t.Fatal(err)
	}
	for what, got := range map[string]voicemailSettings{"in use": *box.settings.Load(), "saved": passwords.snapshot().Voicemail} {
		if p := got.PINs[home]; !p.matches("2580") || len(got.PINs) != 2 || !got.On || got.After != 30 || got.MailTo[home] != "home@example.com" {
			t.Errorf("%s: %+v", what, got)
		}
	}
	if len(set.PINs) != 1 {
		t.Error("the settings a call is reading were changed under it")
	}
	// A call that began before this PIN was set must not remove it.
	if err := phone.setPIN(ctx, home, phonePIN{}, nil); !errors.Is(err, errPINChanged) {
		t.Error("an old call removed a new PIN:", err)
	}
	if err := phone.setGreeting(ctx, home, phonePIN{}, nil); !errors.Is(err, errPINChanged) {
		t.Error("an old call changed the greeting:", err)
	}
	// One call sets a PIN, changes it and removes it.
	p := newScriptedPhone('2', '5', '8', '0', '#', '4', '2', '1', '1', '1', '1', '#', '1', '1', '1', '1', '#', '2', '2', '2', '2', '2', '#', '2', '2', '2', '2', '#', '*')
	(&mailbox{box: box, accounts: []string{home}, line: "6001", now: time.Now, phone: p, settings: phone}).run(ctx)
	if pin = box.settings.Load().PINs[home]; !pin.matches("2222") {
		t.Error("two changes in one call:", p.heard)
	}
	if err := phone.setPIN(ctx, home, pin, nil); err != nil {
		t.Fatal(err)
	}
	if left := passwords.snapshot().Voicemail.PINs; len(left) != 1 || len(left[shop].Hash) == 0 {
		t.Error("removing one PIN left", len(left))
	}

	tone := make([]byte, 0, 4*voicemailRate)
	for i := range 2 * voicemailRate {
		tone = appendSample(tone, 8000*(i/10%2*2-1))
	}
	if err := phone.setGreeting(ctx, home, phonePIN{}, greetingWAV(tone)); err != nil {
		t.Fatal(err)
	}
	if err := phone.setGreeting(ctx, shop, shopPIN, []byte("not a recording")); err == nil {
		t.Error("something else was taken for a greeting")
	}
	again := voicemailTestBox(t) // as after a restart
	greetings, err := loadGreetings(ctx, passwords.db)
	if err != nil {
		t.Fatal(err)
	}
	for account, wav := range greetings {
		samples, err := parseGreeting(wav)
		if err != nil {
			t.Fatal(err)
		}
		again.useGreeting(account, samples)
	}
	for what, b := range map[string]*voicemailBox{"in use": box, "saved": again} {
		if got := len(b.greeting(home)); got < 2*meowcaller.SampleRate || got > 3*meowcaller.SampleRate || len(b.greeting(shop)) != len(b.readyMade) {
			t.Errorf("%s: %d samples", what, got)
		}
	}
	if err := phone.setGreeting(ctx, home, phonePIN{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(box.greeting(home)) != len(box.readyMade) {
		t.Error("the greeting was not removed")
	}

	// Codex, 2026-12-28: a caller does not wait for ever for another change,
	// and what was given up does not happen later.
	for what, block := range map[string]func() func(){
		"another change": func() func() { box.changing <- struct{}{}; return func() { <-box.changing } },
		"the settings":   func() func() { passwords.mu.Lock(); return passwords.mu.Unlock },
	} {
		free := block()
		short, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
		began := time.Now()
		if err := phone.setPIN(short, home, phonePIN{}, &pin); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: PIN: %v", what, err)
		}
		if what == "another change" {
			if err := phone.setGreeting(short, home, phonePIN{}, greetingWAV(tone)); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: greeting: %v", what, err)
			}
		}
		if waited := time.Since(began); waited > 5*time.Second {
			t.Errorf("%s: waited %v", what, waited)
		}
		cancel()
		free()
		time.Sleep(50 * time.Millisecond)
		if len(box.settings.Load().PINs[home].Hash)+len(passwords.snapshot().Voicemail.PINs[home].Hash) != 0 || len(box.greeting(home)) != len(box.readyMade) {
			t.Errorf("%s: changed after it was given up", what)
		}
	}
}

// John, 2026-12-28: his Yealink's # was not heard. Some phones start a press
// with a length of 0; packets also get lost.
func TestKeysInTheSound(t *testing.T) {
	event := func(key, end byte, length uint16) []byte {
		return []byte{key, end<<7 | 10, byte(length >> 8), byte(length)}
	}
	type packet struct {
		kind  uint8
		at    uint32
		body  []byte
		first bool
		late  int // this many packets later than it was sent
	}
	header := func(i int, p packet) rtp.Header { // the numbers wrap within the first press
		return rtp.Header{PayloadType: p.kind, Timestamp: p.at, Marker: i == 0 && p.late == 0 || p.first, SequenceNumber: uint16(65534 + i - p.late), SSRC: 1} // #nosec G115 -- meant to wrap
	}
	for name, c := range map[string]struct {
		packets []packet
		want    string
	}{
		"starts at 0":        {[]packet{{101, 160, event(11, 0, 0), false, 0}, {101, 160, event(11, 0, 160), false, 0}, {101, 160, event(11, 1, 320), false, 0}, {101, 160, event(11, 1, 320), false, 0}, {101, 160, event(11, 1, 320), false, 0}}, "#"},
		"the end is lost":    {[]packet{{101, 160, event(1, 0, 160), false, 0}, {101, 800, event(2, 0, 0), false, 0}, {101, 800, event(2, 1, 160), false, 0}}, "12"},
		"only the end":       {[]packet{{101, 160, event(9, 1, 480), false, 0}}, "9"},
		"the same key twice": {[]packet{{101, 160, event(3, 0, 0), false, 0}, {101, 160, event(3, 1, 160), false, 0}, {101, 2000, event(3, 0, 0), false, 0}, {101, 2000, event(3, 1, 160), false, 0}}, "33"},
		// Codex, 2026-12-28: one press must never count as two.
		"the start comes last":   {[]packet{{101, 160, event(3, 0, 160), false, -1}, {101, 160, event(3, 1, 320), false, -1}, {101, 160, event(3, 0, 0), true, 2}}, "3"},
		"the start twice":        {[]packet{{101, 160, event(3, 0, 0), true, 0}, {101, 160, event(3, 1, 320), false, 0}, {101, 160, event(3, 0, 0), true, 2}}, "3"},
		"the last press late":    {[]packet{{101, 160, event(3, 0, 0), true, 0}, {101, 900, event(4, 0, 0), true, -1}, {101, 160, event(3, 1, 320), false, 1}, {101, 900, event(4, 1, 160), false, 0}}, "34"},
		"the clock stands still": {[]packet{{101, 160, event(3, 0, 160), true, 0}, {101, 160, event(3, 1, 320), false, 0}, {101, 160, event(3, 1, 320), true, 0}, {101, 160, event(3, 0, 160), true, 0}, {101, 160, event(3, 1, 320), false, 0}}, "33"},
		"timestamp 0":            {[]packet{{101, 0, event(0, 0, 0), false, 0}, {101, 0, event(0, 1, 160), false, 0}}, "0"},
		"sound, not a key":       {[]packet{{8, 160, make([]byte, 160), false, 0}, {101, 320, event(10, 0, 0), false, 0}}, "*"},
		"not on a phone":         {[]packet{{101, 160, event(12, 0, 0), false, 0}, {101, 320, event(200, 0, 0), false, 0}, {101, 480, []byte{1}, false, 0}}, ""},
		"between two presses":    {[]packet{{101, 160, event(4, 0, 0), false, 0}, {8, 200, make([]byte, 160), false, 0}, {101, 160, event(4, 1, 160), false, 0}}, "4"},
	} {
		events, got := keyEvents{kind: 101, agreed: true}, ""
		for i, p := range c.packets {
			if key := events.key(header(i, p), p.body); key != 0 {
				got += string(key)
			}
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	// Sound counts on between two keys: after 11 minutes of it a new press
	// must not look like an old one (CodeRabbit, PR #32).
	events, number := keyEvents{kind: 101, agreed: true}, uint16(65000)
	for _, quiet := range []int{0, 100, 40000, 32768, 70000} {
		for range quiet {
			number++
			events.key(rtp.Header{PayloadType: 8, SequenceNumber: number, SSRC: 1}, make([]byte, 160))
		}
		number++
		at := rtp.Header{PayloadType: 101, SequenceNumber: number, SSRC: 1, Timestamp: uint32(number) * 160}
		if events.key(at, event(5, 0, 0)) != '5' || events.key(at, event(5, 0, 0)) != 0 {
			t.Error("a key after", quiet, "packets of sound")
		}
	}
	if (&keyEvents{}).key(rtp.Header{}, event(1, 0, 0)) != 0 {
		t.Error("a phone that never agreed on keys pressed one")
	}
}

func TestVoicemailNumber(t *testing.T) {
	for number, want := range map[string]string{"": "1571", "1571": "1571", " *97 ": "*97", "88": "88"} {
		s, err := voicemailSettings{On: true, Dial: number}.validate()
		if err != nil || s.DialNumber() != want {
			t.Errorf("%q: %q %v", number, s.DialNumber(), err)
		}
	}
	for _, number := range []string{"999", "112", "911", "1", "1234567", "+441", "#31", "15 71", "abc"} {
		if _, err := (voicemailSettings{On: true, Dial: number}).validate(); err == nil {
			t.Errorf("%q was accepted", number)
		}
	}
	if (voicemailSettings{}).DialNumber() != "" || (voicemailSettings{On: true, PhoneOff: true}).DialNumber() != "" {
		t.Error("a number that is turned off must not be answered")
	}
}

func TestMessageLight(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	box := voicemailTestBox(t)
	online := func(user, host string) *registrar {
		r := &registrar{user: user, bindingExpiry: now.Add(time.Hour)}
		r.peer = mustAddr(host)
		r.address = mustAddrPort(host + ":5060")
		return r
	}
	own, shared, away := online("6002", "192.0.2.2"), online("6001", "192.0.2.1"), &registrar{user: "6003"}
	var told []string
	answer, lost := map[string]int{}, false
	accounts := map[*registrar][]string{own: {"441"}, shared: {"442", "443"}, away: {"444"}}
	lights := &messageLights{box: box, routes: func() map[*registrar][]string { return accounts }, notify: func(_ context.Context, to sip.Uri, fresh, saved int) (int, error) {
		told = append(told, fmt.Sprintf("%s %d/%d", to.User, fresh, saved))
		if lost {
			return 0, errors.New("no answer")
		}
		return max(answer[to.User], 200), nil
	}}
	expect := func(what string, at time.Time, want ...string) {
		t.Helper()
		told = nil
		lights.check(ctx, at)
		slices.Sort(told)
		if !slices.Equal(told, want) {
			t.Errorf("%s: %v, want %v", what, told, want)
		}
	}
	message := func(id, account string) {
		t.Helper()
		if err := box.store(ctx, voicemailMessage{ID: id, Account: account, At: now}, make([]byte, 160), false); err != nil {
			t.Fatal(err)
		}
	}
	expect("at first, so that an old light goes out", now, "6001 0/0", "6002 0/0")
	expect("nothing new", now.Add(time.Second))
	message("a", "442")
	message("b", "443")
	expect("the shared line's", now.Add(2*time.Second), "6001 2/0")
	if err := box.markHeard(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	expect("heard", now.Add(3*time.Second), "6001 1/1")
	expect("again now and then, for a phone that restarted", now.Add(3*time.Second+lightRepeat), "6001 1/1", "6002 0/0")
	answer["6002"] = 489
	message("c", "441")
	later := now.Add(10 * time.Second)
	expect("a phone that does not know it", later, "6002 1/0")
	message("d", "441")
	expect("is left alone", later.Add(2*lightRepeat), "6001 1/1")
	// Codex, 2026-12-28: a line that loses its last account must go dark,
	// also if the phone cannot be told at once or the line was switched off.
	at := later.Add(time.Second + 2*lightRepeat)
	accounts = map[*registrar][]string{own: {"441"}}
	answer["6001"] = 503
	expect("the shared line's last account moved", at, "6001 0/0")
	expect("not again at once", at.Add(time.Second))
	answer["6001"] = 200
	shared.disabled = true
	expect("but soon", at.Add(lightRetry), "6001 0/0")
	expect("and then no more", at.Add(20*lightRepeat))
	accounts, shared.disabled = map[*registrar][]string{own: {"441"}, shared: {"442", "443"}}, false
	expect("moved back", at.Add(20*lightRepeat), "6001 1/1")
	box.settings.Store(&voicemailSettings{On: true, PhoneOff: true})
	answer["6001"] = 500
	expect("turned off", at.Add(20*lightRepeat+time.Second), "6001 0/0")
	answer["6001"] = 200
	expect("turned off, told in the end", at.Add(21*lightRepeat), "6001 0/0")
	expect("and that is all", at.Add(40*lightRepeat))

	// CodeRabbit, PR #32.
	box.settings.Store(&voicemailSettings{On: true})
	at = now.Add(time.Minute)
	accounts = map[*registrar][]string{shared: {"445"}}
	lights.lines = nil
	expect("dark", at, "6001 0/0")
	message("e", "445")
	lost = true
	expect("it may have heard this", at.Add(time.Second), "6001 1/0")
	lost = false
	accounts = nil
	expect("so it is put out", at.Add(time.Second+lightRetry), "6001 0/0")
	accounts = map[*registrar][]string{shared: {"445"}}
	answer["6001"] = 480
	expect("temporarily unavailable", at.Add(time.Minute), "6001 1/0")
	answer["6001"] = 200
	expect("is tried again", at.Add(time.Minute+lightRetry), "6001 1/0")
	// The line is removed, and with it where its phone is.
	accounts, shared.disabled, shared.address, shared.bindingExpiry = nil, true, netip.AddrPort{}, time.Time{}
	expect("removed", at.Add(2*time.Minute), "6001 0/0")
	expect("once", at.Add(3*time.Minute))
}
