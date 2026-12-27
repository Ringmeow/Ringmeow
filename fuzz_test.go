package main

// Fuzz tests: Go feeds these readers large amounts of random, broken input.
// The seeds below also run as ordinary tests on every `go test`; the release
// workflow then fuzzes each one for a while with `go test -fuzz`. Each test
// checks properties that must always hold, not just that nothing crashes.

import (
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/emiago/diago/media/sdp"
)

var (
	fuzzPeer    = netip.MustParseAddr("192.168.1.20")
	fuzzPrimary = netip.MustParseAddr("192.168.1.21")
	fuzzBind    = netip.MustParseAddr("192.168.1.2")
	e164        = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

const fuzzSDP = "v=0\r\no=- 1 1 IN IP4 192.168.1.20\r\ns=-\r\nc=IN IP4 192.168.1.20\r\nt=0 0\r\nm=audio 4000 RTP/AVP 0 8 101\r\na=rtpmap:0 PCMU/8000\r\n"

// SDP comes from the network, from any phone that reaches the SIP port.
func FuzzNormalizeSIPAudioSDP(f *testing.F) {
	f.Add([]byte(fuzzSDP), false)
	f.Add([]byte(strings.ReplaceAll(fuzzSDP, "c=IN IP4 192.168.1.20", "c=IN IP4 10.8.0.5")), false)
	f.Add([]byte(strings.ReplaceAll(fuzzSDP, "c=IN IP4 192.168.1.20", "c=IN IP4 10.8.0.5")), true)
	f.Add([]byte("v=0\nc=IN IP6 ::1\nm=audio 1 RTP/AVP 0\n"), false)
	f.Add([]byte{}, false)
	// Found by the fuzzer: a trailing space after the phone's own address.
	f.Add([]byte(strings.ReplaceAll(fuzzSDP, "c=IN IP4 192.168.1.20", "c=IN IP4 192.168.1.20 ")), false)
	f.Fuzz(func(t *testing.T, body []byte, secure bool) {
		out, ok := normalizeSIPAudioSDP(body, fuzzPeer, secure)
		if !ok {
			if out != nil {
				t.Fatal("refused SDP still returned a body")
			}
			return
		}
		if len(body) > 8192 {
			t.Fatal("accepted SDP over the size limit")
		}
		// Whatever was accepted must send audio only to the phone that sent it.
		if !validAnswer(out, fuzzPeer, secure) {
			t.Fatal("accepted SDP that does not point at the authenticated peer")
		}
		session := make(sdp.SessionDescription)
		if err := sdp.Unmarshal(out, &session); err != nil {
			t.Fatalf("accepted SDP no longer parses: %v", err)
		}
		// Read the address the way the media library does (by fields), so
		// spacing around it does not matter, only where audio is sent.
		if got := strings.Fields(session.Value("c")); len(got) != 3 || got[0] != "IN" || got[1] != "IP4" || got[2] != fuzzPeer.String() {
			t.Fatalf("media goes to %q, not the peer", session.Value("c"))
		}
		if secure && string(out) != string(body) {
			t.Fatal("a secure call's SDP was rewritten")
		}
	})
}

// The extra SIP devices list comes from the settings file and setup.
func FuzzParseApprovedPeers(f *testing.F) {
	for _, seed := range []string{"", "192.168.1.30", "192.168.1.30,10.0.0.4; 172.16.0.9", "192.168.1.2", "127.0.0.1", "8.8.8.8", "::1", "192.168.1.21,192.168.1.21"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		peers, err := parseApprovedPeers(raw, fuzzPrimary, fuzzBind)
		if err != nil {
			if peers != nil {
				t.Fatal("refused list still returned devices")
			}
			return
		}
		if len(peers) > 20 {
			t.Fatalf("%d extra devices accepted, limit is 20", len(peers))
		}
		seen := map[netip.Addr]bool{}
		for _, p := range peers {
			if !p.Is4() || !p.IsPrivate() || p == fuzzBind || p == fuzzPrimary || seen[p] {
				t.Fatalf("unsafe or repeated device %v accepted from %q", p, raw)
			}
			seen[p] = true
		}
	})
}

// Numbers dialled on a home phone.
func FuzzOutgoingNumber(f *testing.F) {
	for _, seed := range [][2]string{{"07700900123", "GB"}, {"+447700900123", ""}, {"00447700900123", "GB"}, {"+0", ""}, {"00", "GB"}, {"", ""}, {"123", "US"}} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, user, region string) {
		number, ok := outgoingNumber(user, region)
		if ok && !e164.MatchString(number) {
			t.Fatalf("%q in %q gave %q, not an international number", user, region, number)
		}
		if !ok && number != "" {
			t.Fatal("refused number still returned a value")
		}
	})
}

// Version numbers come from GitHub release tags when checking for updates.
func FuzzVersionNumbers(f *testing.F) {
	for _, seed := range []string{"1.0.16-1", "v1.0.16", "1.0", "99999999999999999999.0.0", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, version string) {
		numbers, ok := versionNumbers(version)
		if !ok && numbers != [4]uint64{} && !releaseVersion.MatchString(version) {
			t.Fatalf("refused %q but returned %v", version, numbers)
		}
		if ok && !releaseVersion.MatchString(version) {
			t.Fatalf("accepted %q, which is not a release version", version)
		}
	})
}

// Incomplete connection lines are refused; complete ones and other bodies
// are not.
func TestSDPGuard(t *testing.T) {
	for _, body := range []string{"v=0\r\nc=IN\r\n", "v=0\nc=IN IP4\nm=audio 4000 RTP/AVP 0\n", "c="} {
		if sdpConnectionsComplete([]byte(body)) || validAnswer([]byte(body), fuzzPeer, false) {
			t.Fatalf("broken connection line accepted: %q", body)
		}
		if out, safe := guardSDPResponse(200, []byte(body)); safe || out == nil || len(out) != 0 {
			t.Fatalf("final answer %q not emptied", body)
		}
		if out, safe := guardSDPResponse(183, []byte(body)); safe || out != nil {
			t.Fatalf("early media %q not dropped", body)
		}
	}
	for _, body := range []string{"", fuzzSDP, "Signal=1\r\nDuration=160\r\n", "v=0\nc=IN IP4 192.168.1.20/127\n"} {
		if !sdpConnectionsComplete([]byte(body)) {
			t.Fatalf("safe body refused: %q", body)
		}
	}
}
