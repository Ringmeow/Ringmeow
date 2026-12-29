package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo/sip"
	"github.com/nyaruka/phonenumbers/v2"
	"github.com/pion/rtp"
	"golang.org/x/crypto/argon2"
)

// A home phone can listen to the messages: it dials a number that Ringmeow
// answers itself. A phone on an account's own line hears that account's
// messages, one on the shared line those of every account that uses it. The
// words are recordings, so names cannot be said: numbers are.

const defaultVoicemailDial = "1571" // as BT customers know it

var voicemailDial = regexp.MustCompile(`^\*?[0-9]{2,6}$`)

// neverVoicemail are numbers a phone must be able to dial for help. Ringmeow
// cannot call them, and it must not answer them with voicemail either.
var neverVoicemail = []string{"000", "101", "110", "111", "112", "113", "115", "116", "117", "118", "119", "911", "988", "999"}

// DialNumber is what a home phone dials, or "" when that is turned off.
func (s voicemailSettings) DialNumber() string {
	switch {
	case !s.On || s.PhoneOff:
		return ""
	case s.Dial == "":
		return defaultVoicemailDial
	}
	return s.Dial
}

func validVoicemailDial(number string) bool {
	return voicemailDial.MatchString(number) && !slices.Contains(neverVoicemail, number)
}

// phonePIN keeps one account's messages to whoever knows it.
type phonePIN struct {
	Hash []byte
	Salt []byte
}

var pinDigits = regexp.MustCompile(`^[0-9]{4,12}$`)

func newPhonePIN(pin string) (phonePIN, error) {
	if !pinDigits.MatchString(pin) {
		return phonePIN{}, errors.New("Choose a PIN of 4 to 12 digits.")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return phonePIN{}, errors.New("The PIN could not be saved. Try again.")
	}
	return phonePIN{Hash: argon2.IDKey([]byte(pin), salt, 2, adminArgon2Memory, 1, 32), Salt: salt}, nil
}

func (p phonePIN) matches(pin string) bool {
	return len(p.Hash) != 0 && pinDigits.MatchString(pin) && subtle.ConstantTimeCompare(argon2.IDKey([]byte(pin), p.Salt, 2, adminArgon2Memory, 1, 32), p.Hash) == 1
}

// pinGuard makes guessing a PIN slow: after six wrong ones, a line waits.
type pinGuard struct {
	mu    sync.Mutex
	wrong map[string]int
	until map[string]time.Time
}

const (
	pinTries = 6
	pinWait  = 15 * time.Minute
)

func (g *pinGuard) locked(line string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return now.Before(g.until[line])
}

func (g *pinGuard) tried(line string, right bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wrong == nil {
		g.wrong, g.until = make(map[string]int), make(map[string]time.Time)
	}
	if right {
		delete(g.wrong, line)
		return
	}
	if g.wrong[line]++; g.wrong[line] >= pinTries {
		delete(g.wrong, line)
		g.until[line] = now.Add(pinWait)
	}
}

// The spoken words, 8 kHz mu-law, in the Isabella voice (bf_isabella) of the
// Kokoro speech model, Apache 2.0.
var phoneWords = sync.OnceValue(func() map[string][]byte {
	raw, _ := dashboardFiles.ReadFile("admin_assets/voicemail-prompts.ulaw")
	index, _ := dashboardFiles.ReadFile("admin_assets/voicemail-prompts.json")
	var places map[string][2]int
	if json.Unmarshal(index, &places) != nil {
		return nil
	}
	words := make(map[string][]byte, len(places))
	for name, at := range places {
		if at[0] >= 0 && at[1] >= 0 && at[0]+at[1] <= len(raw) {
			words[name] = raw[at[0] : at[0]+at[1]]
		}
	}
	return words
})

// handset is the phone that dialled in. Both functions end early when a key
// is pressed, and return its digit, "*" or "#"; 0 means none. ok is false
// once the phone has hung up.
type handset interface {
	say(ulaw []byte) (key rune, ok bool)
	wait(d time.Duration) (key rune, ok bool)
	// record listens until a key is pressed or longest is over, and returns
	// 16-bit sound at 8 kHz.
	record(longest time.Duration) (pcm []byte, key rune, ok bool)
}

// mailbox is one call to the voicemail number.
type mailbox struct {
	box      *voicemailBox
	accounts []string // those that ring on the phone's line
	line     string   // the phone's login, for counting wrong PINs
	now      func() time.Time
	phone    handset
	settings mailboxSettings
	early    rune                // a key pressed before the question, see tell
	pins     map[string]phonePIN // as they were when it opened
}

const keyWait = 5 * time.Second

// words says recordings one after the other.
func (m *mailbox) words(names ...string) (rune, bool) {
	all := phoneWords()
	for _, name := range names {
		if name == "," {
			if key, ok := m.phone.wait(250 * time.Millisecond); key != 0 || !ok {
				return key, ok
			}
			continue
		}
		if key, ok := m.phone.say(all[name]); key != 0 || !ok {
			return key, ok
		}
	}
	return 0, true
}

// open asks for a PIN if an account on this line has one, and returns the
// accounts to play. On a shared line the PIN chooses whose; # alone chooses
// those without one.
func (m *mailbox) open() (accounts []string, ok bool) {
	m.pins = m.box.settings.Load().PINs
	pins := m.pins
	var free []string
	for _, account := range m.accounts {
		if len(pins[account].Hash) == 0 {
			free = append(free, account)
		}
	}
	if len(free) == len(m.accounts) {
		m.early = 0 // nothing was asked yet
		return free, true
	}
	question := []string{"pin"}
	if len(m.accounts) > 1 { // a phone for several accounts: whose PIN?
		question = []string{"pinwhose"}
	}
	if len(free) != 0 {
		question = append(question, ",", "pinfree")
	}
	for range 3 {
		if m.box.pins.locked(m.line, m.now()) {
			m.words("locked")
			return nil, false
		}
		pin, ok := m.askPIN(question...)
		if !ok {
			return nil, false
		}
		if pin == "" && len(free) != 0 {
			return free, true
		}
		for _, account := range m.accounts {
			if pins[account].matches(pin) {
				accounts = append(accounts, account)
			}
		}
		if m.box.pins.tried(m.line, len(accounts) != 0, m.now()); len(accounts) != 0 {
			return accounts, true
		}
		// Whoever types the next one already now loses no digit.
		if !m.tell("wrong", ",") {
			return nil, false
		}
	}
	m.words("goodbye")
	return nil, false
}

// askPIN returns "*" if that is pressed to go back: only a new PIN has
// something to go back to.
func (m *mailbox) askPIN(question ...string) (string, bool) {
	var pin strings.Builder
	key, ok := m.early, true
	m.early = 0
	if key == 0 {
		key, ok = m.words(question...)
	}
	if ok && key == 0 {
		key, ok = m.phone.wait(2 * keyWait)
	}
	for {
		if !ok {
			return "", false
		}
		if key == '#' || key == 0 && pin.Len() != 0 {
			return pin.String(), true
		}
		if key >= '0' && key <= '9' {
			// All the digits belong to the PIN, also those that make it too
			// long: none may choose from a menu.
			if pin.Len() <= 12 {
				pin.WriteRune(key)
			}
		} else if key == '*' && question[0] != "pin" && question[0] != "pinwhose" {
			return "*", true
		} else if key == 0 { // nothing typed at all
			m.words("goodbye")
			return "", false
		}
		key, ok = m.phone.wait(keyWait)
	}
}

// run plays the messages, the new ones first and each kind newest first.
func (m *mailbox) run(ctx context.Context) {
	var ok bool
	if m.early, ok = m.phone.wait(500 * time.Millisecond); !ok {
		return
	}
	accounts, ok := m.open()
	if !ok {
		return
	}
	messages, err := m.box.list(ctx)
	if err != nil {
		m.words("sorry")
		return
	}
	var fresh, saved []voicemailMessage
	for _, message := range messages {
		switch {
		case !slices.Contains(accounts, message.Account):
		case message.Heard:
			saved = append(saved, message)
		default:
			fresh = append(fresh, message)
		}
	}
	var lead []string
	switch {
	case len(fresh) != 0:
		if _, ok = m.words(counted(len(fresh), "new1", "new")...); !ok || !m.play(ctx, fresh, len(accounts) > 1) {
			return
		}
		if len(saved) == 0 {
			lead = []string{"nomore", ","}
		}
	case len(saved) != 0:
		lead = []string{"nonew", ","}
	default:
		lead = []string{"none", ","}
	}
	for {
		if len(saved) != 0 {
			lead = append(append(lead, counted(len(saved), "saved1", "saved")...), "listen", ",")
		}
		if len(accounts) != 0 {
			lead = append(lead, "options")
		}
		key, ok := m.ask(lead...)
		switch {
		case !ok:
			return
		case key == '1' && len(saved) != 0:
			if !m.play(ctx, saved, len(accounts) > 1) {
				return
			}
			saved, lead = nil, []string{"nomore", ","}
		case key == '4' && len(accounts) != 0:
			if !m.change(ctx, accounts) {
				return
			}
			lead = nil // back at this menu
		default:
			m.words("goodbye")
			return
		}
	}
}

func counted(n int, one, more string) []string {
	if n == 1 {
		more = one
	}
	return []string{"youhave", "n" + strconv.Itoa(min(n, 100)), more, ","}
}

// play plays messages in turn: 1 plays one again, 2 keeps it, 3 twice
// deletes it, # goes on and * ends the call. It reports false when the call is over.
func (m *mailbox) play(ctx context.Context, messages []voicemailMessage, sayLine bool) bool {
	for _, message := range messages {
		wav, _, err := m.box.audio(ctx, message.ID)
		if err != nil || len(wav) < wavHeader {
			continue // deleted in the Dashboard meanwhile
		}
		sound := toUlaw(wav[wavHeader:])
		for again := true; again; {
			again = false
			key, ok := m.words(describe(message, m.now(), sayLine)...)
			if ok && key == 0 {
				if err := m.box.markHeard(ctx, message.ID); err != nil {
					log.Print("Could not note that a voicemail message was played.")
				}
				key, ok = m.phone.say(sound)
			}
			if ok && key == 0 {
				key, ok = m.words(",", "menu")
			}
			if ok && key == 0 {
				key, ok = m.phone.wait(keyWait)
			}
			if ok && key == '3' { // a slip of the finger must not lose a message
				if key, ok = m.words("sure"); ok && key == 0 {
					key, ok = m.phone.wait(keyWait)
				}
				switch key {
				case '3':
				case '1', '*':
				default:
					key = '2'
				}
			}
			if !ok {
				return false
			}
			switch key {
			case '1':
				again = true
			case '2':
				_, ok = m.words("kept", ",")
			case '3':
				if err := m.box.remove(ctx, message.ID); err != nil {
					m.words("sorry")
					return false
				}
				_, ok = m.words("deleted", ",")
			case '*':
				m.words("goodbye")
				return false
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

// describe says who left a message, when, and on which line.
func describe(message voicemailMessage, now time.Time, sayLine bool) []string {
	digits := func(s string) (names []string) {
		for _, c := range s {
			if c >= '0' && c <= '9' {
				names = append(names, "n"+string(c))
			} else if len(names) != 0 && names[len(names)-1] != "," {
				names = append(names, ",")
			}
		}
		return names
	}
	own, _, _ := strings.Cut(message.Account, "@")
	names := []string{"withheld", ","}
	if spoken := digits(spokenNumber(message.Number, own)); len(spoken) != 0 {
		names = append(append([]string{"from"}, spoken...), ",")
	}
	at := message.At.In(now.Location())
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC) }
	switch days := int(day(now).Sub(day(at)).Hours() / 24); {
	case days <= 0:
		names = append(names, "today")
	case days == 1:
		names = append(names, "yesterday")
	case days < 7:
		names = append(names, "week"+strconv.Itoa(int(at.Weekday())))
	default:
		names = append(names, "day"+strconv.Itoa(at.Day()), "month"+strconv.Itoa(int(at.Month())))
	}
	names = append(names, "at"+strconv.Itoa((at.Hour()+11)%12+1))
	switch minute := at.Minute(); {
	case minute == 0:
		names = append(names, "oclock")
	case minute < 10:
		names = append(names, "oh"+strconv.Itoa(minute))
	default:
		names = append(names, "n"+strconv.Itoa(minute))
	}
	half := "am"
	if at.Hour() >= 12 {
		half = "pm"
	}
	names = append(names, half, ",")
	if sayLine && len(own) >= 3 {
		names = append(append(append(names, "line"), digits(own[len(own)-3:])...), ",")
	}
	return names
}

// spokenNumber is a caller's number as someone would dial it from the
// account's own country, with spaces where people pause.
func spokenNumber(number, account string) string {
	parsed, err := phonenumbers.Parse(number, "ZZ")
	if err != nil {
		return "" // not a number, so withheld
	}
	if own, err := phonenumbers.Parse("+"+account, "ZZ"); err == nil && own.GetCountryCode() == parsed.GetCountryCode() {
		return phonenumbers.Format(parsed, phonenumbers.NATIONAL)
	}
	return "00" + strings.TrimPrefix(phonenumbers.Format(parsed, phonenumbers.INTERNATIONAL), "+")
}

// inviteMailbox lets a signed-in phone through to its messages. It does not
// take the call slot: a WhatsApp call can come in meanwhile, and rings as for
// a phone that is in use.
func (o *outgoingCalls) inviteMailbox(next func(), req *sip.Request, respond func(int, string), peer netip.Addr, state callState, route *registrar) {
	var linked []string
	for _, account := range o.accounts.list() {
		identity := account.sipIdentity()
		if identity == "" {
			continue
		}
		if slices.Contains(state.ringLines(identity, o.shared), route) {
			linked = append(linked, identity)
		}
	}
	offer, valid := normalizeSIPAudioSDP(req.Body(), peer, o.shared.protocol == "tls")
	if !valid {
		respond(488, "Not Acceptable Here")
		return
	}
	if !o.playing.CompareAndSwap(false, true) {
		respond(486, "Busy Here")
		return
	}
	defer o.playing.Store(false)
	id := req.CallID().Value()
	if _, loaded := o.dialogs.active.LoadOrStore(id, peer); loaded {
		respond(482, "Call already exists")
		return
	}
	defer o.dialogs.active.CompareAndDelete(id, peer)
	keys := &phoneKeys{pressed: make(chan rune, 16)}
	o.listening.Store(id, keys)
	defer o.listening.Delete(id)
	o.authorized.Store(id, outgoingTarget{peer: peer, keys: keys, mailbox: &mailbox{box: o.voicemail, accounts: linked, line: route.login(), now: time.Now, settings: phoneSettings{o.passwords, o.voicemail}}})
	defer o.authorized.Delete(id)
	req.SetBody(offer)
	next()
}

// login is the line's SIP username.
func (r *registrar) login() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.user
}

// callMailbox answers a phone that dialled the voicemail number.
func (o *outgoingCalls) callMailbox(d *diago.DialogServerSession, target outgoingTarget) {
	ctx, cancel := context.WithTimeout(d.Context(), 30*time.Minute)
	defer cancel()
	med, err := d.Answer(diago.AnswerOptions{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw, media.CodecTelephoneEvent8000}})
	if err != nil {
		if d.Context().Err() == nil && d.InviteResponse == nil {
			_ = d.Respond(488, "Could not negotiate audio", nil)
		}
		return
	}
	target.keys.answered(d.InviteRequest, d.InviteResponse)
	defer func() {
		bye, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = d.Hangup(bye)
	}()
	remote, valid := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	if !valid || remote.Unmap() != target.peer {
		return
	}
	phone, err := newSIPHandset(ctx, cancel, med, target.peer, target.keys)
	if err != nil {
		return
	}
	target.mailbox.phone = phone
	target.mailbox.run(ctx)
	_, _ = phone.wait(200 * time.Millisecond) // let the last word out before hanging up
}

// sipHandset is a phone on a SIP call. The writer keeps time: each piece of
// 20 ms waits for its turn.
type sipHandset struct {
	ctx   context.Context
	keys  chan rune
	write func([]byte) (int, error)
	alaw  bool
	// heard has the sound from the phone while record is listening.
	listening atomic.Bool
	heard     chan []byte
}

func newSIPHandset(ctx context.Context, hungUp func(), med *diago.DialogMedia, peer netip.Addr, keys *phoneKeys) (*sipHandset, error) {
	var props diago.MediaProps
	reader, err := med.AudioReader(diago.WithAudioReaderMediaProps(&props))
	if err != nil {
		return nil, err
	}
	writer, err := med.AudioWriter()
	if err != nil {
		return nil, err
	}
	// A phone without this kind of keys may still send them another way (see
	// infoKey), or have none: then the messages play one after the other.
	var events keyEvents
	for _, codec := range med.MediaSession().CommonCodecs() {
		if strings.EqualFold(codec.Name, media.CodecTelephoneEvent8000.Name) {
			events.kind, events.agreed = codec.PayloadTypeRecv(), true
		}
	}
	if !events.agreed {
		log.Printf("The phone at %s did not offer to send its keys in the sound (RFC 2833), so only keys sent as SIP INFO will work.", peer)
	}
	decode := audio.DecodeUlawTo
	if props.Codec.PayloadType == media.CodecAudioAlaw.PayloadType {
		decode = audio.DecodeAlawTo
	}
	phone := &sipHandset{ctx: ctx, keys: keys.pressed, write: writer.Write, alaw: props.Codec.PayloadType == media.CodecAudioAlaw.PayloadType, heard: make(chan []byte, 50)}
	go func() {
		defer hungUp()
		buffer := make([]byte, media.RTPBufSize)
		for ctx.Err() == nil {
			n, err := reader.Read(buffer)
			if err != nil {
				return
			}
			source, ok := med.MediaSession().ReadRTPFromAddr.(*net.UDPAddr)
			if !ok || source.AddrPort().Addr().Unmap() != peer {
				continue
			}
			if key := events.key(med.RTPPacketReader.PacketHeader, buffer[:n]); key != 0 {
				keys.press("sound", key)
			}
			if phone.listening.Load() && med.RTPPacketReader.PacketHeader.PayloadType == props.Codec.PayloadType {
				pcm := make([]byte, 2*n)
				if n, err := decode(pcm, buffer[:n]); err == nil {
					select {
					case phone.heard <- pcm[:n]:
					default:
					}
				}
			}
		}
	}()
	return phone, nil
}

// keyEvents finds the keys among the packets of a call (RFC 4733). Each press
// is a run of packets with the same timestamp, and counts at the first one
// that arrives: the library's own reader misses a press that starts with a
// length of 0, as some phones do, or whose last packet is lost.
type keyEvents struct {
	agreed bool
	kind   uint8 // the payload type for keys in this call
	seen   bool
	ended  bool
	last   rtp.Header // of the newest packet about a key
	// newest counts on from there with every packet of the same source, sound
	// too: the numbers in the packets wrap at 65535, after 20 minutes.
	newest  int64
	lastKey int64
}

func (e *keyEvents) key(packet rtp.Header, payload []byte) rune {
	const digits = "0123456789*#"
	same := e.seen && packet.SSRC == e.last.SSRC
	place := int64(packet.SequenceNumber)
	if same {
		place = e.newest + int64(int16(packet.SequenceNumber-uint16(e.newest))) // #nosec G115 -- the distance, forwards or back
	}
	lastKey := e.lastKey
	if same {
		e.newest = max(e.newest, place)
	}
	if !e.agreed || packet.PayloadType != e.kind || len(payload) < 4 || int(payload[0]) >= len(digits) {
		return 0
	}
	if same && place <= lastKey { // late or repeated: never a new press
		return 0
	}
	end := payload[1]&0x80 != 0
	// The clock of a phone that sends no sound meanwhile can stand still:
	// then the mark on the first packet tells two presses apart.
	again := same && packet.Timestamp == e.last.Timestamp && !(packet.Marker && !end && e.ended)
	e.ended = end || again && e.ended
	e.seen, e.last, e.lastKey, e.newest = true, packet, place, max(place, e.newest)
	if !same {
		e.newest = place
	}
	if again {
		return 0
	}
	return rune(digits[payload[0]])
}

// phoneKeys are the keys pressed on a phone during one call.
type phoneKeys struct {
	pressed chan rune
	mu      sync.Mutex
	way     string // how this phone sends its keys; some do it both ways at once
	// The call's own details, so that nothing outside it can press a key.
	remoteTag, localTag string
	sequence            uint32
}

// press never waits: keys nobody is listening for are dropped. A phone that
// sends each key in the sound and as a request is heard one way only, or one
// press would count as two.
func (k *phoneKeys) press(way string, key rune) {
	if !strings.ContainsRune("0123456789*#", key) {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.way == "" {
		k.way = way
	}
	if k.way != way {
		return
	}
	select {
	case k.pressed <- key:
	default:
	}
}

// answered notes the call's details once it is set up.
func (k *phoneKeys) answered(invite *sip.Request, response *sip.Response) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if from, to, sequence := invite.From(), response.To(), invite.CSeq(); from != nil && to != nil && sequence != nil {
		k.remoteTag, _ = from.Params.Get("tag")
		k.localTag, _ = to.Params.Get("tag")
		k.sequence = max(k.sequence, sequence.SeqNo)
	}
}

// inCall reports whether a request belongs to this call and is a new one.
func (k *phoneKeys) inCall(req *sip.Request) bool {
	from, to, sequence := req.From(), req.To(), req.CSeq()
	if from == nil || to == nil || sequence == nil {
		return false
	}
	remote, _ := from.Params.Get("tag")
	local, _ := to.Params.Get("tag")
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.localTag == "" || k.remoteTag == "" || remote != k.remoteTag || local != k.localTag || sequence.SeqNo <= k.sequence {
		return false
	}
	k.sequence = sequence.SeqNo
	return true
}

const (
	ulawSilence = 0xff
	wavHeader   = 44 // of a saved message, see voicemailWAV
)

func (h *sipHandset) say(ulaw []byte) (rune, bool) {
	for len(ulaw) != 0 {
		var frame [sipSamples]byte
		n := copy(frame[:], ulaw)
		for i := n; i < len(frame); i++ {
			frame[i] = ulawSilence
		}
		ulaw = ulaw[n:]
		if key, ok := h.frame(frame[:]); key != 0 || !ok {
			return key, ok
		}
	}
	return 0, true
}

func (h *sipHandset) wait(d time.Duration) (rune, bool) {
	var frame [sipSamples]byte
	for ; d > 0; d -= 20 * time.Millisecond {
		for i := range frame {
			frame[i] = ulawSilence
		}
		if key, ok := h.frame(frame[:]); key != 0 || !ok {
			return key, ok
		}
	}
	return 0, true
}

func (h *sipHandset) record(longest time.Duration) (pcm []byte, key rune, ok bool) {
	if key, ok = h.wait(100 * time.Millisecond); key != 0 || !ok { // the end of the beep, heard back
		return nil, key, ok
	}
	for len(h.heard) != 0 {
		<-h.heard // from before
	}
	h.listening.Store(true)
	defer h.listening.Store(false)
	limit := int(longest.Seconds() * voicemailRate * 2)
	for len(pcm) < limit {
		key, ok = h.wait(20 * time.Millisecond)
		for more := true; more; {
			select {
			case part := <-h.heard:
				pcm = append(pcm, part...)
			default:
				more = false
			}
		}
		pcm = pcm[:min(len(pcm), limit)]
		if key != 0 || !ok {
			return pcm, key, ok
		}
		longest -= 20 * time.Millisecond // a phone that sends nothing must not keep it waiting
		if longest <= 0 {
			break
		}
	}
	return pcm, 0, true
}

func (h *sipHandset) frame(ulaw []byte) (rune, bool) {
	select {
	case <-h.ctx.Done():
		return 0, false
	case key := <-h.keys:
		return key, true
	default:
	}
	if h.alaw {
		var pcm [sipSamples * 2]byte
		var alaw [sipSamples]byte
		if _, err := audio.DecodeUlawTo(pcm[:], ulaw); err != nil {
			return 0, false
		}
		if _, err := audio.EncodeAlawTo(alaw[:], pcm[:]); err != nil {
			return 0, false
		}
		ulaw = alaw[:]
	}
	_, err := h.write(ulaw)
	return 0, err == nil
}

// toUlaw is 16-bit sound as a phone call carries it.
func toUlaw(pcm []byte) []byte {
	ulaw := make([]byte, len(pcm)/2)
	n, _ := audio.EncodeUlawTo(ulaw, pcm[:len(ulaw)*2])
	return ulaw[:n]
}

// infoKey answers a SIP INFO request during a call to the voicemail number:
// some phones send keys that way instead of in the sound. It reports false if
// there is no such call.
func (o *outgoingCalls) infoKey(req *sip.Request, respond func(int, string)) bool {
	found, ok := o.listening.Load(req.CallID().Value())
	if !ok {
		return false
	}
	keys := found.(*phoneKeys)
	kind := req.ContentType()
	switch {
	case !keys.inCall(req):
		respond(481, "Call/Transaction Does Not Exist")
	case kind == nil || !strings.EqualFold(kind.Value(), "application/dtmf-relay") || len(req.Body()) > 256:
		respond(415, "Unsupported Media Type")
	default:
		for line := range strings.Lines(string(req.Body())) {
			if name, value, found := strings.Cut(line, "="); found && strings.EqualFold(strings.TrimSpace(name), "signal") {
				if value = strings.TrimSpace(value); len(value) == 1 {
					keys.press("INFO", rune(value[0]))
				}
				break // one key in each request
			}
		}
		respond(200, "OK")
	}
	return true
}
