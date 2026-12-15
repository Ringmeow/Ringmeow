package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/purpshell/meowcaller"
)

func TestEncryptedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.db")
	key := hex.EncodeToString(bytes.Repeat([]byte{47}, 32))
	db, err := openSessionDB(path, key)
	if err != nil {
		t.Fatal(err)
	}
	store := sqlstore.NewWithDB(db, "sqlite3", nil)
	if err := store.Upgrade(t.Context()); err != nil {
		t.Fatal(err)
	}
	device, err := store.GetFirstDevice(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	lid := types.NewJID("12345678", types.HiddenUserServer)
	phone := types.NewJID("442012345678", types.DefaultUserServer)
	device.LIDs = store.LIDMap
	if err := device.LIDs.PutLIDMapping(t.Context(), lid, phone); err != nil {
		t.Fatal(err)
	}
	allowed := caller{LID: lid.User, Username: "linked_friend"}
	bridge := bridge{allow: &allowedCallers{entries: map[string]caller{lid.String(): allowed}}, wa: whatsmeow.NewClient(device, nil)}
	if entry, ok := bridge.identify(t.Context(), phone); !ok || entry != allowed {
		t.Fatal("phone alias did not map to approved LID")
	}
	if _, ok := bridge.identify(t.Context(), types.NewJID("12345679", types.HiddenUserServer)); ok {
		t.Fatal("unknown LID accepted")
	}

	bridge.allowAll = func() bool { return true }
	unknown := types.NewJID("442012345679", types.DefaultUserServer)
	if entry, ok := bridge.identify(t.Context(), unknown); !ok || entry.Phone != "+"+unknown.User {
		t.Fatal("allow-all policy did not accept an unlisted caller with caller ID")
	}
	bridge.allow.blocked = &allowedCallers{entries: map[string]caller{phone.String(): {Phone: "+" + phone.User}}}
	if _, ok := bridge.identify(t.Context(), lid); ok {
		t.Fatal("blocked phone alias bypassed the block list via an allowed LID")
	}
	if _, ok := bridge.identify(t.Context(), unknown, phone); ok {
		t.Fatal("blocked offer alternate identity bypassed the block list")
	}

	marker := "secret fixture to verify encryption at rest"
	if _, err := db.Exec("CREATE TABLE test_marker (value TEXT); INSERT INTO test_marker VALUES (?)", marker); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "restored.db")
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte(marker)) || bytes.HasPrefix(blob, []byte("SQLite format")) {
		t.Fatal("plaintext data at rest")
	}
	if err = os.WriteFile(copyPath, blob, 0600); err != nil {
		t.Fatal(err)
	}
	read := func(key string) (data string, err error) {
		db, err := openSessionDB(copyPath, key)
		if err != nil {
			return "", err
		}
		defer db.Close()
		err = db.QueryRow("SELECT value FROM test_marker").Scan(&data)
		return
	}
	if value, err := read(key); err != nil || value != marker {
		t.Fatalf("restore failed: %v", err)
	}
	if _, err := read(strings.Repeat("0", 64)); err == nil {
		t.Fatal("wrong key accepted")
	}
}

func TestAllowList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allowlist.json")
	empty, err := loadAllowList(path)
	if err != nil || len(empty) != 0 {
		t.Fatal("missing list did not default to deny")
	}
	for _, tc := range []struct {
		json string
		ok   bool
	}{
		{`[{"lid":"123456","username":"friend"}]`, true},
		{`[{"phone":"+442012345678"}]`, true},
		{`[{"username":"friend"}]`, false},
		{`[{"lid":"123"},{"lid":"123"}]`, false},
	} {
		if err := os.WriteFile(path, []byte(tc.json), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := loadAllowList(path)
		if (err == nil) != tc.ok {
			t.Fatalf("validation %s: %v", tc.json, err)
		}
	}
}

func TestCallerFiltering(t *testing.T) {
	phone := types.NewJID("447700900100", types.DefaultUserServer)
	unknown := types.NewJID("447700900101", types.DefaultUserServer)
	alias := types.NewJID("123456789", types.HiddenUserServer)

	for _, test := range []struct {
		name         string
		caller       types.JID
		alternative  types.JID
		allowAll     bool
		blocked      types.JID
		invalidBlock bool
		want         bool
	}{
		{name: "listed caller", caller: phone, want: true},
		{name: "unknown caller in listed-only mode", caller: unknown},
		{name: "unknown caller in allow-all mode", caller: unknown, allowAll: true, want: true},
		{name: "block overrides allow list", caller: phone, blocked: phone},
		{name: "block overrides allow all", caller: unknown, blocked: unknown, allowAll: true},
		{name: "block matches alternate identity", caller: phone, alternative: alias, blocked: alias, allowAll: true},
		{name: "block matches phone for LID caller", caller: alias, alternative: phone, blocked: phone, allowAll: true},
		{name: "unreadable block list fails closed", caller: phone, allowAll: true, invalidBlock: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			block := &allowedCallers{entries: make(map[string]caller), invalid: test.invalidBlock}
			if !test.blocked.IsEmpty() {
				block.entries[test.blocked.String()] = caller{}
			}
			b := bridge{
				allow: &allowedCallers{
					entries: map[string]caller{phone.String(): {Phone: "+447700900100"}},
					blocked: block,
				},
				allowAll: func() bool { return test.allowAll },
			}
			if _, allowed := b.identify(t.Context(), test.caller, test.alternative); allowed != test.want {
				t.Fatalf("allowed = %t, want %t", allowed, test.want)
			}
		})
	}
}

func udpPort(t *testing.T) int {
	t.Helper()
	listen, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listen.Close()
	return listen.LocalAddr().(*net.UDPAddr).Port
}

type testAudioCall struct {
	sinks   chan meowcaller.AudioSink
	sources chan meowcaller.AudioSource
}

func (c testAudioCall) Receive(sink meowcaller.AudioSink) { c.sinks <- sink }
func (c testAudioCall) Play(source meowcaller.AudioSource) *meowcaller.Player {
	c.sources <- source
	return nil
}

func TestSIPRegisterAndBidirectionalRTP(t *testing.T) {
	t.Run("UDP-RTP", func(t *testing.T) { exerciseSIP(t, "udp", nil) })
	t.Run("TLS-SRTP", func(t *testing.T) {
		fixture := httptest.NewTLSServer(http.NotFoundHandler())
		defer fixture.Close()
		roots := x509.NewCertPool()
		roots.AddCert(fixture.Certificate())
		exerciseSIP(t, "tls", &tls.Config{MinVersion: tls.VersionTLS12, Certificates: fixture.TLS.Certificates, RootCAs: roots})
	})
}
func exerciseSIP(t *testing.T, transport string, tlsConfig *tls.Config) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ua, err := sipgo.NewUA(sipgo.WithUserAgenTLSConfig(tlsConfig))
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	peerUA, err := sipgo.NewUA(sipgo.WithUserAgenTLSConfig(tlsConfig))
	if err != nil {
		t.Fatal(err)
	}
	defer peerUA.Close()
	server, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	local := "127.0.0.1"
	peerIP := netip.MustParseAddr(local)
	r := &registrar{peer: peerIP, user: "6001", password: "test-only sufficiently long password", protocol: transport}
	const dedicatedPassword = "test-only dedicated SIP password"
	var credentials passwordValues
	credentials.setSIP("6002", dedicatedPassword)
	settings := &adminPasswords{values: passwordValues{AccountSIP: map[string]accountSIP{
		"second": {User: "6002", SHA256: credentials.SIP256, MD5: credentials.SIPMD5},
	}}}
	settings.initializeRoutes(r)
	server.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		settings.register(r, req, tx)
	})
	bridgePort, peerPort := udpPort(t), udpPort(t)
	for peerPort == bridgePort {
		peerPort = udpPort(t)
	}
	secureRTP := 0
	if tlsConfig != nil {
		secureRTP = 1
	}
	config := func(port int) diago.Transport {
		return diago.Transport{Transport: transport, BindHost: local, BindPort: port, TLSConf: tlsConfig, MediaSRTP: secureRTP, TLSURINoSIPS: true, RewriteContact: true}
	}
	codecConfig := diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw}})
	bridgePhone := diago.NewDiago(ua, diago.WithServer(server), codecConfig,
		diago.WithTransport(config(bridgePort)))
	peerPhone := diago.NewDiago(peerUA, codecConfig,
		diago.WithTransport(config(peerPort)))
	if err := bridgePhone.ServeBackground(ctx, func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}
	answered := make(chan *diago.DialogMedia, 1)
	incoming := make(chan *diago.DialogServerSession, 1)
	if err := peerPhone.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		incoming <- d
		m, err := d.Answer(diago.AnswerOptions{})
		if err != nil {
			t.Error(err)
			return
		}
		answered <- m
		<-ctx.Done()
	}); err != nil {
		t.Fatal(err)
	}
	client, err := sipgo.NewClient(peerUA, sipgo.WithClientHostname(local), sipgo.WithClientPort(peerPort))
	if err != nil {
		t.Fatal(err)
	}
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: local, Port: bridgePort})
	req.SetTransport(transport)
	contact := sip.Uri{User: r.user, Host: local, Port: peerPort}
	req.AppendHeader(&sip.ToHeader{Address: contact})
	req.AppendHeader(&sip.ContactHeader{Address: contact})
	res, err := client.Do(ctx, req)
	if err != nil || res.StatusCode != 401 {
		t.Fatalf("REGISTER challenge: %v %v", res, err)
	}
	if _, bound := r.target(); bound {
		t.Fatal("unauthenticated binding")
	}
	res, err = client.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{Username: r.user, Password: r.password})
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("REGISTER auth: %v %v", res, err)
	}
	target, bound := r.target()
	if !bound || (tlsConfig == nil && target.Port != peerPort) {
		t.Fatalf("wrong binding %v %v", target, bound)
	}
	dedicated, _ := settings.accountRoute("second", r)
	dedicatedReq := sip.NewRequest(sip.REGISTER, sip.Uri{Host: local, Port: bridgePort})
	dedicatedReq.SetTransport(transport)
	dedicatedContact := sip.Uri{User: "6002", Host: local, Port: peerPort}
	dedicatedReq.AppendHeader(&sip.ToHeader{Address: dedicatedContact})
	dedicatedReq.AppendHeader(&sip.ContactHeader{Address: dedicatedContact})
	res, err = client.Do(ctx, dedicatedReq)
	if err != nil || res.StatusCode != 401 {
		t.Fatalf("dedicated REGISTER challenge: %v %v", res, err)
	}
	res, err = client.DoDigestAuth(ctx, dedicatedReq, res, sipgo.DigestAuth{Username: "6002", Password: dedicatedPassword})
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("dedicated REGISTER auth: %v %v", res, err)
	}
	if destination, bound := dedicated.target(); !bound || destination.User != "6002" {
		t.Fatal("dedicated SIP registration did not bind to its own number")
	}
	if destination, bound := r.target(); !bound || destination.String() != target.String() {
		t.Fatal("dedicated registration changed the shared registration")
	}
	callerID := &sip.FromHeader{DisplayName: "test-caller", Address: sip.Uri{User: "+442012345678", Host: "ringmeow.local"}}
	dialog, med, err := bridgePhone.Invite(ctx, target, diago.InviteOptions{Transport: transport, Headers: []sip.Header{callerID}})
	if err != nil {
		t.Fatal(err)
	}
	defer dialog.Close()
	if !validAnswer(dialog.InviteResponse.Body(), peerIP, tlsConfig != nil) || validAnswer(dialog.InviteResponse.Body(), peerIP, tlsConfig == nil) {
		t.Fatal("SDP security mode not enforced")
	}
	select {
	case d := <-incoming:
		if d.FromUser() != "+442012345678" {
			t.Fatal("caller ID missing")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var remote *diago.DialogMedia
	select {
	case remote = <-answered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fake := testAudioCall{sinks: make(chan meowcaller.AudioSink, 1), sources: make(chan meowcaller.AudioSource, 1)}
	go pumpCallAudio(ctx, dialog.Context(), fake, med)
	var sink meowcaller.AudioSink
	var source meowcaller.AudioSource
	select {
	case sink = <-fake.sinks:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case source = <-fake.sources:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	input := make([]float32, meowcaller.FrameSamples)
	for i := range input {
		input[i] = 0.5
	}
	if err := sink.WriteFrame(input); err != nil {
		t.Fatal(err)
	}
	reader, err := remote.AudioReader()
	if err != nil {
		t.Fatal(err)
	}
	writer, err := remote.AudioWriter()
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := audio.NewPCMEncoder(8)
	dec, _ := audio.NewPCMDecoder(8)
	reverse := toNarrowband(input[:sipSamples*2])
	packet := make([]byte, 160)
	_, _ = enc.EncoderTo(packet, reverse[:])
	for i := 0; i < 3; i++ {
		if _, err := writer.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	var decoded [320]byte
	result := make(chan bool, 1)
	go func() {
		wire := make([]byte, 2048)
		for i := 0; i < 10; i++ {
			n, err := reader.Read(wire)
			if err != nil {
				break
			}
			size, err := dec.DecoderTo(decoded[:], wire[:n])
			if err == nil && size == 320 && decoded[1] > 55 {
				result <- true
				return
			}
		}
		result <- false
	}()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("WhatsApp PCM to SIP RTP did not carry the signal")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for ctx.Err() == nil {
		samples, err := source.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		for _, sample := range samples {
			if sample > 0.45 && sample < 0.55 {
				stats := source.(pcmSource).stats
				if stats.received.Load() == 0 || stats.decoded.Load() == 0 || stats.speech.Load() == 0 ||
					stats.played.Load() == 0 || stats.playedSpeech.Load() == 0 {
					t.Fatal("audio diagnostics did not record the signal")
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("SIP RTP to WhatsApp PCM did not carry the signal")
}
