package main

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	"github.com/purpshell/meowcaller"
)

func TestOutgoingSIPCredentialsAndNonce(t *testing.T) {
	peer := netip.MustParseAddr("192.168.0.254")
	other := netip.MustParseAddr("192.168.0.253")
	var values passwordValues
	values.setSIP("6001", "fixture-only SIP secret")
	route := &registrar{peer: peer, user: values.SIPUser, sip256: values.SIP256,
		bindingExpiry: time.Now().Add(time.Minute)}
	o := &outgoingCalls{}
	uri := "sip:+442012345678@192.168.0.101"
	nonce, ok := o.challenge(peer, "invite-test", uri)
	if !ok {
		t.Fatal("could not create an INVITE challenge")
	}
	challenge := digest.Challenge{Realm: sipRealm, Algorithm: "SHA-256", QOP: []string{"auth"}, Nonce: nonce}
	credentials, err := digest.Digest(&challenge, digest.Options{Method: "INVITE", URI: uri,
		Username: route.user, Password: "fixture-only SIP secret", Count: 1, Cnonce: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if !route.authenticatedInvite(peer, "SHA-256", uri, credentials) {
		t.Fatal("registered SIP peer with correct credentials was rejected")
	}
	if route.authenticatedInvite(other, "SHA-256", uri, credentials) ||
		route.authenticatedInvite(peer, "SHA-256", uri+"9", credentials) {
		t.Fatal("unauthorized SIP address or destination accepted")
	}
	if o.consumeChallenge(nonce, other, "invite-test", uri) ||
		o.consumeChallenge(nonce, peer, "another-call", uri) ||
		o.consumeChallenge(nonce, peer, "invite-test", uri+"9") {
		t.Fatal("challenge was reusable for a different request")
	}
	if !o.consumeChallenge(nonce, peer, "invite-test", uri) || o.consumeChallenge(nonce, peer, "invite-test", uri) {
		t.Fatal("INVITE challenge was not single-use")
	}
	route.bindingExpiry = time.Now().Add(-time.Second)
	if route.authenticatedInvite(peer, "SHA-256", uri, credentials) {
		t.Fatal("expired registration was accepted")
	}
}

func TestOutgoingInternationalDialString(t *testing.T) {
	for _, input := range []string{"+442012345678", "00442012345678"} {
		if got, valid := outgoingNumber(input, ""); !valid || got != "+442012345678" {
			t.Errorf("outgoingNumber(%q) = %q, %v", input, got, valid)
		}
	}
	for _, input := range []string{"999", "112", "02012345678", "+012345678", "+4420#1234", "+442012345678@lid"} {
		if _, valid := outgoingNumber(input, ""); valid {
			t.Errorf("invalid outgoing number accepted: %q", input)
		}
	}
}

func TestOutgoingVPNOffer(t *testing.T) {
	peer := netip.MustParseAddr("10.20.30.40")
	base := "v=0\r\no=- 0 0 IN IP4 192.168.10.24\r\ns=-\r\nc=IN IP4 192.168.10.24\r\nt=0 0\r\nm=audio 56623 RTP/AVP 106 9 98 101 0 8 18 3\r\na=rtpmap:106 opus/48000/2\r\n"
	normalized, ok := normalizeSIPAudioSDP([]byte(base), peer, false)
	want := strings.Replace(base, "c=IN IP4 192.168.10.24", "c=IN IP4 "+peer.String(), 1)
	if !ok || string(normalized) != want || !validAnswer(normalized, peer, false) {
		t.Fatal("VPN offer did not use the authenticated SIP address")
	}
	for _, invalid := range []string{
		strings.Replace(base, "c=IN IP4 192.168.10.24", "c=IN IP4 8.8.8.8", 1),
		strings.Replace(base, "c=IN IP4 192.168.10.24", "c=IN", 1),
		strings.Replace(base, "c=IN IP4 192.168.10.24", "c=IN IP4 127.0.0.1", 1),
		strings.Replace(base, "c=IN IP4 192.168.10.24", "c=IN IP4 192.168.10.24\r\nc=IN IP4 10.0.0.2", 1),
		strings.Replace(base, "0 8 18 3", "18 3", 1),
	} {
		if _, ok := normalizeSIPAudioSDP([]byte(invalid), peer, false); ok {
			t.Errorf("invalid media offer accepted: %q", invalid)
		}
	}
	if _, ok := normalizeSIPAudioSDP([]byte(base), peer, true); ok {
		t.Fatal("TLS offer with different media address accepted")
	}
	if got, ok := normalizeSIPAudioSDP([]byte(want), peer, false); !ok || string(got) != want {
		t.Fatal("matching media address should remain unchanged")
	}
}

type testOutgoingCall struct {
	testAudioCall
	accept chan func()
	ended  chan struct{}
	done   sync.Once
	active atomic.Bool
}

func (c *testOutgoingCall) OnPeerAccept(fn func()) { c.accept <- fn }
func (c *testOutgoingCall) OnEnd(func(string))     {}
func (c *testOutgoingCall) State() meowcaller.CallPhase {
	select {
	case <-c.ended:
		return meowcaller.CallPhaseEnded
	default:
		if c.active.Load() {
			return meowcaller.CallPhaseActive
		}
		return meowcaller.CallPhaseCalling
	}
}
func (c *testOutgoingCall) Hangup() error {
	c.done.Do(func() { close(c.ended) })
	return nil
}

func TestOutgoingSIPAnswersAfterWhatsAppAndHangsUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	serverUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer serverUA.Close()
	clientUA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer clientUA.Close()
	port, clientPort := udpPort(t), udpPort(t)
	for clientPort == port {
		clientPort = udpPort(t)
	}
	const local = "127.0.0.1"
	server := diago.NewDiago(serverUA, diago.WithTransport(diago.Transport{Transport: "udp", BindHost: local, BindPort: port}))
	client := diago.NewDiago(clientUA, diago.WithTransport(diago.Transport{Transport: "udp", BindHost: local, BindPort: clientPort}))
	call := &testOutgoingCall{
		testAudioCall: testAudioCall{sinks: make(chan meowcaller.AudioSink, 1), sources: make(chan meowcaller.AudioSource, 1)},
		accept:        make(chan func(), 1), ended: make(chan struct{}),
	}
	const number = "+442012345678"
	callID := sip.CallIDHeader("outgoing-test@ringmeow.local")
	logged := make(chan callLogEntry, 1)
	o := &outgoingCalls{record: func(entry callLogEntry) { logged <- entry }}
	o.authorized.Store(callID.Value(), outgoingTarget{
		context: ctx, number: number, peer: netip.MustParseAddr(local), account: "441",
		dial: func(_ context.Context, dialed string) (outgoingAudioCall, error) {
			if dialed != number {
				t.Errorf("dialed %q, want %q", dialed, number)
			}
			return call, nil
		},
	})
	if err := server.ServeBackground(ctx, o.serve); err != nil {
		t.Fatal(err)
	}
	type result struct {
		dialog *diago.DialogClientSession
		err    error
	}
	ringing := make(chan struct{}, 1)
	done := make(chan result, 1)
	go func() {
		d, _, err := client.Invite(ctx, sip.Uri{User: number, Host: local, Port: port}, diago.InviteOptions{
			Transport: "udp", Headers: []sip.Header{&callID},
			OnResponse: func(response *sip.Response) error {
				if response.StatusCode == 180 {
					select {
					case ringing <- struct{}{}:
					default:
					}
				}
				return nil
			},
		})
		done <- result{d, err}
	}()
	select {
	case <-ringing:
	case r := <-done:
		t.Fatalf("SIP dialog ended before ringing: %v", r.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case accept := <-call.accept:
		select {
		case r := <-done:
			t.Fatalf("SIP dialog ended before WhatsApp accepted: %v", r.err)
		default:
		}
		call.active.Store(true)
		accept()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var dialog *diago.DialogClientSession
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		dialog = r.dialog
		defer dialog.Close()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-call.sources:
	case <-ctx.Done():
		t.Fatal("media did not start after answer")
	}
	if err := dialog.Hangup(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-call.ended:
	case <-ctx.Done():
		t.Fatal("SIP hangup did not end the WhatsApp call")
	}
	// The call is in Recent calls as an answered outgoing call on its line.
	select {
	case entry := <-logged:
		if !entry.Outgoing || entry.Account != "441" || entry.Caller != number || entry.Outcome != callAnswered {
			t.Fatalf("logged %+v", entry)
		}
	case <-ctx.Done():
		t.Fatal("the outgoing call was not added to Recent calls")
	}
}
