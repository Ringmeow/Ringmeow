package main

import (
	"context"
	"crypto/rand"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo/sip"
)

// readyPhone is a phone that is signed in, with the address it signed in from:
// this call's device, even if the line learns a new address meanwhile.
type readyPhone struct {
	line   *registrar
	target sip.Uri
	peer   netip.Addr
}

func readyPhones(lines []*registrar) (phones []readyPhone) {
	for _, line := range lines {
		target, ok := line.target()
		peer, err := netip.ParseAddr(target.Host)
		if ok && err == nil && peer.IsValid() {
			phones = append(phones, readyPhone{line: line, target: target, peer: peer})
		}
	}
	return phones
}

// phoneRinger rings home phones, for calls from WhatsApp and between phones.
type phoneRinger struct {
	phone   *diago.Diago
	dialogs *sipDialogPeers
	sound   soundShare // one for each phone, from ringing until it is hung up
	gate    *callGate  // keeps updates waiting; nil in tests
	note    func(string)
}

// answeredPhone is the phone that answered. end hangs it up.
type answeredPhone struct {
	readyPhone
	dialog *diago.DialogClientSession
	med    *diago.DialogMedia
	end    func()
}

// ring rings every phone at once and returns the first that answers; the others
// stop ringing. ok is false when none did: all refused, or ctx is over. It does
// not wait for phones that say nothing or are slow to stop.
//
// With more phones than there are ports for sound, the others ring as soon as
// one is free again. taken says that the first phone's is taken already.
func (r phoneRinger) ring(ctx context.Context, phones []readyPhone, from *sip.FromHeader, taken bool) (answeredPhone, bool) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	answers := make(chan *answeredPhone, len(phones))
	for i, phone := range phones {
		go func() {
			if !(taken && i == 0) && !r.sound.take(ctx) {
				answers <- nil
				return
			}
			answers <- r.ringOne(ctx, phone, from)
		}()
	}
	// One may be picked up at the moment another is, or the caller hangs up.
	// An update waits for that too: the call itself, which holds it off until
	// now, can be over sooner.
	hangUpRest := func(left int) {
		held := left != 0 && r.gate != nil && r.gate.hold()
		go func() {
			for range left {
				if late := <-answers; late != nil {
					late.end()
				}
			}
			if held {
				r.gate.letGo()
			}
		}()
	}
	for left := len(phones); left > 0; left-- {
		select {
		case phone := <-answers:
			if phone != nil {
				stop()
				hangUpRest(left - 1)
				return *phone, true
			}
		case <-ctx.Done():
			hangUpRest(left)
			return answeredPhone{}, false
		}
	}
	return answeredPhone{}, false
}

// ringOne rings one phone, and returns nil unless it answered with sound that
// goes to and comes from that phone alone. It gives back the phone's share of
// the ports once they are closed.
func (r phoneRinger) ringOne(ctx context.Context, phone readyPhone, from *sip.FromHeader) *answeredPhone {
	secure := phone.line.protocol == "tls"
	callID := sip.CallIDHeader(rand.Text() + "@ringmeow.local")
	over := r.sound.give
	if r.dialogs != nil {
		r.dialogs.active.Store(callID.Value(), phone.peer)
		over = func() { r.dialogs.active.Delete(callID.Value()); r.sound.give() }
	}
	header := sip.HeaderClone(from) // each call puts its own tag in it
	dialog, err := r.phone.NewDialog(phone.target, diago.NewDialogOptions{Transport: phone.line.protocol})
	if err != nil {
		over()
		return nil
	}
	med, err := dialog.Invite(ctx, diago.InviteClientOptions{
		Headers: []sip.Header{header, &callID},
		OnResponse: func(response *sip.Response) error {
			r.note("SIP device SIP response " + strconv.Itoa(response.StatusCode))
			if body, safe := guardSDPResponse(response.StatusCode, response.Body()); !safe {
				response.SetBody(body)
				return nil
			}
			// Normalize the final SDP before diago initializes RTP from it.
			// The registered peer remains the only permitted media destination.
			if response.IsSuccess() {
				if body, valid := normalizeSIPAudioSDP(response.Body(), phone.peer, secure); valid {
					response.SetBody(body)
				}
			}
			return nil
		},
	})
	if err == nil {
		err = dialog.Ack(ctx)
	}
	if err != nil {
		hangUpLate(dialog)
		_ = dialog.Close()
		over()
		return nil
	}
	answered := &answeredPhone{readyPhone: phone, dialog: dialog, med: med, end: sync.OnceFunc(func() {
		bye, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = dialog.Hangup(bye)
		_ = dialog.Close()
		over()
	})}
	remote, ok := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	if !ok || remote.Unmap() != phone.peer || !validAnswer(dialog.InviteResponse.Body(), phone.peer, secure) {
		answered.end()
		return nil
	}
	return answered
}

// hangUpLate ends a call that was picked up just as it was cancelled: the phone
// takes it as connected until it hears otherwise.
func hangUpLate(dialog *diago.DialogClientSession) {
	response := dialog.InviteResponse
	if response == nil || !response.IsSuccess() {
		return
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if dialog.LoadState() < sip.DialogStateEstablished {
		if id, err := sip.DialogIDFromResponse(response); err == nil {
			dialog.ID = id
		}
	}
	if dialog.LoadState() < sip.DialogStateConfirmed {
		if err := dialog.Ack(ctx); err != nil {
			return
		}
	}
	_ = dialog.Hangup(ctx)
}
