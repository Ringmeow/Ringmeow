package main

import (
	"bytes"
	"strings"
)

// sdpConnectionsComplete reports whether every connection ("c=") line in a session
// description is complete: network type, address type and address. Anything
// else is refused before the SIP library reads it. Every SDP from a phone
// passes through here: requests in sipDialogPeers.middleware, answers in each
// Invite's OnResponse. An empty body is fine: it is refused later with an
// error.
func sdpConnectionsComplete(body []byte) bool {
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if bytes.HasPrefix(line, []byte("c=")) && len(strings.Fields(string(line[2:]))) < 3 {
			return false
		}
	}
	return true
}

// guardSDPResponse removes an answer with an incomplete connection line. A
// final answer gets an empty body, which diago refuses before any audio starts,
// then ends the call itself; a progress reply loses its early media only.
func guardSDPResponse(status int, body []byte) ([]byte, bool) {
	if sdpConnectionsComplete(body) {
		return body, true
	}
	if status >= 200 {
		return []byte{}, false
	}
	return nil, false
}
