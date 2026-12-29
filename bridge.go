package main

import (
	"context"
	"encoding/binary"
	"io"
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media/sdp"
	"github.com/emiago/sipgo/sip"
	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"github.com/purpshell/meowcaller"
	"github.com/purpshell/meowcaller/signaling"
)

type bridge struct {
	dialogs       *sipDialogPeers
	silence       func(caller) bool
	phone         *diago.Diago
	route         func() *registrar
	allow         *allowedCallers
	allowAll      func() bool
	accountPolicy func() (accountCallerPolicy, bool)
	wa            *whatsmeow.Client
	// logCall records how an incoming call ended for the Recent calls list,
	// with its call ID and how many seconds it lasted once answered. It may
	// be nil. ended is when it was over: saving a message can take longer.
	logCall func(id string, who caller, outcome string, seconds int, mailed bool, ended time.Time)
	// callEvent tells the call webhook that an incoming call started ringing
	// the home phones or was answered. It must never wait for the network:
	// it only queues the event. It may be nil.
	callEvent func(kind, id string, who caller)
	// voicemail answers calls nobody took. It may be nil. account is the
	// line's number, for the message; it must not wait.
	voicemail *voicemailBox
	// phoneSetUp reports whether there is a home phone at all; nil means yes.
	phoneSetUp func() bool
	// unlisted reports whether voicemail takes calls from people who are not
	// on the allow list; nil means no. It must not wait.
	unlisted func() bool
	account  func() string
	// lines are all lines that ring for this account, its own first; nil means
	// only route. It must not wait.
	lines       func() []*registrar
	ringsAtOnce int
	gate        *callGate
}

func (b *bridge) ringLines() []*registrar {
	if b.lines == nil {
		return []*registrar{b.route()}
	}
	return b.lines()
}

func (b *bridge) ringer() phoneRinger {
	return phoneRinger{phone: b.phone, dialogs: b.dialogs, atOnce: b.ringsAtOnce, gate: b.gate, note: sipNote}
}

// record notes a call that never rang the home phones, such as a blocked one.
func (b *bridge) record(who caller, outcome string) { b.recordTalk(newCallID(), who, outcome, 0) }

func (b *bridge) recordTalk(id string, who caller, outcome string, seconds int) {
	if b.logCall != nil {
		go b.logCall(id, who, outcome, seconds, false, time.Now())
	}
}

// recordMessage records a call that voicemail took, once its message is
// saved: Call history must not name a message that is not there.
func (b *bridge) recordMessage(id string, who caller, message *keptMessage) {
	if b.logCall == nil {
		return
	}
	ended := time.Now()
	go func() {
		if <-message.done; message.kept {
			b.logCall(id, who, callVoicemail, message.seconds, message.mailed, ended)
		} else {
			b.logCall(id, who, callNotAnswered, 0, false, ended)
		}
	}()
}

// event queues a "ringing" or "answered" webhook event for the call.
func (b *bridge) event(kind, id string, who caller) {
	if b.callEvent != nil {
		b.callEvent(kind, id, who)
	}
}

// verdict is what the caller policy says about a call.
type verdict int

const (
	callerRefused  verdict = iota // blocked, or the lists cannot be trusted
	callerUnlisted                // on no block list, but not on the allow list in use
	callerAllowed
)

// identify names the caller and reports whether the home phones may ring.
func (b *bridge) identify(ctx context.Context, jid types.JID, alternatives ...types.JID) (caller, bool) {
	who, v := b.judge(ctx, jid, alternatives...)
	if v != callerAllowed {
		return caller{}, false
	}
	return who, true
}

func (b *bridge) judge(ctx context.Context, jid types.JID, alternatives ...types.JID) (caller, verdict) {
	jid = jid.ToNonAD()
	validIdentity := func(id types.JID) bool {
		return id.User != "" && (id.Server == types.DefaultUserServer || id.Server == types.HiddenUserServer)
	}
	if !validIdentity(jid) || b.allow.invalidFile() {
		return caller{}, callerRefused
	}

	identities := []types.JID{jid}
	for _, alt := range alternatives {
		if alt = alt.ToNonAD(); validIdentity(alt) {
			identities = append(identities, alt)
		}
	}
	if b.wa != nil && b.wa.Store.LIDs != nil {
		for _, id := range identities {
			if alt, err := b.wa.Store.GetAltJID(ctx, id); err == nil && validIdentity(alt) {
				identities = append(identities, alt.ToNonAD())
			}
		}
	}
	if block := b.allow.blocked; block != nil {
		block.mu.RLock()
		defer block.mu.RUnlock()
		if block.invalid {
			return caller{}, callerRefused
		}
		for _, id := range identities {
			if _, blocked := block.entries[id.String()]; blocked {
				return caller{}, callerRefused
			}
		}
	}
	// A local policy may replace how the allow list works, but never the global
	// block list checked above. An invalid list fails closed.
	policy := accountCallerPolicy{}
	allowAll := b.allowAll != nil && b.allowAll()
	if b.accountPolicy != nil {
		policy, allowAll = b.accountPolicy()
	}
	allow, allowErr := indexCallers(policy.Allow)
	block, blockErr := indexCallers(policy.Block)
	if allowErr != nil || blockErr != nil {
		return caller{}, callerRefused
	}
	var globalEntry, localEntry caller
	globalListed, localListed := false, false
	for _, id := range identities {
		key := id.String()
		if _, blocked := block[key]; blocked {
			return caller{}, callerRefused
		}
		if entry, ok := b.allow.lookup(key); ok && !globalListed {
			globalEntry, globalListed = entry, true
		}
		if entry, ok := allow[key]; ok && !localListed {
			localEntry, localListed = entry, true
		}
	}
	switch policy.effectiveMode() {
	case "inherit":
		if !globalListed && !allowAll {
			return numberOf(identities...), callerUnlisted
		}
	case "allow-list":
		if !localListed {
			return numberOf(identities...), callerUnlisted
		}
	case "all":
	default:
		return caller{}, callerRefused
	}
	if localListed {
		// Important is applied only after the account's call policy admitted
		// the caller; neither an Important flag nor an allow rule bypasses a block.
		localEntry.Important = localEntry.Important || globalEntry.Important
		if localEntry.Phone == "" {
			localEntry.Phone = globalEntry.Phone
		}
		if localEntry.LID == "" {
			localEntry.LID = globalEntry.LID
		}
		if localEntry.Username == "" {
			localEntry.Username = globalEntry.Username
		}
		return localEntry, callerAllowed
	}
	if globalListed {
		return globalEntry, callerAllowed
	}
	return numberOf(identities...), callerAllowed
}

// numberOf names a caller the policy refused by their WhatsApp phone
// number, when WhatsApp gave one, so the Recent calls list can show who
// was blocked.
func numberOf(identities ...types.JID) caller {
	for _, id := range identities {
		if id.Server == types.DefaultUserServer && phoneNumber.MatchString(id.User) {
			return caller{Phone: "+" + id.User}
		}
	}
	return caller{}
}

// withheldReason is why the home phones do not ring for a caller the policy
// allows, or "" when they do.
func (b *bridge) withheldReason(identity caller) string {
	if !identity.Important && b.silence != nil && b.silence(identity) {
		return callSilenced
	}
	if !slices.ContainsFunc(b.ringLines(), func(line *registrar) bool { _, ready := line.target(); return ready }) {
		b.note("No active SIP device registration")
		if b.takesMessages() && b.phoneSetUp != nil && !b.phoneSetUp() {
			return callNotAnswered // voicemail takes it: there is no home phone to blame
		}
		return callNoPhone
	}
	return ""
}

// nightMode reports whether voicemail answers calls to the account at once now.
func (b *bridge) nightMode(now time.Time) bool {
	account := ""
	if b.account != nil {
		account = b.account()
	}
	return b.voicemail.takes(account) && b.voicemail.settings.Load().night(account, now)
}

// takesMessages reports whether voicemail answers for the account called.
func (b *bridge) takesMessages() bool {
	account := ""
	if b.account != nil {
		account = b.account()
	}
	return b.voicemail.takes(account)
}

// toVoicemail reports whether voicemail takes a call the policy does not let
// ring. Never one from a blocked caller.
func (b *bridge) toVoicemail(v verdict, group bool) bool {
	return v == callerUnlisted && !group && b.wanted(callBlocked) && b.takesMessages()
}

// wanted reports whether voicemail may still take a withheld call: the choice
// for callers who are not on the allow list can change while it rings.
func (b *bridge) wanted(withheld string) bool {
	return withheld != callBlocked || (b.unlisted != nil && b.unlisted())
}

type admittedCall struct {
	caller caller
	group  bool
	// withheld is why the home phones do not ring for a call that only
	// voicemail takes (Do Not Disturb, no phone online, or a caller
	// who is not on the allow list), else "".
	withheld string
	// atOnce: voicemail answers without waiting, before the mobile in night
	// mode ends the call.
	atOnce bool
}

func (b *bridge) install(ctx context.Context, slot *callGate) *meowcaller.Client {
	var admitted sync.Map
	// Earlier handlers can stop dispatch. whatsmeow still acknowledges the
	// stanza at the transport level, but MeowCaller never preaccepts it.
	b.wa.AddEventHandlerWithSuccessStatus(func(event any) bool {
		offer, ok := event.(*events.CallOffer)
		if !ok {
			return true
		}
		b.note("WhatsApp offered a call")
		if offer.CallID == "" || offer.CallCreator.IsEmpty() || offer.Data == nil || signaling.OfferHasVideo(offer.Data) {
			b.note("Offer is missing identity or is not a supported voice call")
			if offer.CallID != "" && !offer.CallCreator.IsEmpty() && offer.Data != nil {
				// Only a caller the policy allows is named in the list.
				lookup, cancel := context.WithTimeout(ctx, time.Second)
				identity, allowed := b.identify(lookup, offer.CallCreator, offer.CallCreatorAlt)
				cancel()
				if allowed {
					b.record(identity, callVideo)
				}
			}
			return false
		}
		_, group, err := signaling.ParseGroupInviteSnapshot(offer.Data)
		if err != nil || (!offer.GroupJID.IsEmpty() && !group) {
			b.note("Could not verify the group offer")
			return false
		}
		lookup, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		identity, verdict := b.judge(lookup, offer.CallCreator, offer.CallCreatorAlt)
		withheld := ""
		switch {
		case verdict == callerAllowed:
			withheld = b.withheldReason(identity)
		case b.toVoicemail(verdict, group):
			// The phones stay quiet. Without a message it stays a blocked call.
			b.note("Caller is not on the allow list, so voicemail takes the call")
			withheld = callBlocked
		default:
			b.note("Call rejected by the caller policy")
			b.record(numberOf(offer.CallCreator, offer.CallCreatorAlt), callBlocked)
			return false
		}
		if withheld != "" && (group || !b.takesMessages()) {
			b.record(identity, withheld)
			return false
		}
		night := !group && b.nightMode(time.Now())
		if night && withheld == "" {
			b.note("The mobile is in night mode, so voicemail takes the call")
			withheld = callNotAnswered
		}
		entry := &admittedCall{caller: identity, group: group, withheld: withheld, atOnce: night}
		if _, duplicate := admitted.LoadOrStore(offer.CallID, entry); duplicate {
			return false
		}
		time.AfterFunc(30*time.Second, func() { admitted.CompareAndDelete(offer.CallID, entry) })
		if group {
			b.note("Group call creator passed the caller policy")
		} else {
			b.note("Caller passed the caller policy")
		}
		return true
	})
	client := meowcaller.NewClient(b.wa)
	client.OnIncomingCall(func(call *meowcaller.Call) {
		entry, ok := admitted.LoadAndDelete(call.ID())
		if !ok {
			return
		}
		accepted := entry.(*admittedCall)
		b.note("WhatsApp call media handler accepted the offer")
		if call.IsVideo() {
			return
		}
		if _, group := call.GroupState(); group != accepted.group {
			b.note("Call type differs from the verified offer")
			return
		}
		groupID := ""
		if accepted.group {
			groupID = call.ID()
		}
		// Before anything else runs: the library tells how a call ended only
		// once, and your mobile can take it at any moment.
		ended := watchEnd(call)
		route := b.route()
		if accepted.withheld != "" {
			go b.withheldCall(ctx, call, ended, accepted, route, slot)
			return
		}
		if ring, answer, done, lines := slot.ringLines(ctx, groupID, b.ringLines()); len(lines) != 0 {
			id := newCallID()
			stillRinging := func(fn func()) bool { return slot.whileRinging(ring, fn) }
			go func() {
				defer done()
				b.forward(ring, call, ended, id, accepted.caller, lines, answer, done, stillRinging, !accepted.group && b.takesMessages())
			}()
		} else {
			b.record(accepted.caller, callBusy)
		}
	})
	return client
}

// callEnd remembers how a call ended, for whoever asks later.
type callEnd struct {
	mu     sync.Mutex
	done   chan struct{}
	reason string
	then   func()
}

func watchEnd(call interface{ OnEnd(func(string)) }) *callEnd {
	e := &callEnd{done: make(chan struct{})}
	call.OnEnd(func(reason string) {
		e.mu.Lock()
		select {
		case <-e.done:
			e.mu.Unlock()
			return
		default:
		}
		e.reason = reason
		close(e.done)
		then := e.then
		e.mu.Unlock()
		if then != nil {
			then()
		}
	})
	return e
}

// whenEnded runs fn once the call has ended, or now if it already has.
func (e *callEnd) whenEnded(fn func()) {
	e.mu.Lock()
	select {
	case <-e.done:
		e.mu.Unlock()
		fn()
	default:
		e.then = fn
		e.mu.Unlock()
	}
}

// outcome is what became of a call that ended before Ringmeow answered it.
// The library marks a call as ended just before it says how, so this waits a
// moment; only the entry in Call history waits, never a call.
func (e *callEnd) outcome() string {
	select {
	case <-e.done:
		return endedOutcome(e.reason)
	case <-time.After(time.Second):
		return callHungUp
	}
}

// forward rings the home phones for an incoming call and, once one answers,
// bridges the audio. id is the call's ID in webhook events. stillRinging
// runs a function only while no other line has answered (see
// callGate.whileRinging), and free gives up the line. With takeMessage, voicemail answers when no phone
// does.
func (b *bridge) forward(parent context.Context, call *meowcaller.Call, ended *callEnd, id string, identity caller, lines []*registrar, answer func() bool, free func(), stillRinging func(func()) bool, takeMessage bool) {
	offered := time.Now()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ended.whenEnded(cancel)
	outcome := callNotAnswered
	var answeredAt, endedAt time.Time
	var message *keptMessage
	stopped := false
	defer func() {
		// Runs after the phone was hung up. The line is free from here: what
		// follows can wait for how the call ended, and another call must not.
		how := outcome == callNotAnswered && parent.Err() == nil && (stopped || ctx.Err() != nil || call.State() == meowcaller.CallPhaseEnded)
		free()
		if message != nil {
			b.recordMessage(id, identity, message)
			return
		}
		if how {
			outcome = ended.outcome()
		}
		seconds := 0
		if outcome == callAnswered {
			seconds = talkSeconds(answeredAt, endedAt)
		}
		b.recordTalk(id, identity, outcome, seconds)
	}()
	if call.State() != meowcaller.CallPhaseRinging {
		stopped = true
		return
	}
	phones := readyPhones(lines)
	// voicemailInstead waits its full time, however soon the phones were out
	// of the question: the call still rings on WhatsApp.
	voicemailInstead := func() {
		if takeMessage && b.untilVoicemail(ctx, call, offered, b.voicemail.after()) && answer() {
			message, stopped = b.takeMessage(ctx, call, identity), true
		}
	}
	if len(phones) == 0 { // the phones' sign-ins have just run out
		voicemailInstead()
		return
	}
	number := identity.Phone
	if number == "" {
		number = "anonymous"
	}
	from := &sip.FromHeader{DisplayName: identity.Username, Address: sip.Uri{User: number, Host: "ringmeow.local"}}
	ringFor := 25 * time.Second
	if takeMessage {
		ringFor = b.voicemail.after()
	}
	ring, stopRing := context.WithTimeout(ctx, ringFor)
	// Never after another line has answered this call: the check and the
	// queueing happen together under the call gate's lock. Nor after the
	// caller hung up, which cancels this line's own context.
	stillRinging(func() {
		if ctx.Err() == nil {
			b.event(webhookRinging, id, identity)
		}
	})
	b.note("Sending SIP INVITE to the SIP devices")
	phone, ok := b.ringer().ring(ring, phones, from)
	stopRing()
	if !ok {
		b.note("SIP call did not connect")
		voicemailInstead() // phones can refuse at once: busy, or set to silent
		return
	}
	defer phone.end()
	dialog, med := phone.dialog, phone.med
	if ctx.Err() != nil || call.State() != meowcaller.CallPhaseRinging {
		return
	}
	if !answer() {
		return
	}
	if err := call.Answer(); err != nil {
		return
	}
	outcome, answeredAt = callAnswered, time.Now()
	b.event(webhookAnswered, id, identity)
	defer func() {
		if call.State() != meowcaller.CallPhaseEnded {
			_ = call.Hangup()
		}
	}()
	b.note("Starting the two-way audio bridge")
	pumpCallAudio(ctx, dialog.Context(), call, med)
	endedAt = time.Now() // before hanging up, which can wait for the phone
}

// untilVoicemail waits until voicemail may answer a call, after it was offered.
// It reports false if the call ended or was answered on WhatsApp first, or
// if voicemail was turned off meanwhile.
func (b *bridge) untilVoicemail(ctx context.Context, call interface{ State() meowcaller.CallPhase }, offered time.Time, after time.Duration) bool {
	timer := time.NewTimer(time.Until(offered.Add(after)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	return b.takesMessages() && ctx.Err() == nil && call.State() == meowcaller.CallPhaseRinging
}

// takeMessage has voicemail answer the call, and ends it. It returns the
// message, or nil when none was left. Neither ending the call nor saving
// holds up the line.
func (b *bridge) takeMessage(ctx context.Context, call *meowcaller.Call, identity caller) *keptMessage {
	b.note("Voicemail is answering the call")
	// Stopping Ringmeow waits until the message is saved.
	b.voicemail.saving.Add(1)
	defer b.voicemail.saving.Done()
	account := ""
	if b.account != nil {
		account = b.account()
	}
	pcm, answered := b.voicemail.take(ctx, call, account)
	if answered && call.State() != meowcaller.CallPhaseEnded {
		b.voicemail.saving.Go(func() { _ = call.Hangup() })
	}
	if len(pcm) == 0 {
		return nil
	}
	seconds := max(1, len(pcm)/(voicemailRate*2))
	message := voicemailMessage{ID: newVoicemailID(), At: time.Now(), Caller: callerLabel(identity), Number: callerNumber(identity), Account: account, Seconds: seconds}
	return b.voicemail.save(message, pcm)
}

// withheldCall leaves a call that does not ring the home phones ringing on
// WhatsApp, then has voicemail answer it. The line is taken only from then
// on, so other calls still ring the phones while this one waits.
func (b *bridge) withheldCall(parent context.Context, call *meowcaller.Call, ended *callEnd, accepted *admittedCall, route *registrar, slot *callGate) {
	offered := time.Now()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ended.whenEnded(cancel)
	after := b.voicemail.after()
	if accepted.atOnce {
		after = 0
	}
	outcome, answered := accepted.withheld, false
	var message *keptMessage
	defer func() {
		if message != nil {
			b.recordMessage(newCallID(), accepted.caller, message)
			return
		}
		if parent.Err() == nil && (answered || ctx.Err() != nil || call.State() == meowcaller.CallPhaseEnded) {
			// The line is free already. Without a home phone to blame, how the
			// call ended is what matters.
			if how := ended.outcome(); how != callHungUp || outcome == callNotAnswered {
				outcome = how
			}
		}
		b.record(accepted.caller, outcome)
	}()
	if !b.untilVoicemail(ctx, call, offered, after) || !b.wanted(accepted.withheld) {
		return
	}
	ring, answer, done, ok := slot.ring(ctx, "", route)
	if !ok {
		b.note("Voicemail could not answer: another call is in progress")
		return
	}
	defer done()
	if !answer() {
		return
	}
	message, answered = b.takeMessage(ring, call, accepted.caller), true
}

const sipSamples = 160

type sipAudioStats struct {
	received     atomic.Uint64
	rejected     atomic.Uint64
	decoded      atomic.Uint64
	speech       atomic.Uint64
	played       atomic.Uint64
	playedSpeech atomic.Uint64
}

func hasAudioSignal(frame []float32) bool {
	for _, sample := range frame {
		if sample > 0.01 || sample < -0.01 {
			return true
		}
	}
	return false
}

type pcmSource struct {
	ctx    context.Context
	frames <-chan [sipSamples * 2]float32
	stats  *sipAudioStats
}

func (s pcmSource) ReadFrame() ([]float32, error) {
	frame := make([]float32, meowcaller.FrameSamples)
	if s.ctx.Err() != nil {
		return nil, io.EOF
	}
	for offset := 0; offset < len(frame); offset += sipSamples * 2 {
		select {
		case samples := <-s.frames:
			copy(frame[offset:], samples[:])
		default:
		}
	}
	if s.stats != nil {
		s.stats.played.Add(1)
		if hasAudioSignal(frame) {
			s.stats.playedSpeech.Add(1)
		}
	}
	return frame, nil
}

func (s pcmSource) Close() error { return nil }

type pcmCall interface {
	Receive(meowcaller.AudioSink)
	Play(meowcaller.AudioSource) *meowcaller.Player
}

func pumpCallAudio(parent, sipContext context.Context, call pcmCall, med *diago.DialogMedia) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(sipContext, cancel)
	defer stop()
	var props diago.MediaProps
	expectedPeer, _ := netip.AddrFromSlice(med.MediaSession().Raddr.IP)
	reader, err := med.AudioReader(diago.WithAudioReaderMediaProps(&props))
	if err != nil {
		return
	}
	writer, err := med.AudioWriter()
	if err != nil {
		return
	}
	enc, err := audio.NewPCMEncoder(props.Codec.PayloadType)
	if err != nil {
		return
	}
	dec, err := audio.NewPCMDecoder(props.Codec.PayloadType)
	if err != nil {
		return
	}
	stats := &sipAudioStats{}
	defer func() {
		log.Printf("Call audio (SIP to WhatsApp): codec=%d received=%d rejected=%d decoded=%d speech=%d player_frames=%d player_speech=%d",
			props.Codec.PayloadType, stats.received.Load(), stats.rejected.Load(), stats.decoded.Load(), stats.speech.Load(),
			stats.played.Load(), stats.playedSpeech.Load())
	}()
	fromSIP := make(chan [sipSamples * 2]float32, 6)
	toSIP := make(chan [sipSamples * 2]byte, 9)
	call.Receive(meowcaller.SinkFunc(func(frame []float32) {
		for offset := 0; offset+sipSamples*2 <= len(frame); offset += sipSamples * 2 {
			packet := toNarrowband(frame[offset : offset+sipSamples*2])
			select {
			case toSIP <- packet:
			default:
			}
		}
	}))
	call.Play(pcmSource{ctx: ctx, frames: fromSIP, stats: stats})
	go func() {
		defer cancel()
		var payload [2048]byte
		var pcm [4096]byte
		var frame [sipSamples * 2]float32
		offset := 0
		for ctx.Err() == nil {
			n, err := reader.Read(payload[:])
			if err != nil {
				return
			}
			stats.received.Add(1)
			session := med.MediaSession()
			source, ok := session.ReadRTPFromAddr.(*net.UDPAddr)
			if !ok || source.AddrPort().Addr().Unmap() != expectedPeer.Unmap() {
				stats.rejected.Add(1)
				continue
			}
			n, err = dec.DecoderTo(pcm[:], payload[:n])
			if err != nil {
				log.Printf("Call audio: SIP decoder stopped: %v", err)
				return
			}
			stats.decoded.Add(1)
			for i := 0; i+1 < n; i += 2 {
				sample := float32(int16(binary.LittleEndian.Uint16(pcm[i:]))) / 32768
				frame[offset], frame[offset+1] = sample, sample
				offset += 2
				if offset == len(frame) {
					if hasAudioSignal(frame[:]) {
						stats.speech.Add(1)
					}
					select {
					case fromSIP <- frame:
					default:
					}
					offset = 0
				}
			}
		}
	}()
	go func() {
		defer cancel()
		var payload [sipSamples]byte
		for ctx.Err() == nil {
			var pcm [sipSamples * 2]byte
			select {
			case pcm = <-toSIP:
			default:
			}
			n, err := enc.EncoderTo(payload[:], pcm[:])
			if err != nil {
				return
			}
			if _, err = writer.Write(payload[:n]); err != nil {
				return
			}
		}
	}()
	<-ctx.Done()
}

func toNarrowband(frame []float32) (pcm [sipSamples * 2]byte) {
	for i := 0; i < sipSamples; i++ {
		sample := min(float32(32767), max(float32(-32768), (frame[2*i]+frame[2*i+1])*16384))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(sample)))
	}
	return
}

func validAnswer(body []byte, peer netip.Addr, secure bool) bool {
	if !sdpConnectionsComplete(body) {
		return false
	}
	session := make(sdp.SessionDescription)
	if sdp.Unmarshal(body, &session) != nil {
		return false
	}
	connection, err := session.ConnectionInformation()
	if err != nil {
		return false
	}
	address, ok := netip.AddrFromSlice(connection.IP)
	if !ok || address.Unmap() != peer {
		return false
	}
	description, err := session.MediaDescription("audio")
	if err != nil || description.Port < 1 || description.Port > 65534 {
		return false
	}
	if secure {
		if description.Proto != "RTP/SAVP" {
			return false
		}
		for _, attr := range session.Values("a") {
			if strings.HasPrefix(attr, "crypto:") {
				return true
			}
		}
		return false
	}
	return description.Proto == "RTP/AVP"
}

func (b *bridge) note(status string) { sipNote(status) }

func sipNote(status string) {
	if setting("SIP_DIAGNOSTICS") == "1" {
		select {
		case callNotes() <- status:
		default: // never wait for the log
		}
	}
}

// callNotes writes the diagnostics in order, away from the calls.
var callNotes = sync.OnceValue(func() chan string {
	notes := make(chan string, 64)
	go func() {
		for status := range notes {
			log.Print("Call: ", status)
		}
	}()
	return notes
})
