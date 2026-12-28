package main

import (
	"bytes"
	"context"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/purpshell/meowcaller"
)

func mustAddr(s string) netip.Addr         { return netip.MustParseAddr(s) }
func mustAddrPort(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

// A real SIP phone on this computer signs in, dials 1571, hears Ringmeow,
// presses keys and is told about its light.
func TestDiallingTheVoicemailNumber(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	const local, password = "127.0.0.1", "test-only sufficiently long password"
	const account = "447700900123@s.whatsapp.net"
	serverUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer serverUA.Close()
	phoneUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer phoneUA.Close()
	port, phonePort := udpPort(t), udpPort(t)
	for phonePort == port {
		phonePort = udpPort(t)
	}

	box := voicemailTestBox(t)
	for _, id := range []string{"one", "two"} {
		if err := box.store(ctx, voicemailMessage{ID: id, Account: account, Number: "+447700900111", At: time.Now(), Seconds: 1}, make([]byte, 16000), false); err != nil {
			t.Fatal(err)
		}
	}
	line := &registrar{peer: mustAddr(local), user: "6001", password: password, protocol: "udp"}
	settings, _ := testPasswords(t) // calls to WhatsApp are off; the messages must work
	settings.values.OutgoingCalls = false
	settings.initializeRoutes(line)
	accounts := &whatsappAccounts{entries: []*pairing{{identity: account}, {}}}
	dialogs := &sipDialogPeers{registrar: line}
	o := &outgoingCalls{passwords: settings, accounts: accounts, shared: line, dialogs: dialogs, voicemail: box}
	dialogs.outgoing = o

	server, err := sipgo.NewServer(serverUA)
	if err != nil {
		t.Fatal(err)
	}
	server.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) { settings.register(line, req, tx) })
	ringmeow := diago.NewDiago(serverUA, diago.WithServer(server), diago.WithServerRequestMiddleware(dialogs.middleware),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw}}),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: local, BindPort: port, RewriteContact: true}))
	if err := ringmeow.ServeBackground(ctx, o.serve); err != nil {
		t.Fatal(err)
	}
	lights := make(chan string, 8)
	phone := diago.NewDiago(phoneUA, diago.WithServerRequestMiddleware(func(next sipgo.RequestHandler) sipgo.RequestHandler {
		return func(req *sip.Request, tx sip.ServerTransaction) {
			if event := req.GetHeader("Event"); req.Method == sip.NOTIFY && event != nil && event.Value() == "message-summary" {
				lights <- string(req.Body())
				_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
				return
			}
			next(req, tx)
		}
	}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecTelephoneEvent8000}}),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: local, BindPort: phonePort}))
	if err := phone.ServeBackground(ctx, func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}

	dial := func(number string, auth string) (*diago.DialogClientSession, *diago.DialogMedia, int, error) {
		code := 0
		d, med, err := phone.Invite(ctx, sip.Uri{User: number, Host: local, Port: port}, diago.InviteOptions{
			Transport: "udp", Username: "6001", Password: auth,
			OnResponse: func(res *sip.Response) error { code = res.StatusCode; return nil },
		})
		return d, med, code, err
	}
	// Not signed in: nothing is played to it.
	if _, _, code, err := dial("1571", password); err == nil || code != 403 {
		t.Fatal("a phone that is not signed in got through:", code, err)
	}
	client, err := sipgo.NewClient(phoneUA, sipgo.WithClientHostname(local), sipgo.WithClientPort(phonePort))
	if err != nil {
		t.Fatal(err)
	}
	register := sip.NewRequest(sip.REGISTER, sip.Uri{Host: local, Port: port})
	contact := sip.Uri{User: "6001", Host: local, Port: phonePort}
	register.AppendHeader(&sip.ToHeader{Address: contact})
	register.AppendHeader(&sip.ContactHeader{Address: contact})
	res, err := client.Do(ctx, register)
	if err == nil && res.StatusCode == 401 {
		res, err = client.DoDigestAuth(ctx, register, res, sipgo.DigestAuth{Username: "6001", Password: password})
	}
	if err != nil || res.StatusCode != 200 {
		t.Fatal("signing the phone in:", res, err)
	}

	// Its light.
	send, err := lightSender(serverUA, "udp", mustAddr(local), port, func() string { return "1571" })
	if err != nil {
		t.Fatal(err)
	}
	light := &messageLights{box: box, notify: send, routes: func() map[*registrar][]string { return lineAccounts(settings, accounts, line) }}
	expectLight := func(want string) {
		t.Helper()
		light.check(ctx, time.Now())
		select {
		case got := <-lights:
			if !strings.HasPrefix(got, "Messages-Waiting: "+want) || !strings.Contains(got, "Message-Account: sip:1571@") {
				t.Fatalf("%q, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the phone was not told about its light")
		}
	}
	expectLight("yes\r\n")

	for number, want := range map[string]int{"1572": 403, "999": 403} {
		if _, _, code, err := dial(number, password); err == nil || code != want {
			t.Errorf("%s: %d %v", number, code, err)
		}
	}
	if _, _, code, err := dial("1571", "a wrong password, long enough"); err == nil {
		t.Fatal("a wrong password got through:", code)
	}

	pressINFO := func(d *diago.DialogClientSession, key string, keep func(*sip.Request)) int {
		info := sip.NewRequest(sip.INFO, d.RemoteContact().Address)
		info.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf-relay"))
		info.SetBody([]byte("Signal=" + key + "\r\nDuration=160\r\nSignal=" + key + "\r\n")) // one key, however often it is said
		res, err := d.Do(ctx, info)
		if err != nil {
			t.Fatal(err)
		}
		if keep != nil {
			keep(info)
		}
		return res.StatusCode
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for !done() {
			select {
			case <-ctx.Done():
				t.Fatal("waited for", what)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	listen := func(press func(*diago.DialogMedia, *diago.DialogClientSession)) {
		t.Helper()
		waitFor("the call before to end", func() bool { return !o.playing.Load() })
		d, med, code, err := dial("1571", password)
		if err != nil {
			t.Fatal("dialling 1571:", code, err)
		}
		defer d.Close()
		reader, err := med.AudioReader()
		if err != nil {
			t.Fatal(err)
		}
		heard := make(chan int, 1)
		go func() {
			loud, buffer := 0, make([]byte, media.RTPBufSize)
			for {
				n, err := reader.Read(buffer)
				if err != nil {
					heard <- loud
					return
				}
				if n != 0 && !bytes.Equal(buffer[:n], bytes.Repeat(buffer[:1], n)) {
					loud++
				}
			}
		}()
		press(med, d)
		select {
		case <-d.Context().Done(): // Ringmeow said goodbye and hung up
		case <-ctx.Done():
			t.Fatal("the call did not end")
		}
		if loud := <-heard; loud < 50 {
			t.Fatal("hardly anything was heard:", loud)
		}
	}
	count := func() int {
		messages, err := box.list(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(messages)
	}

	listen(func(med *diago.DialogMedia, d *diago.DialogClientSession) {
		keys, err := med.AudioWriterDTMF()
		if err != nil {
			t.Fatal(err)
		}
		// Another phone meanwhile: one listens at a time.
		if _, _, code, err := dial("1571", password); err == nil || code != 486 {
			t.Errorf("a second listener: %d %v", code, err)
		}
		fresh := func(want int) func() bool {
			return func() bool { n, _, err := box.unheard(ctx, false); return err == nil && n == want }
		}
		waitFor("the first message to play", fresh(1))
		for range 2 { // to delete, and to confirm it
			if err := keys.WriteDTMF('3'); err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
		}
		waitFor("the first message to go", func() bool { return count() == 1 })
		// The same key as a request too, as some phones send both: one press.
		if code := pressINFO(d, "3", nil); code != 200 {
			t.Fatal("INFO while keys come in the sound:", code)
		}
		waitFor("the second message to play", fresh(0))
		if err := keys.WriteDTMF('*'); err != nil {
			t.Fatal(err)
		}
	})
	if count() != 1 {
		t.Fatal("one message must be left:", count())
	}
	// Another phone, or the same one later: keys as SIP INFO only.
	if err := box.store(ctx, voicemailMessage{ID: "three", Account: account, Number: "+447700900111", At: time.Now(), Seconds: 1}, make([]byte, 16000), false); err != nil {
		t.Fatal(err)
	}
	if err := box.remove(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	listen(func(_ *diago.DialogMedia, d *diago.DialogClientSession) {
		waitFor("the message to play", func() bool { n, _, err := box.unheard(ctx, false); return err == nil && n == 0 })
		var first *sip.Request
		if code := pressINFO(d, "3", func(req *sip.Request) { first = req }); code != 200 {
			t.Fatal("a key as SIP INFO:", code)
		}
		// None of these is a second press.
		again := first.Clone()
		again.RemoveHeader("Via")
		if res, err := client.Do(ctx, again); err != nil || res.StatusCode != 481 {
			t.Error("the same request once more:", res, err)
		}
		for _, name := range []string{"From", "To"} {
			forged := first.Clone()
			forged.RemoveHeader("Via")
			forged.CSeq().SeqNo += 10
			tags := forged.From().Params
			if name == "To" {
				tags = forged.To().Params
			}
			tags.Remove("tag")
			tags.Add("tag", "another-call")
			if res, err := client.Do(ctx, forged); err != nil || res.StatusCode != 481 {
				t.Error("a request with another", name, "tag:", res, err)
			}
		}
		time.Sleep(500 * time.Millisecond)
		if count() != 1 {
			t.Fatal("one press deleted the message")
		}
		if code := pressINFO(d, "3", nil); code != 200 {
			t.Fatal("the second press:", code)
		}
		waitFor("the message to go", func() bool { return count() == 0 })
	})
	expectLight("no\r\n")
	waitFor("the line to be free", func() bool { return !o.playing.Load() && o.slotFree() })
	listen(func(*diago.DialogMedia, *diago.DialogClientSession) {}) // "You have no messages. Goodbye."

	// A PIN with #, each press starting at 0 as on a Yealink.
	pin, err := newPhonePIN("2580")
	if err != nil {
		t.Fatal(err)
	}
	box.settings.Store(&voicemailSettings{On: true, PINs: map[string]phonePIN{account: pin}})
	if err := box.store(ctx, voicemailMessage{ID: "four", Account: account, Number: "+447700900111", At: time.Now(), Seconds: 1}, make([]byte, 16000), false); err != nil {
		t.Fatal(err)
	}
	listen(func(med *diago.DialogMedia, _ *diago.DialogClientSession) {
		press := func(key byte) {
			for i, packet := range [][]byte{{key, 10, 0, 0}, {key, 10, 0, 160}, {key, 0x8a, 1, 64}, {key, 0x8a, 1, 64}} {
				step := uint32(0)
				if i == 3 {
					step = 1600 // the next press
				}
				if _, err := med.RTPPacketWriter.WriteSamples(packet, step, i == 0, 101); err != nil {
					t.Error(err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(150 * time.Millisecond)
		}
		time.Sleep(time.Second)
		for _, key := range []byte{2, 5, 8, 0, 11} {
			press(key)
		}
		waitFor("the PIN to open the messages", func() bool { n, _, err := box.unheard(ctx, false); return err == nil && n == 0 })
		press(10)
	})

	// Its own greeting, spoken into the phone.
	box.settings.Store(&voicemailSettings{On: true})
	listen(func(med *diago.DialogMedia, _ *diago.DialogClientSession) {
		keys, err := med.AudioWriterDTMF()
		if err != nil {
			t.Fatal(err)
		}
		press := func(key rune) {
			t.Helper()
			if err := keys.WriteDTMF(key); err != nil {
				t.Fatal(err)
			}
			time.Sleep(400 * time.Millisecond)
		}
		time.Sleep(time.Second)
		for _, key := range "4120" { // the 0 cuts the instructions short
			press(key)
		}
		var alaw [160]byte
		sound, err := med.AudioWriter()
		if err != nil {
			t.Fatal(err)
		}
		for i := range 125 { // 2.5 s at 400 Hz
			var pcm []byte
			for j := range 160 {
				pcm = appendSample(pcm, int(8000*math.Sin(2*math.Pi*400*float64(i*160+j)/voicemailRate)))
			}
			if _, err := audio.EncodeAlawTo(alaw[:], pcm); err != nil {
				t.Fatal(err)
			}
			if _, err := sound.Write(alaw[:]); err != nil {
				t.Fatal(err)
			}
		}
		press('#')
		press('1')
		waitFor("the greeting to be saved", func() bool { return len(box.greeting(account)) != len(box.readyMade) })
		for range 3 { // back, back and goodbye
			press('*')
		}
	})
	own := box.greeting(account)
	own = own[:max(0, len(own)-len(withBeep(nil)))]
	crossings := 0
	for i := 1; i < len(own); i++ {
		if own[i-1] < 0 && own[i] >= 0 {
			crossings++
		}
	}
	seconds := float64(len(own)) / meowcaller.SampleRate
	if seconds < 1.5 || seconds > 3 || float64(crossings) < 300*seconds || float64(crossings) > 420*seconds {
		t.Errorf("the greeting is %.1f s with %d waves, not 400 a second", seconds, crossings)
	}
}

func (o *outgoingCalls) slotFree() bool { return o.slot == nil || !o.slot.busy() }
