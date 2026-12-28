package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
)

// scriptedPhone presses the next key each time the menu or a question ends.
type scriptedPhone struct {
	names map[*byte]string
	heard []string
	keys  []rune // 0 presses nothing
	hung  bool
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
	return 0, !p.hung
}

func (p *scriptedPhone) wait(d time.Duration) (rune, bool) {
	if d < keyWait {
		return 0, !p.hung
	}
	if len(p.keys) == 0 {
		return 0, !p.hung
	}
	key := p.keys[0]
	p.keys = p.keys[1:]
	return key, !p.hung
}

func TestEverySpokenWordExists(t *testing.T) {
	words := phoneWords()
	need := []string{"youhave", "new1", "new", "saved1", "saved", "nonew", "none", "listen", "from", "withheld", "line", "menu", "sure", "kept", "deleted", "nomore", "goodbye", "pin", "wrong", "locked", "sorry", "today", "yesterday", "oclock", "am", "pm"}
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
		need = append(need, fmt.Sprint("oh", n+1))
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
			if strings.HasPrefix(name, "<") || slices.Contains([]string{"n1", "n2", "n3", "new", "new1", "nonew", "saved", "saved1", "none", "kept", "deleted", "nomore", "goodbye", "pin", "wrong", "locked", "line"}, name) && !strings.HasPrefix(name, "n1") {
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
	expect("own line", call([]string{home}), "n2 new <8000> <8002> saved1 nomore goodbye")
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
	expect("the shop's PIN", call([]string{home, shop}, '9', '8', '7', '6', '5', '4', '#'), "pin new1 <8001> nomore goodbye")
	expect("home's PIN, without #", call([]string{home, shop}, '1', '2', '3', '4', 0), "pin n2 new <8000> <8002> saved1 nomore goodbye")
	expect("nothing typed", call([]string{home, shop}), "pin goodbye")
	expect("# with nobody free", call([]string{home, shop}, '#', '#', '#'), "pin wrong pin wrong pin wrong goodbye")
	expect("# for the free one", call([]string{home, other}, '#'), "pin new1 <8004> nomore goodbye")
	expect("wrong until locked", call([]string{home}, '1', '#', '2', '#', '3', '#'), "pin wrong pin wrong pin wrong goodbye")
	expect("locked", call([]string{home}, '1', '2', '3', '4', '#'), "locked")
	now = now.Add(pinWait)
	if got := call([]string{home}, '1', '2', '3', '4', '#'); !strings.HasPrefix(got, "pin nonew") {
		t.Error("after the wait:", got)
	}
	for _, bad := range []string{"", "123", "12a4", "1234567890123"} {
		if _, err := newPhonePIN(bad); err == nil {
			t.Error("accepted as a PIN:", bad)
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
	answer := map[string]int{}
	accounts := map[*registrar][]string{own: {"441"}, shared: {"442", "443"}, away: {"444"}}
	lights := &messageLights{box: box, routes: func() map[*registrar][]string { return accounts }, notify: func(_ context.Context, to sip.Uri, fresh, saved int) (int, error) {
		told = append(told, fmt.Sprintf("%s %d/%d", to.User, fresh, saved))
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
}
