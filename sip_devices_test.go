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
