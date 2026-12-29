package main

import (
	"crypto/tls"
	"errors"
	"maps"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// newSIPAgent makes the SIP side of Ringmeow. Messages with a Record-Route that
// cannot be used are refused as they come in: sipgo 1.7.5 takes such an address
// ("<:a[b>") for a good one, and then stops the whole program when it answers
// the phone that sent it (GHSA-rmj7-xwp7-cp54).
func newSIPAgent(peerTLS *tls.Config) (*sipgo.UserAgent, error) {
	parsers := maps.Clone(sip.DefaultHeadersParser())
	parse := parsers["record-route"]
	parsers["record-route"] = func(name []byte, value string) (sip.Header, error) {
		header, err := parse(name, value)
		// err may only say that more addresses follow, which the caller reads
		// next. The address must read the same way once written out again.
		if _, again := parse(name, header.Value()); again != nil {
			return nil, errors.New("unusable Record-Route")
		}
		return header, err
	}
	return sipgo.NewUA(sipgo.WithUserAgent("Ringmeow"), sipgo.WithUserAgenTLSConfig(peerTLS),
		sipgo.WithUserAgentParser(sip.NewParser(sip.WithHeadersParsers(parsers))))
}
