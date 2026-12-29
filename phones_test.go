package main

import (
	"context"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// house is Ringmeow with real SIP phones, all on this computer.
type house struct {
	t         *testing.T
	ctx       context.Context
	passwords *adminPasswords
	admin     string
	shared    *registrar
	accounts  *whatsappAccounts
	calls     *outgoingCalls
	port      int
}

// homePhone is one phone. With pickUp set it answers; its sound is a tone.
type homePhone struct {
	house    *house
	user     string
	password string
	port     int
	phone    *diago.Diago
	client   *sipgo.Client
	rang     atomic.Int32
	now      atomic.Bool
	shown    atomic.Pointer[string] // who rang it
	answer   chan bool              // true picks up, false refuses
	talking  chan *talk
}

type talk struct {
	ended context.Context
	hz    atomic.Int64 // what is heard
	hang  func()
}

const phoneTestPassword = "test-only sufficiently long password for "

func newHouse(t *testing.T) *house {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	h := &house{t: t, ctx: ctx, port: udpPort(t)}
	h.passwords, h.admin = testPasswords(t)
	h.shared = &registrar{peer: mustAddr("127.0.0.1"), user: "6001", password: phoneTestPassword + "6001", protocol: "udp"}
	h.passwords.values.OutgoingCalls, h.passwords.values.SharedSIPDisabled = false, false
	h.passwords.initializeRoutes(h.shared)
	h.accounts = &whatsappAccounts{}
	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ua.Close() })
	server, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	server.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) { h.passwords.register(h.shared, req, tx) })
	dialogs := &sipDialogPeers{registrar: h.shared}
	ringmeow := diago.NewDiago(ua, diago.WithServer(server), diago.WithServerRequestMiddleware(dialogs.middleware),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw}}),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: h.port, RewriteContact: true}))
	gate, err := newCallGate("")
	if err != nil {
		t.Fatal(err)
	}
	h.calls = &outgoingCalls{passwords: h.passwords, accounts: h.accounts, shared: h.shared, dialogs: dialogs, slot: gate,
		ringer: phoneRinger{phone: ringmeow, dialogs: dialogs, note: func(string) {}}}
	dialogs.outgoing = h.calls
	if err := ringmeow.ServeBackground(ctx, h.calls.serve); err != nil {
		t.Fatal(err)
	}
	return h
}

// addPhone adds a phone to Ringmeow and signs it in.
func (h *house) addPhone(number, name string, codec media.Codec) *homePhone {
	h.t.Helper()
	if err := h.passwords.addPhone(h.ctx, h.shared, h.admin, number, name, phoneTestPassword+number); err != nil {
		h.t.Fatal(err)
	}
	return h.signIn(number, codec)
}

func (h *house) signIn(user string, codec media.Codec) *homePhone {
	h.t.Helper()
	p := &homePhone{house: h, user: user, password: phoneTestPassword + user, port: udpPort(h.t), answer: make(chan bool, 4), talking: make(chan *talk, 4)}
	ua, err := sipgo.NewUA()
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { ua.Close() })
	p.phone = diago.NewDiago(ua, diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{codec, media.CodecTelephoneEvent8000}}),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: p.port}))
	if err := p.phone.ServeBackground(h.ctx, p.ringing); err != nil {
		h.t.Fatal(err)
	}
	if p.client, err = sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(p.port)); err != nil {
		h.t.Fatal(err)
	}
	register := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "127.0.0.1", Port: h.port})
	contact := sip.Uri{User: user, Host: "127.0.0.1", Port: p.port}
	register.AppendHeader(&sip.ToHeader{Address: contact})
	register.AppendHeader(&sip.ContactHeader{Address: contact})
	res, err := p.client.Do(h.ctx, register)
	if err == nil && res.StatusCode == 401 {
		res, err = p.client.DoDigestAuth(h.ctx, register, res, sipgo.DigestAuth{Username: user, Password: p.password})
	}
	if err != nil || res.StatusCode != 200 {
		h.t.Fatal("signing in as", user, res, err)
	}
	return p
}

func (p *homePhone) ringing(d *diago.DialogServerSession) {
	name := d.InviteRequest.From().DisplayName + " " + d.FromUser()
	p.shown.Store(&name)
	p.rang.Add(1)
	p.now.Store(true)
	defer p.now.Store(false)
	if d.Ringing() != nil {
		return
	}
	select {
	case <-d.Context().Done():
	case <-p.house.ctx.Done():
	case pick := <-p.answer:
		if !pick {
			_ = d.Respond(486, "Busy Here", nil)
			return
		}
		med, err := d.Answer(diago.AnswerOptions{})
		if err != nil {
			return
		}
		p.talking <- p.talk(d.Context(), med, func() { _ = d.Hangup(p.house.ctx) })
		<-d.Context().Done()
	}
}

// talk plays the phone's own tone (its number in Hz, about) and notes the
// pitch of what it hears.
func (p *homePhone) talk(ctx context.Context, med *diago.DialogMedia, hang func()) *talk {
	call := &talk{ended: ctx, hang: hang}
	var props diago.MediaProps
	reader, err := med.AudioReader(diago.WithAudioReaderMediaProps(&props))
	if err != nil {
		p.house.t.Error(err)
		return call
	}
	writer, err := med.AudioWriter()
	if err != nil {
		p.house.t.Error(err)
		return call
	}
	encoder, _ := audio.NewPCMEncoder(props.Codec.PayloadType)
	decoder, _ := audio.NewPCMDecoder(props.Codec.PayloadType)
	go func() {
		for i := 0; ctx.Err() == nil; i++ {
			var pcm, payload []byte
			for j := range 160 {
				pcm = appendSample(pcm, int(8000*math.Sin(2*math.Pi*float64(p.hz())*float64(i*160+j)/8000)))
			}
			payload = make([]byte, 160)
			if _, err := encoder.EncoderTo(payload, pcm); err != nil {
				return
			}
			if _, err := writer.Write(payload); err != nil {
				return
			}
		}
	}()
	go func() {
		payload, pcm := make([]byte, media.RTPBufSize), make([]byte, 4096)
		var samples []int16
		for {
			n, err := reader.Read(payload)
			if err != nil {
				return
			}
			if n, err = decoder.DecoderTo(pcm, payload[:n]); err != nil {
				return
			}
			for i := 0; i+1 < n; i += 2 {
				samples = append(samples, int16(uint16(pcm[i])|uint16(pcm[i+1])<<8))
			}
			if len(samples) >= 4000 { // half a second
				ups := int64(0)
				for i := 1; i < len(samples); i++ {
					if samples[i-1] < 0 && samples[i] >= 0 {
						ups++
					}
				}
				call.hz.Store(ups * 2)
				samples = samples[:0]
			}
		}
	}()
	return call
}

func (p *homePhone) hz() int { return 300 + 100*int(p.user[len(p.user)-1]-'0') }

// dial calls a number. code is the last answer.
func (p *homePhone) dial(ctx context.Context, number string) (*talk, int) {
	code := 0
	d, med, err := p.phone.Invite(ctx, sip.Uri{User: number, Host: "127.0.0.1", Port: p.house.port}, diago.InviteOptions{
		Transport: "udp", Username: p.user, Password: p.password,
		OnResponse: func(res *sip.Response) error { code = res.StatusCode; return nil },
	})
	if err != nil {
		return nil, code
	}
	return p.talk(d.Context(), med, func() { _ = d.Hangup(p.house.ctx) }), code
}

func (h *house) eventually(what string, done func() bool) {
	h.t.Helper()
	for limit := time.Now().Add(8 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(limit) {
			h.t.Fatal("waited for", what)
		}
	}
}

// allFree waits until no call between phones is left behind.
func (h *house) allFree() {
	h.t.Helper()
	h.eventually("every phone to be free", func() bool {
		h.calls.between.mu.Lock()
		h.calls.slot.holdMu.Lock()
		defer h.calls.between.mu.Unlock()
		defer h.calls.slot.holdMu.Unlock()
		active := 0
		h.calls.dialogs.active.Range(func(any, any) bool { active++; return true })
		return h.calls.between.calls == 0 && len(h.calls.between.lines) == 0 && h.calls.slot.holds == 0 && active == 0
	})
}

func about(got int64, want int) bool { return math.Abs(float64(got)-float64(want)) <= 12 }

func TestCallsBetweenPhones(t *testing.T) {
	h := newHouse(t) // calls to WhatsApp are off: phones still call each other
	kitchen := h.signIn("6001", media.CodecAudioAlaw)
	office := h.addPhone("202", "Office", media.CodecAudioUlaw) // another codec
	bedroom := h.addPhone("203", "Bedroom", media.CodecAudioAlaw)

	t.Run("one phone calls another", func(t *testing.T) {
		office.answer <- true
		mine, code := bedroom.dial(h.ctx, "202")
		if mine == nil {
			t.Fatal("not connected:", code)
		}
		theirs := <-office.talking
		if shown := *office.shown.Load(); shown != "Bedroom 203" {
			t.Errorf("the phone showed %q", shown)
		}
		h.eventually("both to hear each other", func() bool { return about(mine.hz.Load(), office.hz()) && about(theirs.hz.Load(), bedroom.hz()) })
		if h.calls.slot.busy() {
			t.Error("a call within the house takes the line for WhatsApp calls")
		}
		theirs.hang()
		h.eventually("the other phone to be hung up", func() bool { return mine.ended.Err() != nil })
		h.allFree()
	})
	t.Run("the caller gives up", func(t *testing.T) {
		before := office.rang.Load()
		giving, stop := context.WithCancel(h.ctx)
		go func() {
			h.eventually("it to ring", func() bool { return office.rang.Load() > before })
			stop()
		}()
		if call, _ := kitchen.dial(giving, "202"); call != nil {
			t.Fatal("connected")
		}
		h.allFree()
	})
	t.Run("all phones", func(t *testing.T) {
		before := []int32{kitchen.rang.Load(), office.rang.Load(), bedroom.rang.Load()}
		go func() {
			h.eventually("both to ring", func() bool { return kitchen.rang.Load() > before[0] && bedroom.rang.Load() > before[2] })
			bedroom.answer <- true
		}()
		mine, code := office.dial(h.ctx, "200")
		if mine == nil {
			t.Fatal("not connected:", code)
		}
		if shown := *kitchen.shown.Load(); shown != "All phones: Office 202" {
			t.Errorf("the phone showed %q", shown)
		}
		if office.rang.Load() != before[1] {
			t.Error("the phone rang itself")
		}
		theirs := <-bedroom.talking
		h.eventually("sound", func() bool { return about(mine.hz.Load(), bedroom.hz()) && about(theirs.hz.Load(), office.hz()) })
		// The phone that did not answer is free again, the ones that talk are not.
		kitchen.answer <- true
		second, code := kitchen.dial(h.ctx, "203")
		if second != nil || code != 486 {
			t.Error("a phone that is talking:", code)
		}
		<-kitchen.answer
		mine.hang()
		h.eventually("the other phone to be hung up", func() bool { return theirs.ended.Err() != nil })
		h.allFree()
	})
	t.Run("two pick up at once", func(t *testing.T) {
		for range 5 {
			kitchen.answer <- true
			bedroom.answer <- true
			mine, code := office.dial(h.ctx, "200")
			if mine == nil {
				t.Fatal("not connected:", code)
			}
			h.eventually("one of them only", func() bool {
				open := 0
				for _, p := range []*homePhone{kitchen, bedroom} {
					select {
					case call := <-p.talking:
						if call.ended.Err() == nil {
							p.talking <- call
							open++
						}
					default:
					}
				}
				return open == 1
			})
			mine.hang()
			for _, p := range []*homePhone{kitchen, bedroom} {
				h.eventually("it to end", func() bool {
					select {
					case call := <-p.talking:
						if call.ended.Err() == nil {
							p.talking <- call
							return false
						}
					case <-p.answer: // was stopped before it picked up
					default:
					}
					return true
				})
			}
			h.allFree()
			for _, p := range []*homePhone{kitchen, bedroom} {
				select {
				case <-p.answer:
				default:
				}
			}
		}
	})
	t.Run("refused", func(t *testing.T) {
		office.answer <- false
		if call, code := bedroom.dial(h.ctx, "202"); call != nil || code != 480 {
			t.Error("a busy phone:", code)
		}
		for number, want := range map[string]int{"203": 480, "204": 403, "999": 403, "112": 403, "07700900123": 403} {
			if call, code := bedroom.dial(h.ctx, number); call != nil || code != want {
				t.Errorf("%s: %d, want %d", number, code, want)
			}
		}
		right := bedroom.password
		bedroom.password = "another password, also long enough"
		if call, code := bedroom.dial(h.ctx, "202"); call != nil || code == 480 {
			t.Error("a wrong password got through:", code)
		}
		bedroom.password = right
		// Calls to WhatsApp on: an extension still never goes there.
		h.passwords.mu.Lock()
		h.passwords.values.OutgoingCalls, h.passwords.values.OutgoingRegion = true, "GB"
		h.passwords.unlock()
		if err := h.passwords.removePhone(h.ctx, h.admin, "phone/202"); err != nil {
			t.Fatal(err)
		}
		if call, code := bedroom.dial(h.ctx, "202"); call != nil || code == 0 || code == 480 {
			t.Error("a phone that was removed:", code)
		}
		if call, code := office.dial(h.ctx, "203"); call != nil || code != 403 {
			t.Error("from a phone that was removed:", code)
		}
		h.allFree()
	})
}

func TestTwoPhonesCallEachOther(t *testing.T) {
	a, b, c := &registrar{user: "1"}, &registrar{user: "2"}, &registrar{user: "3"}
	var use phonesInUse
	free, answered, done := use.take(a, []readyPhone{{line: b}, {line: c}})
	if len(free) != 2 {
		t.Fatal(free)
	}
	if free, _, _ := use.take(b, []readyPhone{{line: a}}); free != nil {
		t.Fatal("both rang")
	}
	answered(b)
	other, _, end := use.take(b, []readyPhone{{line: a}, {line: c}}) // b keeps one call waiting and rings the rest
	if len(other) != 1 || other[0].line != c {
		t.Fatal("c must ring:", other)
	}
	done()
	done()
	answered(b)
	if use.lines[c] != 1 || use.lines[b] != 1 || use.lines[a] != 0 || use.calls != 1 {
		t.Fatal(use.lines, use.calls)
	}
	end()
	if len(use.lines) != 0 || use.calls != 0 {
		t.Fatal(use.lines, use.calls)
	}
	for range maxPhoneCalls {
		if free, _, _ := use.take(&registrar{}, []readyPhone{{line: &registrar{}}}); free == nil {
			t.Fatal("refused")
		}
	}
	if free, _, _ := use.take(&registrar{}, []readyPhone{{line: &registrar{}}}); free != nil {
		t.Fatal("too many calls")
	}
}

func TestExtensions(t *testing.T) {
	p, admin := testPasswords(t)
	p.values.SharedSIPDisabled = false
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	add := func(number string) error {
		return p.addPhone(t.Context(), shared, admin, number, "Phone "+number, phoneTestPassword+number)
	}
	for _, number := range []string{"", "1", "1234567", "2a", "999", "112", "101", "911", "000", "15", "18000", "116123", "6001", "200", "1571"} {
		if err := add(number); err == nil {
			t.Errorf("%q was accepted", number)
		}
	}
	for _, number := range []string{"20", "201", "2001", "123456"} {
		if err := add(number); err != nil {
			t.Errorf("%s: %v", number, err)
		}
	}
	if add("201") == nil {
		t.Error("an extension twice")
	}
	if err := p.addPhone(t.Context(), shared, "wrong", "204", "", phoneTestPassword+"204"); err == nil {
		t.Error("without the admin password")
	}
	if err := p.addPhone(t.Context(), shared, admin, "204", "", phoneTestPassword+"201"); err == nil {
		t.Error("with another phone's password")
	}
	// It is all still there after a restart, and none is taken for the login
	// of an account that is not linked any more.
	again, err := loadAdminPasswords(t.Context(), p.db, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := again.pruneOrphanSIP(t.Context(), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	again.initializeRoutes(shared)
	state := again.forCall()
	if lines, all, ok := state.dialled("201", shared, shared); !ok || all || len(lines) != 1 || lines[0].login() != "201" {
		t.Error("201:", lines, all, ok)
	}
	if lines, all, ok := state.dialled("200", state.routes["phone/20"], shared); !ok || !all || len(lines) != 4 {
		t.Error("all phones:", lines, all, ok)
	}
	if lines, _, ok := state.dialled("6001", shared, shared); !ok || len(lines) != 0 {
		t.Error("itself:", lines, ok)
	}
}

// Logins from before phones could call each other keep working, whatever their
// number, and never take a number people dial for help.
func TestOlderLoginNumbers(t *testing.T) {
	logins := func(numbers ...string) callState {
		v := passwordValues{SIPUser: "6001", AccountSIP: map[string]accountSIP{}}
		c := callState{routes: map[string]*registrar{}}
		for _, number := range numbers {
			v.AccountSIP["account"+number] = accountSIP{User: number}
			c.routes["account"+number] = &registrar{user: number}
		}
		c.values = v
		return c
	}
	shared := &registrar{user: "6001"}
	for _, number := range []string{"999", "101", "112", "7", "1234567"} {
		if _, _, ok := logins(number).dialled(number, shared, shared); ok {
			t.Errorf("%s rings a phone", number)
		}
	}
	// A login 200 is that phone; the number for all phones gives way.
	state := logins("200", "20")
	if lines, all, ok := state.dialled("200", shared, shared); !ok || all || len(lines) != 1 || lines[0].login() != "200" {
		t.Error("200:", lines, all, ok)
	}
	if number := state.values.ringAllNumber(); number != "" {
		t.Error("the number for all phones is", number)
	}
	// The voicemail number stays the voicemail number.
	state = logins("1571")
	state.values.Voicemail = voicemailSettings{On: true, Dial: "1571"}
	if _, _, ok := state.dialled("1571", shared, shared); ok {
		t.Error("1571 rings a phone")
	}
}

func TestWhichPhonesRing(t *testing.T) {
	p, admin := testPasswords(t)
	p.values.SharedSIPDisabled = false
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	const john, sarah = "447700900123@s.whatsapp.net", "447700900124@s.whatsapp.net"
	for _, number := range []string{"201", "202"} {
		if err := p.addPhone(t.Context(), shared, admin, number, "", phoneTestPassword+number); err != nil {
			t.Fatal(err)
		}
	}
	own := phoneTestPassword + "6002"
	if err := p.changeAccountSIP(t.Context(), shared, sarah, admin, "6002", own, own, "", false); err != nil {
		t.Fatal(err)
	}
	rings := func(account string) string {
		var users []string
		for _, line := range p.forCall().ringLines(account, shared) {
			users = append(users, line.login())
		}
		return strings.Join(users, " ")
	}
	from := func(line string) (string, bool) {
		state := p.forCall()
		return state.callsFrom(state.line(line, shared), shared, []string{john, sarah})
	}
	set := func(account string, lines ...string) {
		t.Helper()
		if err := p.setRings(t.Context(), account, lines); err != nil {
			t.Fatal(err)
		}
	}
	// As before the update: nothing chosen, nothing changes.
	if rings(john) != "6001" || rings(sarah) != "6002" {
		t.Fatal(rings(john), rings(sarah))
	}
	if account, _ := from("phone/201"); account != "" {
		t.Error("a phone no account rings on can call from", account)
	}
	set(john, "phone/201", "phone/201", sarah, sharedLine)
	set(sarah, sharedLine, "phone/201")
	if rings(john) != "6001 201 6002" || rings(sarah) != "6002 6001 201" {
		t.Fatal(rings(john), "/", rings(sarah))
	}
	if err := p.setRings(t.Context(), john, []string{"phone/999"}); err == nil {
		t.Error("a phone that is not there")
	}
	if account, several := from("phone/201"); account != "" || !several {
		t.Error("it is not known which account:", account)
	}
	if account, _ := from(sarah); account != sarah {
		t.Error("an account's own line calls from that account, not", account)
	}
	if err := p.setCallsFrom(t.Context(), map[string]string{"phone/201": sarah}); err != nil {
		t.Fatal(err)
	}
	if account, _ := from("phone/201"); account != sarah {
		t.Error("chosen, but it calls from", account)
	}
	set(sarah) // the choice only counts while the account rings there
	if account, _ := from("phone/201"); account != john {
		t.Error("only one account left, but it calls from", account)
	}
	set(sarah, "phone/201")
	// A phone that is removed leaves nothing behind for the next with its number.
	if err := p.removePhone(t.Context(), admin, "phone/201"); err != nil {
		t.Fatal(err)
	}
	if err := p.addPhone(t.Context(), shared, admin, "201", "New", phoneTestPassword+"201b"); err != nil {
		t.Fatal(err)
	}
	if rings(john) != "6001 6002" || rings(sarah) != "6002" {
		t.Fatal(rings(john), "/", rings(sarah))
	}
	// Nor does an account's own line.
	if err := p.changeAccountSIP(t.Context(), shared, sarah, admin, "", "", "", "", true); err != nil {
		t.Fatal(err)
	}
	if rings(john) != "6001" || rings(sarah) != "6001" || len(p.forCall().values.CallsFrom) != 0 {
		t.Fatal(rings(john), "/", rings(sarah), p.forCall().values.CallsFrom)
	}
	routes := lineAccounts(p, &whatsappAccounts{entries: []*pairing{{identity: john}}}, shared)
	if len(routes) != 3 || len(routes[shared]) != 1 || len(routes[p.forCall().line("phone/202", shared)]) != 0 {
		t.Error("lights:", routes)
	}
}

func TestSoundPorts(t *testing.T) {
	for _, test := range []struct {
		more     string
		web, sip int
		last     int
	}{{"", 8443, 5060, 17015}, {"1", 8443, 5060, 17127}, {"1", 17016, 5060, 17015}, {"1", 443, 17127, 17015}, {"1", 443, 17128, 17127}} {
		if last, _ := soundPorts(test.more, servicePorts{Web: test.web, SIP: test.sip}); last != test.last {
			t.Errorf("%+v: %d", test, last)
		}
	}
}

// The Dashboard's forms, and that no account number reaches the browser.
func TestPhonesOnTheDashboard(t *testing.T) {
	p, admin := testPasswords(t)
	p.values.SharedSIPDisabled = false
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	const john, sarah = "447700900123@s.whatsapp.net", "447700900124@s.whatsapp.net"
	linked := []voicemailAccount{{ID: "a-1", Name: "John", identity: john}, {ID: "b-1", Name: "Sarah", identity: sarah}}
	own := phoneTestPassword + "6002"
	if err := p.changeAccountSIP(t.Context(), shared, sarah, admin, "6002", own, own, "", false); err != nil {
		t.Fatal(err)
	}
	p.values.Extensions = nil // chosen by hand below
	mux, status, said := http.NewServeMux(), 0, ""
	registerPhones(mux, p, shared, func() []voicemailAccount { return linked },
		func(_ http.ResponseWriter, _ *http.Request, code int, text string, _ bool, _ ...string) {
			status, said = code, text
		})
	post := func(path string, want int, form url.Values) {
		t.Helper()
		r := httptest.NewRequest("POST", path, nil)
		r.PostForm = form
		if mux.ServeHTTP(httptest.NewRecorder(), r); status != want {
			t.Fatalf("%s: %d %s", path, status, said)
		}
	}
	password := phoneTestPassword + "201"
	add := url.Values{"sip-user": {"201"}, "name": {"Kitchen"}, "replacement": {password}, "confirmation": {password}, "current": {admin}}
	post("/phones/add", 200, add)
	post("/phones/add", 400, add) // twice
	post("/phones/add", 400, url.Values{"sip-user": {"202"}, "replacement": {password + "x"}, "confirmation": {password}, "current": {admin}})
	post("/phones/rename", 200, url.Values{"line": {"phone/201"}, "name": {"Office"}})
	post("/phones/rename", 400, url.Values{"line": {"shared"}, "name": {"x"}})
	post("/phones/rings", 200, url.Values{"account": {"a-1"}, "line": {"phone/201", "own-b-1"}})
	post("/phones/rings", 200, url.Values{"account": {"b-1"}, "line": {"phone/201"}})
	post("/phones/rings", 400, url.Values{"account": {"a-2"}, "line": {"phone/201"}})
	post("/phones/all", 200, url.Values{"number": {"20"}})
	post("/phones/all", 400, url.Values{"number": {"999"}})
	post("/phones/calls-from", 200, url.Values{"line": {"phone/201"}, "from-phone/201": {"b-1"}})
	post("/phones/calls-from", 400, url.Values{"line": {"phone/201"}, "from-phone/201": {"gone"}})
	// One row that is out of date changes none.
	post("/phones/calls-from", 400, url.Values{"line": {"phone/201", "shared"}, "from-phone/201": {"a-1"}, "from-shared": {"gone"}})
	post("/phones/calls-from", 400, url.Values{"line": {"phone/201", "phone/999"}, "from-phone/201": {"a-1"}, "from-phone/999": {"a-1"}})

	view := p.phonesView(shared, linked)
	if view.RingAll != "20" || view.Next != "202" || len(view.Lines) != 3 || len(view.From) != 1 || view.From[0].Chosen != "b-1" || view.Lines[0].Label != "Office" {
		t.Fatalf("%+v", view)
	}
	post("/phones/extension", 200, url.Values{"line": {"own-b-1"}, "number": {"205"}})
	post("/phones/extension", 400, url.Values{"line": {"own-b-1"}, "number": {"201"}})
	post("/phones/extension", 400, url.Values{"line": {"gone"}, "number": {"206"}})
	ticked := func(account string) (keys string) {
		for _, line := range p.ringChoices(shared, account, view.Lines) {
			if line.Ticked {
				keys += line.Key + " "
			}
			if line.Own {
				keys += "(own) "
			}
		}
		return keys
	}
	if got := ticked(john); got != "phone/201 shared (own) own-b-1 " {
		t.Error("John:", got)
	}
	if got := ticked(sarah); got != "phone/201 own-b-1 (own) " {
		t.Error("Sarah:", got)
	}
	for key := range p.extensionStates(shared, linked) {
		if strings.Contains(key, "4477") || key == "" {
			t.Error("an account number for the browser:", key)
		}
	}
	if err := p.setSharedLineEnabled(t.Context(), shared, false); err != nil {
		t.Fatal(err)
	}
	if state := p.extensionStates(shared, linked)["shared"]; state != "Disabled" {
		t.Error("a line that is off shows as", state)
	}
	post("/phones/remove", 400, url.Values{"line": {"phone/201"}, "current": {"wrong"}})
	post("/phones/remove", 200, url.Values{"line": {"phone/201"}, "current": {admin}})
	if view := p.phonesView(shared, linked); len(view.Lines) != 1 || len(view.From) != 0 {
		t.Fatalf("after removing it: %+v", view)
	}
}

// Codex, 2026-12-29: a phone is picked up just as its call is cancelled. It is
// told that the call is over, and an update waits until it has been.
func TestAPhonePickedUpTooLateIsHungUp(t *testing.T) {
	socket, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	port := socket.LocalAddr().(*net.UDPAddr).Port
	ringing, bye, finish := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	var acks atomic.Int32
	go func() { // a phone that answers 200 to the INVITE after the CANCEL
		parser, buffer := sip.NewParser(), make([]byte, 65535)
		var invite *sip.Request
		send := func(req *sip.Request, code int, reason string, body []byte, to *net.UDPAddr) {
			res := sip.NewResponseFromRequest(req, code, reason, body)
			if res.To().Params == nil {
				res.To().Params = sip.NewParams()
			}
			res.To().Params.Remove("tag")
			res.To().Params.Add("tag", "late")
			res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{User: "201", Host: "127.0.0.1", Port: port}})
			if body != nil {
				res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			}
			_, _ = socket.WriteToUDP([]byte(res.String()), to)
		}
		for {
			n, from, err := socket.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			message, err := parser.ParseSIP(buffer[:n])
			req, ok := message.(*sip.Request)
			if err != nil || !ok {
				continue
			}
			switch req.Method {
			case sip.INVITE:
				invite = req
				send(req, 180, "Ringing", nil, from)
				select {
				case ringing <- struct{}{}:
				default:
				}
			case sip.CANCEL:
				send(req, 200, "OK", nil, from)
				send(invite, 200, "OK", []byte("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40000 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n"), from)
			case sip.ACK:
				acks.Add(1)
			case sip.BYE:
				select {
				case bye <- struct{}{}:
				default:
				}
				<-finish
				send(req, 200, "OK", nil, from)
			}
		}
	}()
	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	ringmeow := diago.NewDiago(ua, diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw}}),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: udpPort(t), RewriteContact: true}))
	if err := ringmeow.ServeBackground(t.Context(), func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}
	gate, err := newCallGate("")
	if err != nil {
		t.Fatal(err)
	}
	ringer := phoneRinger{phone: ringmeow, dialogs: &sipDialogPeers{}, gate: gate, sound: make(soundShare, 1), note: func(string) {}}
	phones := []readyPhone{{line: &registrar{protocol: "udp"}, target: sip.Uri{User: "201", Host: "127.0.0.1", Port: port}, peer: mustAddr("127.0.0.1")}}
	ctx, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	go func() { <-ringing; giveUp() }()
	gate.hold() // as the call itself does
	if _, ok := ringer.ring(ctx, phones, &sip.FromHeader{Address: sip.Uri{User: "202", Host: "ringmeow.local"}}, false); ok {
		t.Fatal("connected after giving up")
	}
	gate.letGo()
	holds := func() int { gate.holdMu.Lock(); defer gate.holdMu.Unlock(); return gate.holds }
	select {
	case <-bye:
	case <-time.After(10 * time.Second):
		t.Fatal("the phone was not hung up")
	}
	if len(ringer.sound) != 1 {
		t.Error("its ports were given away before it was hung up")
	}
	if acks.Load() == 0 || holds() != 1 {
		t.Errorf("ACKs %d; %d calls keep an update waiting while the phone is hung up", acks.Load(), holds())
	}
	close(finish)
	for limit := time.Now().Add(5 * time.Second); holds() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("updates wait for ever")
		}
	}
}

// CodeRabbit and Codex, 2026-12-29: where there are ports for the sound of eight
// phones, none takes what another needs, and a call that was answered always
// has its own.
func TestThePortsForSoundAreShared(t *testing.T) {
	for _, more := range []string{"", "1"} {
		if last, room := soundPorts(more, servicePorts{}); room.whatsapp+room.between+1 > (last-soundFirst+1)/2 {
			t.Fatal("more than there are ports for:", room)
		}
	}
	h := newHouse(t)
	h.calls.ringer.sound = make(soundShare, 3)
	kitchen := h.signIn("6001", media.CodecAudioAlaw)
	var others []*homePhone
	for _, number := range []string{"201", "202", "203"} {
		others = append(others, h.addPhone(number, "", media.CodecAudioAlaw))
	}
	rang := func() (n int32) {
		for _, p := range others {
			n += p.rang.Load()
		}
		return n
	}
	for range 3 { // at once after the last
		before := rang()
		go func() {
			h.eventually("two to ring, and the third once one of them refuses", func() bool { return rang() == before+2 })
			time.Sleep(100 * time.Millisecond)
			if rang() != before+2 {
				t.Error("more phones ring than there are ports for")
			}
			var first *homePhone
			for _, p := range others {
				if p.now.Load() {
					first = p
					break
				}
			}
			first.answer <- false
			h.eventually("the third", func() bool { return rang() == before+3 })
			for _, p := range others {
				if p != first && p.now.Load() {
					p.answer <- true
					return
				}
			}
		}()
		mine, code := kitchen.dial(h.ctx, "200")
		if mine == nil {
			t.Fatal("not connected:", code)
		}
		h.eventually("sound", func() bool { return mine.hz.Load() > 300 })
		if call, code := others[0].dial(h.ctx, "6001"); call != nil || code != 486 {
			t.Error("a second call has no ports, or a phone in use:", code)
		}
		mine.hang()
		h.eventually("everything given back", func() bool { return len(h.calls.ringer.sound) == 0 })
		h.allFree()
		for _, p := range others {
			for len(p.talking) != 0 {
				<-p.talking
			}
		}
	}
}

// A phone that is slow to stop keeps its ports; the caller has its own.
func TestASlowPhoneKeepsItsPorts(t *testing.T) {
	share := make(soundShare, 2)
	if first, second, third := share.takeNow(), share.takeNow(), share.takeNow(); !first || !second || third {
		t.Fatal("not two")
	}
	ctx, stop := context.WithCancel(t.Context())
	got := make(chan bool, 1)
	go func() { got <- share.take(ctx) }()
	select {
	case <-got:
		t.Fatal("a third")
	case <-time.After(30 * time.Millisecond):
	}
	share.give()
	if !<-got {
		t.Fatal("not taken when one was given back")
	}
	stop()
	if share.take(ctx) {
		t.Fatal("taken for a call that is over")
	}
	var none soundShare
	if !none.takeNow() || !none.take(ctx) {
		t.Fatal("nil has no limit")
	}
	none.give()
}

// CodeRabbit, 2026-12-29: Add a phone lets a new address in through one login.
// The phones that were there already may use it too, without a restart.
func TestAPhoneFollowsTheApprovedAddresses(t *testing.T) {
	shared := &registrar{peer: mustAddr("192.168.50.20"), protocol: "udp"}
	phone := accountSIP{User: "201", Phone: true}.registrar(shared)
	account := accountSIP{User: "6002"}.registrar(shared)
	added := mustAddr("192.168.50.21")
	if !phone.acceptsRegister(mustAddr("192.168.50.20")) || phone.acceptsRegister(added) {
		t.Fatal("before: only the approved address")
	}
	shared.approve(added)
	if !phone.acceptsRegister(added) || account.acceptsRegister(added) {
		t.Fatal("after: the phone, but not an account's own line")
	}
}

// John, 2026-12-29: short extensions for the phones that are there already,
// which keep signing in as they do.
func TestEveryPhoneGetsAShortExtension(t *testing.T) {
	p, admin := testPasswords(t)
	p.values.SharedSIPDisabled = false
	const john, sarah, ben = "447700900123@s.whatsapp.net", "447700900124@s.whatsapp.net", "447700900125@s.whatsapp.net"
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	line := func(account, user string) {
		t.Helper()
		password := phoneTestPassword + user
		if err := p.changeAccountSIP(t.Context(), shared, account, admin, user, password, password, "", false); err != nil {
			t.Fatal(err)
		}
	}
	line(john, "102") // people dial it for help somewhere: not an extension
	line(sarah, "20") // short already
	line(ben, "6003")
	p.values.Extensions = nil // as before the update
	if err := p.startExtensions(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(want map[string]string) {
		t.Helper()
		state := p.forCall()
		for name, number := range want {
			if got := state.extension(name); got != number {
				t.Errorf("%s: %s, want %s", name, got, number)
			}
			if lines, all, ok := state.dialled(number, nil, shared); !ok || all || len(lines) != 1 || lines[0] != state.line(name, shared) {
				t.Errorf("%s does not ring %s", number, name)
			}
		}
	}
	check(map[string]string{sharedLine: "201", john: "202", sarah: "20", ben: "203"})
	state := p.forCall()
	if lines, _, ok := state.dialled("6003", nil, shared); !ok || lines[0].login() != "6003" {
		t.Error("the username cannot be dialled any more")
	}
	if _, _, ok := state.dialled("102", nil, shared); ok {
		t.Error("102 rings a phone")
	}
	// The same after a restart, and a second start changes nothing.
	if err := p.startExtensions(t.Context()); err != nil {
		t.Fatal(err)
	}
	again, err := loadAdminPasswords(t.Context(), p.db, "", "", "", "")
	if err != nil || again.forCall().extension(ben) != "203" {
		t.Fatal("not saved:", err)
	}
	for number, name := range map[string]string{"202": sharedLine, "20": ben, "200": ben, "999": ben, "6001": ben, "1571": ben, "2": ben} {
		if err := p.setExtension(t.Context(), name, number); err == nil {
			t.Errorf("%s was accepted", number)
		}
	}
	if err := p.setExtension(t.Context(), ben, "30"); err != nil {
		t.Fatal(err)
	}
	check(map[string]string{ben: "30"})
	if _, _, ok := p.forCall().dialled("203", nil, shared); ok {
		t.Error("the number it had still rings")
	}
	// A line that goes leaves its number to others.
	if err := p.changeAccountSIP(t.Context(), shared, ben, admin, "", "", "", "", true); err != nil {
		t.Fatal(err)
	}
	if err := p.setExtension(t.Context(), john, "30"); err != nil {
		t.Error("a number that is free again:", err)
	}
}

// Codex and CodeRabbit, 2026-12-29: phones can dial an extension and a username,
// so no line may sign in with the extension of another.
func TestAUsernameIsNotAnotherPhonesExtension(t *testing.T) {
	const john = "447700900123@s.whatsapp.net"
	p, admin := testPasswords(t)
	p.values.SharedSIPDisabled = false
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	if err := p.startExtensions(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*adminPasswords{p, restarted(t, p)} { // the shared line has 201
		password := phoneTestPassword + "dedicated"
		if err := p.changeAccountSIP(t.Context(), shared, john, admin, "201", password, password, "", false); err == nil {
			t.Fatal("an account's own line signs in as 201, the shared line's extension")
		}
	}
	password := phoneTestPassword + "dedicated"
	if err := p.changeAccountSIP(t.Context(), shared, john, admin, "102", password, password, "", false); err != nil {
		t.Fatal("a username that people dial for help still works for signing in:", err)
	}
	if got := p.forCall().extension(john); got != "202" {
		t.Fatal(got)
	}
	replacement := phoneTestPassword + "shared, new"
	for _, p := range []*adminPasswords{p, restarted(t, p)} {
		if err := p.change(admin, replacement, replacement, "202", shared); err == nil {
			t.Fatal("the shared line signs in as 202, the extension of John's line")
		}
	}
	// A line's own extension is no obstacle.
	if err := p.change(admin, replacement, replacement, "201", shared); err != nil {
		t.Fatal(err)
	}
	if lines, _, ok := p.forCall().dialled("201", nil, shared); !ok || lines[0] != shared {
		t.Fatal("201 does not ring the shared line")
	}
}

func restarted(t *testing.T, p *adminPasswords) *adminPasswords {
	t.Helper()
	again, err := loadAdminPasswords(t.Context(), p.db, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return again
}
