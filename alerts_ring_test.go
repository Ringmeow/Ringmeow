package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
)

// TestRingForAlertCallsTheRegisteredPhone rings a real SIP user agent on the
// loopback address, once unanswered and once answered.
func TestRingForAlertCallsTheRegisteredPhone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	peerUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer peerUA.Close()
	bridgePort, peerPort := udpPort(t), udpPort(t)
	for peerPort == bridgePort {
		peerPort = udpPort(t)
	}
	codecs := diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw}})
	transport := func(port int) diago.Transport {
		return diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: port, RewriteContact: true}
	}
	bridgePhone := diago.NewDiago(ua, codecs, diago.WithTransport(transport(bridgePort)))
	if err := bridgePhone.ServeBackground(ctx, func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}
	type ringing struct {
		display, user string
		ended         time.Duration
	}
	calls := make(chan ringing, 2)
	answer := make(chan bool, 2)
	peerPhone := diago.NewDiago(peerUA, codecs, diago.WithTransport(transport(peerPort)))
	if err := peerPhone.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		from := d.InviteRequest.From()
		started := time.Now()
		if err := d.Ringing(); err != nil {
			t.Error(err)
			return
		}
		if <-answer {
			if _, err := d.Answer(diago.AnswerOptions{}); err != nil {
				t.Error(err)
				return
			}
		}
		<-d.Context().Done()
		calls <- ringing{from.DisplayName, from.Address.User, time.Since(started)}
	}); err != nil {
		t.Fatal(err)
	}
	peer := netip.MustParseAddr("127.0.0.1")
	registered := func(peer netip.Addr, port int) *registrar {
		return &registrar{peer: peer, user: "6001", protocol: "udp", address: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), bindingExpiry: time.Now().Add(time.Hour)}
	}
	route := registered(peer, peerPort)
	dialogs := &sipDialogPeers{registrar: route}

	// Unanswered: the phone rings until the alert gives up.
	answer <- false
	// The chosen ring length ends the call.
	if err := ringForAlert(ctx, bridgePhone, dialogs, route, 2*time.Second, alertCallerName); err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-calls:
		if call.display != alertCallerName || call.user != "whatssip" {
			t.Fatalf("wrong caller shown: %+v", call)
		}
		if call.ended < 1500*time.Millisecond || call.ended > 6*time.Second {
			t.Fatalf("a 2-second alert rang for %v", call.ended)
		}
	case <-ctx.Done():
		t.Fatal("the phone did not ring")
	}

	// Answered: RingMeow hangs up by itself after about two seconds.
	answer <- true
	if err := ringForAlert(ctx, bridgePhone, dialogs, route, 30*time.Second, alertCallerName); err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-calls:
		if call.ended < time.Second || call.ended > 8*time.Second {
			t.Fatalf("answered alert call lasted %v", call.ended)
		}
	case <-ctx.Done():
		t.Fatal("the answered alert call was not hung up")
	}
	if n := countActive(dialogs); n != 0 {
		t.Fatalf("%d alert dialogs left open", n)
	}

	// A phone that answers but names another media address (here a
	// documentation-only IP): the answer is refused before any RTP session,
	// and the call is ended at once with ACK and BYE.
	roguePort := udpPort(t)
	for roguePort == bridgePort || roguePort == peerPort {
		roguePort = udpPort(t)
	}
	rogueUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer rogueUA.Close()
	rogueTransport := transport(roguePort)
	rogueTransport.MediaExternalIP = net.ParseIP("192.0.2.10")
	rogueCalls := make(chan time.Duration, 1)
	rogue := diago.NewDiago(rogueUA, codecs, diago.WithTransport(rogueTransport))
	if err := rogue.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		started := time.Now()
		// However the fake phone sees the end (BYE, or diago's own "no ACK"
		// when ACK and BYE arrive together), report how long the call lasted.
		defer func() { rogueCalls <- time.Since(started) }()
		if d.Ringing() != nil {
			return
		}
		if _, err := d.Answer(diago.AnswerOptions{}); err != nil {
			return
		}
		<-d.Context().Done()
	}); err != nil {
		t.Fatal(err)
	}
	if err := ringForAlert(ctx, bridgePhone, dialogs, registered(peer, roguePort), 30*time.Second, alertCallerName); !errors.Is(err, errUnexpectedMedia) {
		t.Fatalf("foreign media answer: %v", err)
	}
	select {
	case ended := <-rogueCalls:
		if ended > 1500*time.Millisecond {
			t.Fatalf("call with unexpected media stayed up for %v", ended)
		}
	case <-ctx.Done():
		t.Fatal("the call with unexpected media was not ended")
	}
	if n := countActive(dialogs); n != 0 {
		t.Fatalf("%d alert dialogs left open", n)
	}

	// Nothing answers at all: that is an error, not a phone that rang.
	silent := registered(peer, udpPort(t))
	quick, stopQuick := context.WithTimeout(t.Context(), 2*time.Second)
	defer stopQuick()
	if err := ringForAlert(quick, bridgePhone, dialogs, silent, 30*time.Second, alertCallerName); err == nil {
		t.Fatal("a phone that never responded counted as rung")
	}
}

func TestAlertCallerNameFitsPhoneDisplays(t *testing.T) {
	if n := len([]rune(alertCallerName)); n > 20 {
		t.Fatalf("alert caller name %q is %d characters; many phones show only 20", alertCallerName, n)
	}
}

func countActive(d *sipDialogPeers) int {
	n := 0
	d.active.Range(func(any, any) bool { n++; return true })
	return n
}
