package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

type registrar struct {
	seen                     atomic.Pointer[[]netip.Addr] // see devicesNow
	listenAddress            string
	peer                     netip.Addr // the device for this line; learned at registration in home-network mode
	approvedPeers            []netip.Addr
	access                   *sipAccess // shared by every line; nil keeps the exact address list only
	user, password, protocol string
	sip256, sipMD5           string
	mu                       sync.Mutex
	nonces                   map[netip.Addr]sipNonce
	address                  netip.AddrPort
	bindingExpiry            time.Time
	disabled                 bool
	phoneOf                  *registrar // set for a phone of its own: any device approved there may use this login
}

type sipNonce struct {
	value   string
	expires time.Time
}

// maxPendingNonces bounds challenges kept per line, one per device address,
// so a device cannot disturb another device's registration by asking for a
// new challenge.
const maxPendingNonces = 64

func (r *registrar) permitsPeer(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if home, bind := r.access.homeNetwork(); home.IsValid() {
		return home.Contains(addr) && addr != bind
	}
	if r.phoneOf != nil { // as approved now, also by Add a phone since
		return r.phoneOf.permitsPeer(addr)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return addr == r.peer || slices.Contains(r.approvedPeers, addr)
}

// device returns the address of this line's phone or PBX.
func (r *registrar) device() netip.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peer
}

// acceptsRegister reports whether a REGISTER from addr may be authenticated:
// from the line's own device, from the home network in home-network mode,
// or from the home network while Add a phone is waiting.
func (r *registrar) acceptsRegister(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if addr == r.device() || r.phoneOf != nil && r.permitsPeer(addr) {
		return true
	}
	if home, bind := r.access.homeNetwork(); home.IsValid() {
		return home.Contains(addr) && addr != bind
	}
	learn, bind, ok := r.access.learning(time.Now())
	if !ok || !learn.Contains(addr) || addr == bind {
		return false
	}
	// Add a phone never takes a login away from a phone that is using it.
	current := r.registeredFrom(time.Now())
	return !current.IsValid() || current == addr
}

// registeredFrom is the address of the phone logged in on this line, if its
// login has not run out.
func (r *registrar) registeredFrom(now time.Time) netip.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.address.IsValid() && now.Before(r.bindingExpiry) {
		return r.address.Addr().Unmap()
	}
	return netip.Addr{}
}

func parseApprovedPeers(raw string, primary, bind netip.Addr) ([]netip.Addr, error) {
	var peers []netip.Addr
	for _, value := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		peer, err := localIP(value)
		if err != nil || peer == bind || peer.IsLoopback() || bind.IsLoopback() {
			return nil, errors.New("additional SIP devices must have private IPv4 addresses distinct from the Ringmeow server")
		}
		if peer != primary && !slices.Contains(peers, peer) {
			peers = append(peers, peer)
		}
	}
	if len(peers) > 20 {
		return nil, errors.New("at most 20 additional SIP devices are supported")
	}
	return peers, nil
}

type sipDialogPeers struct {
	registrar *registrar
	outgoing  *outgoingCalls
	active    sync.Map
}

func (p *sipDialogPeers) middleware(next sipgo.RequestHandler) sipgo.RequestHandler {
	return func(req *sip.Request, tx sip.ServerTransaction) {
		addr, err := netip.ParseAddrPort(req.Source())
		if err != nil {
			return
		}
		source := addr.Addr().Unmap()
		// Session descriptions with an incomplete connection line are refused
		// (sdp_guard.go). Only INVITE and ACK carry one here: other bodies,
		// such as a BYE's, are never read as a session description and pass.
		// Unknown senders still get no reply at all.
		if (req.Method == sip.INVITE || req.Method == sip.ACK) && !sdpConnectionsComplete(req.Body()) {
			if req.Method != sip.ACK && p.registrar.permitsPeer(source) {
				_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Request", nil))
			}
			return
		}
		if req.Method == sip.INVITE {
			if p.registrar.permitsPeer(source) {
				if p.outgoing != nil {
					p.outgoing.invite(func() { next(req, tx) }, req, tx, source)
				} else {
					_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
				}
			}
			return
		}
		if req.Method == sip.OPTIONS && p.registrar.permitsPeer(source) {
			next(req, tx)
			return
		}
		if id := req.CallID(); id != nil {
			if peer, ok := p.active.Load(id.Value()); ok && peer == source {
				if req.Method == sip.INFO && p.outgoing != nil && p.outgoing.infoKey(req, func(code int, reason string) {
					_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
				}) {
					return
				}
				next(req, tx)
			}
		}
	}
}

func (r *registrar) registrationStatus() (sip.Uri, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	target := sip.Uri{User: r.user, Host: r.peer.String(), Port: int(r.address.Port())}
	if !r.peer.IsValid() {
		target.Host = ""
	}
	if r.disabled {
		return target, "Disabled"
	}
	if r.peer.IsValid() && time.Now().Before(r.bindingExpiry) {
		return target, "Registered"
	}
	return target, "Waiting for registration"
}
func (r *registrar) target() (sip.Uri, bool) {
	target, state := r.registrationStatus()
	return target, state == "Registered"
}

func sipDigestAlgorithm(protocol string) string {
	compatibility := setting("SIP_LAB_MD5")
	if protocol == "udp" && (compatibility == "1" ||
		compatibility == "" && setting("DEBIAN_SETUP") == "1") {
		return "MD5"
	}
	return "SHA-256"
}

func (r *registrar) register(req *sip.Request, tx sip.ServerTransaction) {
	source, err := netip.ParseAddrPort(req.Source())
	if err != nil || !r.acceptsRegister(source.Addr().Unmap()) {
		return
	}
	source = netip.AddrPortFrom(source.Addr().Unmap(), source.Port())
	from := source.Addr()
	r.note("REGISTER reached registrar")
	reply := func(code int, reason string) {
		r.note(reason)
		_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled {
		reply(403, "Shared SIP line disabled")
		return
	}
	if req.To() == nil || req.To().Address.User != r.user {
		r.note("REGISTER address does not match extension")
		reply(403, "Forbidden")
		return
	}
	now := time.Now()
	algorithm := sipDigestAlgorithm(r.protocol)
	pending := r.nonces[from]
	challenge := digest.Challenge{Realm: sipRealm, Algorithm: algorithm, QOP: []string{"auth"}, Nonce: pending.value}
	auth := req.GetHeader("Authorization")
	if auth == nil || !now.Before(pending.expires) || pending.value == "" {
		var token [24]byte
		if _, err := rand.Read(token[:]); err != nil {
			reply(500, "Server Error")
			return
		}
		challenge.Nonce = hex.EncodeToString(token[:])
		challenge.Stale = auth != nil
		r.storeNonce(from, sipNonce{value: challenge.Nonce, expires: now.Add(time.Minute)}, now)
		r.note("Digest challenge sent (" + algorithm + ")")
		res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", challenge.String()))
		_ = tx.Respond(res)
		return
	}
	supplied, err := digest.ParseCredentials(auth.Value())
	uri := req.Recipient.String()
	suppliedAlgorithm := suppliedAlgorithmName(supplied)
	reason := ""
	switch {
	case err != nil:
		reason = "Digest authorization could not be parsed"
	case supplied.Username != r.user:
		reason = "Digest username does not match extension"
	case supplied.Realm != challenge.Realm:
		reason = "Digest realm does not match challenge"
	case supplied.Nonce != pending.value:
		reason = "Digest nonce does not match challenge"
	case !strings.EqualFold(suppliedAlgorithm, challenge.Algorithm):
		reason = "Digest algorithm does not match challenge"
	case supplied.URI != uri:
		reason = "Digest URI does not match REGISTER target"
	case supplied.QOP != "auth":
		reason = "Digest response does not specify qop auth"
	case supplied.Nc < 1 || supplied.Cnonce == "":
		reason = "Digest nonce count or client nonce does not match requirements"
	}
	if reason != "" {
		r.note(reason)
		reply(403, "Forbidden")
		return
	}
	a1 := r.sip256
	if algorithm == "MD5" {
		a1 = r.sipMD5
	}
	expected, err := digest.Digest(&challenge, digest.Options{A1: a1, Method: "REGISTER", URI: uri, Username: r.user, Password: r.password, Count: supplied.Nc, Cnonce: supplied.Cnonce})
	if err != nil || subtle.ConstantTimeCompare([]byte(expected.Response), []byte(strings.ToLower(supplied.Response))) != 1 {
		r.note("Digest response did not match configured credentials")
		reply(403, "Forbidden")
		return
	}
	r.note("Digest authenticated")
	delete(r.nonces, from)
	contact := req.Contact()
	maxExpiry := 3600
	if r.protocol == "udp" {
		maxExpiry = 120
	}
	expires := maxExpiry
	raw := ""
	if h := req.GetHeader("Expires"); h != nil {
		raw = h.Value()
	}
	if contact != nil {
		if val, ok := contact.Params.Get("expires"); ok {
			raw = val
		}
	}
	if raw != "" {
		expires, err = strconv.Atoi(raw)
		if err != nil || expires < 0 {
			reply(400, "Bad Expiration")
			return
		}
		expires = min(expires, maxExpiry)
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", nil)
	if contact != nil {
		res.AppendHeader(sip.NewHeader("Expires", strconv.Itoa(expires)))
		if expires > 0 && from != r.peer {
			// A new address for this line: learned in home-network mode, or
			// the phone found by Add a phone.
			r.peer = from
			if access := r.access; access != nil {
				defer func() { go access.joined(r, from) }()
			}
		}
		wasOnline := r.address == source && now.Before(r.bindingExpiry)
		if expires > 0 && !wasOnline {
			log.Printf("SIP phone at %s is online (logged in as %s).", source.Addr(), r.user)
		} else if expires == 0 && wasOnline {
			log.Printf("SIP phone at %s logged out (%s).", source.Addr(), r.user)
		}
		r.address, r.bindingExpiry = source, now.Add(time.Duration(expires)*time.Second)
		if expires > 0 {
			result := contact.Clone()
			result.Params.Add("expires", strconv.Itoa(expires))
			res.AppendHeader(result)
		}
	}
	_ = tx.Respond(res)
}

func (r *registrar) storeNonce(from netip.Addr, nonce sipNonce, now time.Time) {
	if r.nonces == nil {
		r.nonces = make(map[netip.Addr]sipNonce)
	}
	if _, exists := r.nonces[from]; !exists && len(r.nonces) >= maxPendingNonces {
		for addr, old := range r.nonces {
			if !now.Before(old.expires) {
				delete(r.nonces, addr)
			}
		}
		for len(r.nonces) >= maxPendingNonces {
			var oldest netip.Addr
			for addr, pending := range r.nonces {
				if !oldest.IsValid() || pending.expires.Before(r.nonces[oldest].expires) {
					oldest = addr
				}
			}
			delete(r.nonces, oldest)
		}
	}
	r.nonces[from] = nonce
}

func (r *registrar) note(status string) {
	if setting("SIP_DIAGNOSTICS") == "1" {
		log.Print("SIP: ", status)
	}
}

// The underlying stack can attach entire SIP messages to errors. Emit only
// fixed strings for known TLS failure categories.
type sipDiagnostics struct{ enabled bool }

func (s sipDiagnostics) Enabled(_ context.Context, level slog.Level) bool {
	return s.enabled && level >= slog.LevelError
}
func (s sipDiagnostics) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s sipDiagnostics) WithGroup(string) slog.Handler      { return s }
func (s sipDiagnostics) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "Read error" {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key != "error" {
			return true
		}
		message := attr.Value.String()
		switch {
		case strings.Contains(message, "unknown certificate authority"):
			log.Print("SIP TLS: peer rejected the certificate authority")
		case strings.Contains(message, "bad certificate") || strings.Contains(message, "certificate unknown"):
			log.Print("SIP TLS: peer rejected the certificate")
		case strings.Contains(message, "first record does not look like a TLS handshake"):
			log.Print("SIP TLS: peer sent non-TLS traffic")
		case strings.Contains(message, "unsupported versions") || strings.Contains(message, "protocol version"):
			log.Print("SIP TLS: no compatible protocol version")
		case strings.Contains(message, "no cipher suite") || strings.Contains(message, "signature algorithm") || strings.Contains(message, "certificate private key"):
			log.Print("SIP TLS: no compatible cipher or certificate signature")
		case strings.Contains(message, "remote error: tls: handshake failure"):
			log.Print("SIP TLS: peer sent a handshake-failure alert")
		case strings.Contains(message, "remote error: tls: internal error"):
			log.Print("SIP TLS: peer sent an internal-error alert")
		case strings.Contains(message, "remote error: tls:"):
			log.Print("SIP TLS: peer sent another TLS alert")
		case strings.Contains(message, "tls:"):
			_, detail, _ := strings.Cut(message, "tls:")
			detail = strings.TrimSpace(detail)
			log.Printf("SIP TLS: local error %q", detail[:min(len(detail), 180)])
		}
		return false
	})
	return nil
}

func suppliedAlgorithmName(credentials *digest.Credentials) string {
	if credentials == nil || credentials.Algorithm == "" {
		return "MD5"
	}
	return credentials.Algorithm
}
