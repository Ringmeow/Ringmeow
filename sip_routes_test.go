package main

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo/sip"
)

// GHSA-rmj7-xwp7-cp54, 2026-12-29: one answer with such a Record-Route stopped
// all of Ringmeow, whether the phone answered in time or after the CANCEL.
func TestAnUnusableRouteDoesNotStopRingmeow(t *testing.T) {
	for _, c := range []struct {
		name, route string
		late, taken bool
	}{
		{"none", "", false, true},
		{"good", "<sip:127.0.0.1:PORT;lr>", false, true},
		{"two good", "<sip:127.0.0.1:PORT;lr>, <sip:127.0.0.1:PORT;lr>", false, true},
		{"unusable", "<:a[b>", false, false},
		{"unusable after a good one", "<sip:127.0.0.1:PORT;lr>, <:a[b>", false, false},
		{"unusable and too late", "<:a[b>", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			socket, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			port := socket.LocalAddr().(*net.UDPAddr).Port
			ringing := make(chan struct{}, 1)
			var answers, acks atomic.Int32
			go func() {
				parser, buffer := sip.NewParser(), make([]byte, 65535)
				var invite *sip.Request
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
					send := func(req *sip.Request, code int, reason string, body []byte) {
						res := sip.NewResponseFromRequest(req, code, reason, body)
						if body != nil {
							answers.Add(1)
							if c.route != "" {
								res.AppendHeader(sip.NewHeader("Record-Route", strings.ReplaceAll(c.route, "PORT", strconv.Itoa(port))))
							}
							res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{User: "201", Host: "127.0.0.1", Port: port}})
							res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
						}
						_, _ = socket.WriteToUDP([]byte(res.String()), from)
					}
					sound := []byte("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40000 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n")
					switch req.Method {
					case sip.INVITE:
						invite = req
						send(req, 180, "Ringing", nil)
						if !c.late {
							send(req, 200, "OK", sound)
						}
						select {
						case ringing <- struct{}{}:
						default:
						}
					case sip.CANCEL:
						send(req, 200, "OK", nil)
						if c.late {
							send(invite, 200, "OK", sound)
						}
					case sip.ACK:
						acks.Add(1)
					case sip.BYE:
						send(req, 200, "OK", nil)
					}
				}
			}()
			ua, err := newSIPAgent(&tls.Config{MinVersion: tls.VersionTLS12})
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
			if !c.taken {
				go func() { <-ringing; time.Sleep(200 * time.Millisecond); giveUp() }()
			}
			gate.hold()
			defer gate.letGo()
			answered, ok := ringer.ring(ctx, phones, &sip.FromHeader{Address: sip.Uri{User: "202", Host: "ringmeow.local"}}, false)
			if ok != c.taken {
				t.Fatal("call taken:", ok)
			}
			if ok {
				answered.end()
			}
			time.Sleep(200 * time.Millisecond) // the late answer
			if answers.Load() == 0 || c.taken && acks.Load() == 0 {
				t.Fatalf("%d answers, %d ACKs", answers.Load(), acks.Load())
			}
		})
	}
}
