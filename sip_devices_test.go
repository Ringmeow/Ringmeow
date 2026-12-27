package main

import (
	"net/netip"
	"testing"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

type registrarTestTx struct {
	sip.ServerTransaction
	last     int
	response *sip.Response
}

func (tx *registrarTestTx) Respond(res *sip.Response) error {
	tx.last = res.StatusCode
	tx.response = res
	return nil
}

func TestSIPDevicesIsolation(t *testing.T) {
	first := netip.MustParseAddr("192.168.0.30")
	second := netip.MustParseAddr("192.168.0.31")
	shared := &registrar{peer: first, approvedPeers: []netip.Addr{second}, user: "6001"}
	settings := &adminPasswords{values: passwordValues{AccountSIP: map[string]accountSIP{
		"account-two": {User: "6002", PeerIP: second.String()},
	}}}
	settings.initializeRoutes(shared)
	for _, tc := range []struct {
		user   string
		source netip.Addr
		want   int
	}{
		{"6001", first, 401}, {"6001", second, 0},
		{"6002", first, 0}, {"6002", second, 401},
	} {
		req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "ringmeow.local"})
		req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: tc.user, Host: "ringmeow.local"}})
		req.SetSource(netip.AddrPortFrom(tc.source, 5060).String())
		tx := new(registrarTestTx)
		settings.register(shared, req, tx)
		if tx.last != tc.want {
			t.Errorf("register %s from %s: got %d want %d", tc.user, tc.source, tx.last, tc.want)
		}
	}
	dialogs := &sipDialogPeers{registrar: shared}
	dialogs.active.Store("dialog", second)
	hits := 0
	handler := dialogs.middleware(func(*sip.Request, sip.ServerTransaction) { hits++ })
	for _, source := range []netip.Addr{first, second} {
		req := sip.NewRequest(sip.BYE, sip.Uri{Host: "ringmeow.local"})
		id := sip.CallIDHeader("dialog")
		req.AppendHeader(&id)
		req.SetSource(netip.AddrPortFrom(source, 5060).String())
		handler(req, nil)
	}
	if hits != 1 {
		t.Fatalf("expected only the correct dialog peer to pass, got %d", hits)
	}
}

func TestDebianSIPDigestRegistration(t *testing.T) {
	t.Setenv("RINGMEOW_DEBIAN_SETUP", "1")
	peer := netip.MustParseAddr("192.168.0.30")
	const password = "a test SIP password for digest"
	for _, tc := range []struct {
		protocol string
		override string
		want     string
	}{
		{"udp", "", "MD5"},
		{"udp", "0", "SHA-256"},
		{"tls", "1", "SHA-256"},
	} {
		t.Run(tc.protocol+tc.override, func(t *testing.T) {
			t.Setenv("RINGMEOW_SIP_LAB_MD5", tc.override)
			route := &registrar{peer: peer, user: "6001", password: password, protocol: tc.protocol}
			req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "ringmeow.local"})
			req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: route.user, Host: "ringmeow.local"}})
			req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{User: route.user, Host: peer.String(), Port: 5060}, Params: sip.NewParams()})
			req.SetSource(netip.AddrPortFrom(peer, 5060).String())
			tx := new(registrarTestTx)
			route.register(req, tx)
			if tx.last != 401 || tx.response.GetHeader("WWW-Authenticate") == nil {
				t.Fatalf("initial registration returned %d without a digest challenge", tx.last)
			}
			challenge, err := digest.ParseChallenge(tx.response.GetHeader("WWW-Authenticate").Value())
			if err != nil || challenge.Algorithm != tc.want {
				t.Fatalf("registration challenge %v, want %s, error %v", challenge, tc.want, err)
			}
			credentials, err := digest.Digest(challenge, digest.Options{
				Method: "REGISTER", URI: req.Recipient.String(), Username: route.user,
				Password: password, Count: 1, Cnonce: "client-nonce",
			})
			if err != nil {
				t.Fatal(err)
			}
			req.AppendHeader(sip.NewHeader("Authorization", credentials.String()))
			route.register(req, tx)
			if _, ok := route.target(); tx.last != 200 || !ok {
				t.Fatalf("authenticated registration returned %d, want 200 with an active binding", tx.last)
			}
		})
	}
}

// Only INVITE and ACK bodies are session descriptions: an incomplete one is
// refused, while a hang-up with any body still reaches its dialog.
func TestSDPGuardOnlyForSessionDescriptions(t *testing.T) {
	phone := netip.MustParseAddr("192.168.0.30")
	dialogs := &sipDialogPeers{registrar: &registrar{peer: phone, user: "6001"}}
	dialogs.active.Store("dialog", phone)
	hits := 0
	handler := dialogs.middleware(func(*sip.Request, sip.ServerTransaction) { hits++ })
	send := func(method sip.RequestMethod, body string) *registrarTestTx {
		req := sip.NewRequest(method, sip.Uri{Host: "ringmeow.local"})
		id := sip.CallIDHeader("dialog")
		req.AppendHeader(&id)
		req.SetBody([]byte(body))
		req.SetSource(netip.AddrPortFrom(phone, 5060).String())
		tx := new(registrarTestTx)
		handler(req, tx)
		return tx
	}
	if tx := send(sip.BYE, "c=finished\r\n"); hits != 1 || tx.last != 0 {
		t.Fatalf("a hang-up with a non-SDP body was stopped: hits %d, response %d", hits, tx.last)
	}
	if tx := send(sip.ACK, "v=0\r\nc=IN IP4\r\n"); hits != 1 || tx.last != 0 {
		t.Fatalf("an ACK with an incomplete connection line passed or was answered: hits %d, response %d", hits, tx.last)
	}
	if tx := send(sip.INVITE, "v=0\r\nc=IN IP4\r\n"); hits != 1 || tx.last != 400 {
		t.Fatalf("an INVITE with an incomplete connection line got %d (hits %d), want 400", tx.last, hits)
	}
	if tx := send(sip.ACK, "v=0\r\nc=IN IP4 192.168.0.30\r\n"); hits != 2 || tx.last != 0 {
		t.Fatalf("a complete ACK did not reach its dialog: hits %d, response %d", hits, tx.last)
	}
}
