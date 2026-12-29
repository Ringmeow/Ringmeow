package main

import (
	"context"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/sipgo/sip"
)

// Calls from one home phone to another, by extension. They never go to
// WhatsApp, are not in Recent calls, and do not take the WhatsApp call slot:
// a WhatsApp call still rings the other phones meanwhile.

const (
	maxPhoneCalls = 4
	phoneRingFor  = 35 * time.Second
)

// phoneCall is a call to other home phones that may go ahead.
type phoneCall struct {
	phones   []readyPhone
	from     *sip.FromHeader // what the ringing phones show
	answered func(*registrar)
	ringing  bool // the first phone's share of the ports is in use
}

// phonesInUse are the phones that calls between phones ring or connect, so that
// two phones that call each other at the same moment do not both ring. A call
// from WhatsApp does not look here: the phone itself says that it is in use, or
// offers the call next to the other one, and no caller is turned away because
// of a talk within the house.
type phonesInUse struct {
	mu    sync.Mutex
	calls int
	lines map[*registrar]int
}

// take reserves the caller and every phone that is free, all at once. free is
// empty when none is, or when there are too many calls. answered releases the
// other phones once one has answered, and done all of them.
func (p *phonesInUse) take(caller *registrar, phones []readyPhone) (free []readyPhone, answered func(*registrar), done func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls >= maxPhoneCalls {
		return nil, nil, nil
	}
	for _, phone := range phones {
		if p.lines[phone.line] == 0 {
			free = append(free, phone)
		}
	}
	if len(free) == 0 {
		return nil, nil, nil
	}
	if p.lines == nil {
		p.lines = make(map[*registrar]int)
	}
	held := map[*registrar]bool{caller: true}
	p.calls++
	p.lines[caller]++
	for _, phone := range free {
		held[phone.line] = true
		p.lines[phone.line]++
	}
	release := func(keep func(*registrar) bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for line := range held {
			if keep(line) {
				continue
			}
			delete(held, line)
			if p.lines[line]--; p.lines[line] == 0 {
				delete(p.lines, line)
			}
		}
	}
	return free, func(winner *registrar) {
			release(func(line *registrar) bool { return line == caller || line == winner })
		}, sync.OnceFunc(func() {
			release(func(*registrar) bool { return false })
			p.mu.Lock()
			p.calls--
			p.mu.Unlock()
		})
}

// invitePhones lets a signed-in phone call the lines it dialled.
func (o *outgoingCalls) invitePhones(next func(), req *sip.Request, respond func(int, string), peer netip.Addr, state callState, route *registrar, lines []*registrar, all bool) {
	offer, valid := normalizeSIPAudioSDP(req.Body(), peer, o.shared.protocol == "tls")
	if !valid {
		respond(488, "Not Acceptable Here")
		return
	}
	phones := readyPhones(lines)
	if len(phones) == 0 {
		respond(480, "Phone not signed in")
		return
	}
	phones, answered, done := o.between.take(route, phones)
	if len(phones) == 0 {
		respond(486, "Busy Here")
		return
	}
	defer done()
	// Ports for the caller, which are then there when a phone answers, and for
	// one phone at least.
	if !o.ringer.sound.takeNow() {
		respond(486, "Busy Here")
		return
	}
	defer o.ringer.sound.give()
	if !o.ringer.sound.takeNow() {
		respond(486, "Busy Here")
		return
	}
	call := &phoneCall{phones: phones, answered: answered}
	defer func() {
		if !call.ringing {
			o.ringer.sound.give()
		}
	}()
	if !o.slot.hold() { // an update is being installed
		respond(503, "Service Unavailable")
		return
	}
	defer o.slot.letGo()
	id := req.CallID().Value()
	if _, loaded := o.dialogs.active.LoadOrStore(id, peer); loaded {
		respond(482, "Call already exists")
		return
	}
	defer o.dialogs.active.CompareAndDelete(id, peer)
	name := state.lineLabel(state.lineName(route, o.shared), peer)
	if all {
		name = strings.TrimSpace("All phones: " + name)
	}
	from := &sip.FromHeader{DisplayName: name, Address: sip.Uri{User: state.extension(state.lineName(route, o.shared)), Host: "ringmeow.local"}}
	call.from = from
	o.authorized.Store(id, outgoingTarget{peer: peer, phones: call})
	defer o.authorized.Delete(id)
	req.SetBody(offer)
	next()
}

// connectPhones rings the phones and connects the first that answers.
func (o *outgoingCalls) connectPhones(d *diago.DialogServerSession, target outgoingTarget) {
	ctx, cancel := context.WithCancel(d.Context())
	defer cancel()
	if ctx.Err() != nil || d.Trying() != nil || d.Ringing() != nil {
		return
	}
	ring, stopRing := context.WithTimeout(ctx, phoneRingFor)
	defer stopRing()
	target.phones.ringing = true
	phone, ok := o.ringer.ring(ring, target.phones.phones, target.phones.from, true)
	if !ok {
		if ctx.Err() == nil {
			_ = d.Respond(480, "Phone not answered", nil)
		}
		return
	}
	defer phone.end()
	target.phones.answered(phone.line)
	med, err := d.Answer(diago.AnswerOptions{})
	if err != nil {
		if d.Context().Err() == nil && d.InviteResponse == nil {
			_ = d.Respond(488, "Could not negotiate audio", nil)
		}
		return
	}
	defer func() {
		bye, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = d.Hangup(bye)
	}()
	remote, valid := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	if !valid || remote.Unmap() != target.peer {
		return
	}
	stop := context.AfterFunc(phone.dialog.Context(), cancel)
	defer stop()
	connectAudio(ctx, cancel, med, phone.med)
}

type phoneSound [sipSamples * 2]byte // 20 ms

// connectAudio passes the sound between two phones until ctx is over or either
// stops. The phones can use different codecs.
func connectAudio(ctx context.Context, cancel func(), one, two *diago.DialogMedia) {
	toOne, toTwo := make(chan phoneSound, 6), make(chan phoneSound, 6)
	for _, side := range []struct {
		med *diago.DialogMedia
		out chan<- phoneSound
		in  <-chan phoneSound
	}{{one, toTwo, toOne}, {two, toOne, toTwo}} {
		if err := phoneAudio(ctx, cancel, side.med, side.out, side.in); err != nil {
			log.Printf("Call between phones: no sound: %v", err)
			return
		}
	}
	<-ctx.Done()
}

// phoneAudio starts passing on what a phone hears and says. Neither direction
// waits for the other phone: too much sound is dropped, and silence is sent
// when there is none.
func phoneAudio(ctx context.Context, cancel func(), med *diago.DialogMedia, out chan<- phoneSound, in <-chan phoneSound) error {
	var props diago.MediaProps
	reader, err := med.AudioReader(diago.WithAudioReaderMediaProps(&props))
	if err != nil {
		return err
	}
	writer, err := med.AudioWriter()
	if err != nil {
		return err
	}
	encoder, err := audio.NewPCMEncoder(props.Codec.PayloadType)
	if err != nil {
		return err
	}
	decoder, err := audio.NewPCMDecoder(props.Codec.PayloadType)
	if err != nil {
		return err
	}
	peer, _ := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	go func() {
		defer cancel()
		var payload [2048]byte
		var pcm [4096]byte
		var frame phoneSound
		filled := 0
		for ctx.Err() == nil {
			n, err := reader.Read(payload[:])
			if err != nil {
				return
			}
			source, ok := med.MediaSession().ReadRTPFromAddr.(*net.UDPAddr)
			if !ok || source.AddrPort().Addr().Unmap() != peer.Unmap() || med.RTPPacketReader.PacketHeader.PayloadType != props.Codec.PayloadType {
				continue // not from this phone, or a key press
			}
			if n, err = decoder.DecoderTo(pcm[:], payload[:n]); err != nil {
				return
			}
			for sound := pcm[:n]; len(sound) != 0; {
				copied := copy(frame[filled:], sound)
				sound = sound[copied:]
				if filled += copied; filled == len(frame) {
					select {
					case out <- frame:
					default:
					}
					filled = 0
				}
			}
		}
	}()
	go func() {
		defer cancel()
		var payload [sipSamples]byte
		for ctx.Err() == nil {
			var frame phoneSound
			select {
			case frame = <-in:
			default:
			}
			n, err := encoder.EncoderTo(payload[:], frame[:])
			if err != nil {
				return
			}
			if _, err = writer.Write(payload[:n]); err != nil { // paced: one frame each 20 ms
				return
			}
		}
	}()
	return nil
}
