package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media/sdp"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	"github.com/purpshell/meowcaller"
)

type outgoingCalls struct {
	passwords *adminPasswords
	accounts  *whatsappAccounts
	shared    *registrar
	dialogs   *sipDialogPeers
	slot      *callGate
	callers   *allowedCallers    // names for the Recent calls list; may be nil
	record    func(callLogEntry) // tests only: replaces saving to Recent calls

	voicemail *voicemailBox // may be nil
	listening sync.Map      // call ID to the keys of a phone listening to voicemail
	playing   atomic.Bool   // one phone listens at a time
	ringer    phoneRinger   // for calls between phones
	between   phonesInUse   // by calls between phones
	sound     soundShare    // for calls to WhatsApp

	mu         sync.Mutex
	challenges map[string]inviteChallenge
	authorized sync.Map
}

type inviteChallenge struct {
	peer    netip.Addr
	callID  string
	uri     string
	expires time.Time
}

type outgoingAudioCall interface {
	pcmCall
	OnPeerAccept(func())
	OnEnd(func(string))
	State() meowcaller.CallPhase
	Hangup() error
}

type outgoingTarget struct {
	context context.Context
	dial    func(context.Context, string) (outgoingAudioCall, error)
	number  string
	peer    netip.Addr
	account string   // linked account identity, for the Recent calls list
	mailbox *mailbox // the phone dialled the voicemail number, not a call
	keys    *phoneKeys
	phones  *phoneCall // the phone dialled other home phones
}

// outgoingLabel is how an outgoing call's number shows in Recent calls: the
// name from the caller list if the number is on it, else the number.
func (o *outgoingCalls) outgoingLabel(number string) string {
	return callerLabel(o.outgoingCaller(number))
}

// outgoingCaller is the caller-list entry for a dialled number, or just the
// number when it is not in the lists.
func (o *outgoingCalls) outgoingCaller(number string) caller {
	if o.callers != nil {
		if entry, ok := o.callers.lookup(strings.TrimPrefix(number, "+") + "@s.whatsapp.net"); ok {
			return entry
		}
	}
	return caller{Phone: number}
}

// logOutgoing adds a finished outgoing call to the Recent calls list.
func (o *outgoingCalls) logOutgoing(target outgoingTarget, outcome string, seconds int) {
	if target.account == "" {
		return
	}
	who := o.outgoingCaller(target.number)
	entry := callLogEntry{At: time.Now(), Account: target.account, Caller: callerLabel(who), Outcome: outcome, Outgoing: true, Number: callerNumber(caller{Phone: target.number}), Name: who.Username, Seconds: seconds, ID: newCallID()}
	if o.record != nil {
		o.record(entry)
		return
	}
	if o.passwords == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := o.passwords.noteCall(ctx, entry); err != nil {
		log.Print("Could not save the recent call list")
	}
}

func (o *outgoingCalls) invite(next func(), req *sip.Request, tx sip.ServerTransaction, peer netip.Addr) {
	respond := func(code int, reason string) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
	}
	state := o.passwords.forCall()
	settings := state.values
	mailboxCall := o.voicemail.on() && req.Recipient.User != "" && req.Recipient.User == o.voicemail.settings.Load().DialNumber()
	// Who calls is checked below; until then it only matters that a phone was dialled.
	_, _, phoneNumber := state.dialled(req.Recipient.User, nil, o.shared)
	phoneNumber = phoneNumber && !mailboxCall
	if !(settings.OutgoingCalls || mailboxCall || phoneNumber) || !strings.EqualFold(req.Transport(), o.shared.protocol) {
		respond(403, "Forbidden")
		return
	}
	id, to := req.CallID(), req.To()
	if id == nil || id.Value() == "" || len(id.Value()) > 256 || to == nil || req.From() == nil || req.Contact() == nil || req.CSeq() == nil {
		respond(400, "Bad Request")
		return
	}
	if _, tagged := to.Params.Get("tag"); tagged {
		respond(488, "Not Acceptable Here")
		return
	}
	number, valid := outgoingNumber(req.Recipient.User, settings.OutgoingRegion)
	if !valid && !mailboxCall && !phoneNumber {
		respond(484, "Use a full number")
		return
	}
	algorithm := sipDigestAlgorithm(o.shared.protocol)
	auth := req.GetHeader("Authorization")
	if auth == nil {
		nonce, ok := o.challenge(peer, id.Value(), req.Recipient.String())
		if !ok {
			respond(503, "Service Unavailable")
			return
		}
		challenge := digest.Challenge{Realm: sipRealm, Algorithm: algorithm, QOP: []string{"auth"}, Nonce: nonce}
		res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", challenge.String()))
		_ = tx.Respond(res)
		return
	}
	credentials, err := digest.ParseCredentials(auth.Value())
	if err != nil {
		respond(403, "Forbidden")
		return
	}

	route := state.outgoingRegistrar(credentials.Username, o.shared)
	if route == nil || !route.authenticatedInvite(peer, algorithm, req.Recipient.String(), credentials) ||
		!o.consumeChallenge(credentials.Nonce, peer, id.Value(), req.Recipient.String()) {
		respond(403, "Forbidden")
		return
	}
	if mailboxCall {
		o.inviteMailbox(next, req, respond, peer, state, route)
		return
	}
	if phoneNumber {
		lines, all, _ := state.dialled(req.Recipient.User, route, o.shared)
		o.invitePhones(next, req, respond, peer, state, route, lines, all)
		return
	}
	var account *pairing
	pairs, linked := make(map[string]*pairing), []string{}
	for _, candidate := range o.accounts.list() {
		if identity := candidate.sipIdentity(); identity != "" {
			pairs[identity], linked = candidate, append(linked, identity)
		}
	}
	from, several := state.callsFrom(route, o.shared, linked)
	if several {
		respond(403, "Choose which account this phone calls from")
		return
	}
	account = pairs[from]
	if account == nil || account.calls == nil || !account.client.IsLoggedIn() || account.root.Err() != nil {
		respond(480, "WhatsApp account unavailable")
		return
	}
	offer, valid := normalizeSIPAudioSDP(req.Body(), peer, o.shared.protocol == "tls")
	if !valid {
		respond(488, "Not Acceptable Here")
		return
	}
	if !o.slot.acquire() {
		respond(486, "Busy Here")
		return
	}
	defer o.slot.release()
	if !o.sound.takeNow() { // phones of the call before still have to let go
		respond(486, "Busy Here")
		return
	}
	defer o.sound.give()
	if _, loaded := o.dialogs.active.LoadOrStore(id.Value(), peer); loaded {
		respond(482, "Call already exists")
		return
	}
	defer o.dialogs.active.CompareAndDelete(id.Value(), peer)
	o.authorized.Store(id.Value(), outgoingTarget{
		context: account.root, number: number, peer: peer, account: account.sipIdentity(),
		dial: func(ctx context.Context, number string) (outgoingAudioCall, error) {
			return account.calls.Call(ctx, number)
		},
	})
	defer o.authorized.Delete(id.Value())
	req.SetBody(offer)
	next()
}

func (o *outgoingCalls) challenge(peer netip.Addr, callID, uri string) (string, bool) {
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.challenges == nil {
		o.challenges = make(map[string]inviteChallenge)
	}
	for nonce, challenge := range o.challenges {
		if !now.Before(challenge.expires) || challenge.peer == peer && challenge.callID == callID && challenge.uri == uri {
			delete(o.challenges, nonce)
		}
	}
	if len(o.challenges) >= 128 {
		return "", false
	}
	var token [24]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", false
	}
	nonce := hex.EncodeToString(token[:])
	o.challenges[nonce] = inviteChallenge{peer: peer, callID: callID, uri: uri, expires: now.Add(time.Minute)}
	return nonce, true
}

func (o *outgoingCalls) consumeChallenge(nonce string, peer netip.Addr, callID, uri string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	challenge, exists := o.challenges[nonce]
	if !exists || challenge.peer != peer || challenge.callID != callID || challenge.uri != uri || !time.Now().Before(challenge.expires) {
		return false
	}
	delete(o.challenges, nonce)
	return true
}

func (r *registrar) authenticatedInvite(peer netip.Addr, algorithm, uri string, c *digest.Credentials) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled || peer != r.peer || !time.Now().Before(r.bindingExpiry) ||
		c.Username != r.user || c.Realm != sipRealm || c.URI != uri ||
		!strings.EqualFold(suppliedAlgorithmName(c), algorithm) || c.QOP != "auth" || c.Nc < 1 || c.Cnonce == "" {
		return false
	}
	a1 := r.sip256
	if algorithm == "MD5" {
		a1 = r.sipMD5
	}
	if a1 == "" && r.password == "" {
		return false
	}
	challenge := digest.Challenge{Realm: sipRealm, Algorithm: algorithm, QOP: []string{"auth"}, Nonce: c.Nonce}
	expected, err := digest.Digest(&challenge, digest.Options{A1: a1, Method: "INVITE", URI: uri,
		Username: r.user, Password: r.password, Count: c.Nc, Cnonce: c.Cnonce})
	return err == nil && subtle.ConstantTimeCompare([]byte(expected.Response), []byte(strings.ToLower(c.Response))) == 1
}

func (p *adminPasswords) outgoingRegistrar(username string, shared *registrar) *registrar {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return callState{values: p.values, routes: p.routes}.outgoingRegistrar(username, shared)
}

// outgoingRegistrar is the line a phone's login belongs to, or nil.
func (c callState) outgoingRegistrar(username string, shared *registrar) *registrar {
	for account, saved := range c.values.AccountSIP {
		if saved.User == username {
			return c.routes[account]
		}
	}
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if username == shared.user && !shared.disabled {
		return shared
	}
	return nil
}

// normalizeSIPAudioSDP uses the authenticated SIP peer as the UDP media destination
// when a VPN client advertises a different private IPv4 address.
func normalizeSIPAudioSDP(body []byte, peer netip.Addr, secure bool) ([]byte, bool) {
	if len(body) > 8192 || !sdpConnectionsComplete(body) {
		return nil, false
	}
	description := make(sdp.SessionDescription)
	if sdp.Unmarshal(body, &description) != nil || len(description.Values("c")) != 1 || len(description.Values("m")) != 1 {
		return nil, false
	}
	connection := strings.Fields(description.Value("c"))
	if len(connection) != 3 || connection[0] != "IN" || connection[1] != "IP4" {
		return nil, false
	}
	address, err := netip.ParseAddr(connection[2])
	if err != nil || !address.Is4() {
		return nil, false
	}
	if address != peer {
		if secure || !address.IsPrivate() || !peer.Is4() || !peer.IsPrivate() {
			return nil, false
		}
		// Replace only the single connection line, retaining the original SDP
		// ordering, media port, codecs and attributes.
		lines := strings.Split(string(body), "\n")
		for i, line := range lines {
			if strings.TrimSuffix(line, "\r") == "c="+description.Value("c") {
				lines[i] = "c=IN IP4 " + peer.String()
				if strings.HasSuffix(line, "\r") {
					lines[i] += "\r"
				}
				break
			}
		}
		body = []byte(strings.Join(lines, "\n"))
	}
	media := strings.Fields(description.Value("m"))
	if len(media) < 4 || !validAnswer(body, peer, secure) {
		return nil, false
	}
	audio, err := description.MediaDescription("audio")
	if err != nil {
		return nil, false
	}
	for _, format := range audio.Formats {
		if format == "0" || format == "8" {
			return body, true
		}
	}
	return nil, false
}

func (o *outgoingCalls) serve(d *diago.DialogServerSession) {
	id := d.InviteRequest.CallID()
	if id == nil {
		_ = d.Respond(400, "Bad Request", nil)
		return
	}
	targetValue, ok := o.authorized.LoadAndDelete(id.Value())
	if !ok {
		_ = d.Respond(403, "Forbidden", nil)
		return
	}
	target := targetValue.(outgoingTarget)
	if target.mailbox != nil {
		o.callMailbox(d, target)
		return
	}
	if target.phones != nil {
		o.connectPhones(d, target)
		return
	}
	ctx, cancel := context.WithCancel(target.context)
	defer cancel()
	stopSIP := context.AfterFunc(d.Context(), cancel)
	defer stopSIP()
	if d.Context().Err() != nil || ctx.Err() != nil {
		return
	}
	if err := d.Trying(); err != nil {
		return
	}
	// From here on the call is in the Recent calls list, with how it ended.
	outcome := callCancelled
	var answeredAt, endedAt time.Time
	defer func() { o.logOutgoing(target, outcome, talkSeconds(answeredAt, endedAt)) }()
	ring, stopRing := context.WithTimeout(ctx, 35*time.Second)
	defer stopRing()
	call, err := target.dial(ring, target.number)
	if err != nil {
		if ctx.Err() == nil {
			outcome = callCouldNotStart
			_ = d.Respond(480, "WhatsApp call could not start", nil)
		}
		return
	}
	defer func() {
		if call.State() != meowcaller.CallPhaseEnded {
			_ = call.Hangup()
		}
	}()
	accepted := make(chan struct{}, 1)
	call.OnPeerAccept(func() { accepted <- struct{}{} })
	call.OnEnd(func(string) { cancel() })
	if call.State() == meowcaller.CallPhaseEnded {
		cancel()
	}
	if ctx.Err() == nil && d.Ringing() == nil {
		select {
		case <-accepted:
		case <-ring.Done():
		}
	} else {
		cancel()
	}
	if ring.Err() != nil || call.State() == meowcaller.CallPhaseEnded {
		if d.Context().Err() == nil {
			outcome = callNoAnswer
			_ = d.Respond(480, "WhatsApp call not answered", nil)
		}
		return
	}
	stopRing()
	outcome, answeredAt = callAnswered, time.Now()
	med, err := d.Answer(diago.AnswerOptions{})
	if err != nil {
		if d.Context().Err() == nil && d.InviteResponse == nil {
			_ = d.Respond(488, "Could not negotiate audio", nil)
		}
		return
	}
	defer func() {
		bye, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = d.Hangup(bye)
	}()
	address := med.MediaSession().Raddr
	remote, valid := netip.AddrFromSlice(address.IP)
	if !valid || remote.Unmap() != target.peer {
		return
	}
	pumpCallAudio(ctx, d.Context(), call, med)
	endedAt = time.Now() // before hanging up, which can wait for the phone
}
