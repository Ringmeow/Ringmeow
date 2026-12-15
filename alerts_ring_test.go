package main

import (
	"context"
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
	route := &registrar{peer: peer, user: "6001", protocol: "udp", address: netip.AddrPortFrom(peer, uint16(peerPort)), bindingExpiry: time.Now().Add(time.Hour)}
	dialogs := &sipDialogPeers{registrar: route}

	// Unanswered: the phone rings until the alert gives up.
	answer <- false
	short, stop := context.WithTimeout(ctx, 3*time.Second)
	if err := ringForAlert(short, bridgePhone, dialogs, route); err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case call := <-calls:
		if call.display != "WhatsApp disconnected" || call.user != "whatssip" {
			t.Fatalf("wrong caller shown: %+v", call)
		}
	case <-ctx.Done():
		t.Fatal("the phone did not ring")
	}

	// Answered: WhatsSIP hangs up by itself after about two seconds.
	answer <- true
	if err := ringForAlert(ctx, bridgePhone, dialogs, route); err != nil {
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
}

func countActive(d *sipDialogPeers) int {
	n := 0
	d.active.Range(func(any, any) bool { n++; return true })
	return n
}
