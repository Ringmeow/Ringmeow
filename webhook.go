package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// webhookSettings hold the optional addresses that get call events, for
// home automation such as Home Assistant, ioBroker or Node-RED. They are
// kept with the other settings in the encrypted database. An address often
// holds a secret webhook ID, so it is never written to the log.
type webhookSettings struct {
	URLs []string `json:",omitempty"`
	// Events are the call events to send, in the order of webhookEventKinds.
	// None saved means only "ended", the one event before 1.0.22, so settings
	// saved by earlier versions keep working unchanged.
	Events []string `json:",omitempty"`
	// Generation goes up whenever a saved address is removed or the webhook
	// is turned off. A waiting call remembers it, so it is never sent once
	// that has happened, even if the address is added back. Not saved.
	Generation uint64 `json:"-"`
	// KindGenerations go up, one per kind of event, whenever that event is
	// unticked, so a waiting event of that kind is never sent, even if it is
	// ticked again before then. Not saved.
	KindGenerations map[string]uint64 `json:"-"`
}

const (
	maxWebhooks       = 3
	maxWebhookURL     = 500
	webhookTimeout    = 5 * time.Second
	webhookQueueSize  = 50
	webhookTries      = 3
	webhookMaxPayload = 4096
)

// The call events a webhook can send. "ringing" is sent when Ringmeow starts
// ringing the home phones for an incoming call, "answered" when a home phone
// answers it, and "ended" for every call added to Call history, as before.
// "voicemail" (from 2.0.0) is about the messages, not about a call: see
// voicemailCount.
const (
	webhookRinging   = "ringing"
	webhookAnswered  = "answered"
	webhookEnded     = "ended"
	webhookVoicemail = "voicemail"
)

var webhookEventKinds = []string{webhookRinging, webhookAnswered, webhookEnded, webhookVoicemail}

// sends reports whether the settings send events of this kind.
func (w webhookSettings) sends(kind string) bool {
	if kind == "" {
		kind = webhookEnded
	}
	if len(w.Events) == 0 {
		return kind == webhookEnded
	}
	return slices.Contains(w.Events, kind)
}

// parseWebhookEvents checks the events ticked in the Dashboard and puts them
// in the usual order. Only "ended" is saved as none, as earlier versions did.
func parseWebhookEvents(chosen []string) ([]string, error) {
	var events []string
	for _, kind := range webhookEventKinds {
		if slices.Contains(chosen, kind) {
			events = append(events, kind)
		}
	}
	for _, kind := range chosen {
		if !slices.Contains(webhookEventKinds, kind) {
			return nil, errors.New("Choose the call events to send from the list.")
		}
	}
	if slices.Equal(events, []string{webhookEnded}) {
		return nil, nil
	}
	return events, nil
}

// newCallID is a call's ID in webhook events: random, and the same in every
// event for one call, so home automation can match them up.
func newCallID() string { return strings.ToLower(rand.Text()) }

// webhookRetryDelays are the pauses before the second and third tries.
var webhookRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second}

// webhookAddressAllowed says whether a webhook may be sent to addr: only to
// devices on the home network (private IPv4 and IPv6 ranges), never to the
// internet, loopback (localhost) or link-local and cloud metadata addresses.
// This computer's own home-network IP address is allowed on purpose, so a
// program such as Home Assistant running on the same computer can receive
// calls; only the admin can save addresses. Tests replace it.
var webhookAddressAllowed = func(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsValid() && addr.IsPrivate()
}

// webhookResolve looks up a host name. Tests replace it.
var webhookResolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

var errWebhookNotHome = errors.New("not on the home network")

// parseWebhookURLs checks the addresses typed in the Dashboard, one per line.
// An empty box turns the webhook off.
func parseWebhookURLs(ctx context.Context, text string) ([]string, error) {
	var urls []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(urls) == maxWebhooks {
			return nil, fmt.Errorf("Enter at most %d webhook addresses.", maxWebhooks)
		}
		checked, err := checkWebhookURL(ctx, line, true)
		if err != nil {
			return nil, err
		}
		urls = append(urls, checked)
	}
	return urls, nil
}

// checkWebhookURL checks one address. With lookup, a host name that can be
// looked up now must point to the home network; one that cannot be found is
// accepted, because the device may simply be switched off, and is checked
// again before every send.
func checkWebhookURL(ctx context.Context, raw string, lookup bool) (string, error) {
	invalid := errors.New("Enter each webhook address in full, such as http://192.168.1.20:8123/api/webhook/ringmeow.")
	if len(raw) > maxWebhookURL || strings.ContainsAny(raw, " \t\r\n\x00") {
		return "", invalid
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", invalid
	}
	if u.User != nil {
		return "", errors.New("A webhook address cannot contain a username or password.")
	}
	if u.Fragment != "" {
		return "", invalid
	}
	host := u.Hostname()
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", invalid
		}
	}
	notHome := errors.New("Webhook addresses must be on your home network, such as http://192.168.1.20:8123/... or http://homeassistant.local:8123/..., so call details never leave your home.")
	if addr, err := netip.ParseAddr(host); err == nil {
		if !webhookAddressAllowed(addr) {
			return "", notHome
		}
		return u.String(), nil
	}
	if !mailHost.MatchString(host) || len(host) > 253 {
		return "", invalid
	}
	if lower := strings.ToLower(strings.TrimSuffix(host, ".")); lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return "", notHome
	}
	if lookup {
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if addrs, err := webhookResolve(lookupCtx, host); err == nil && len(addrs) > 0 {
			for _, addr := range addrs {
				if !webhookAddressAllowed(addr) {
					return "", notHome
				}
			}
		}
	}
	return u.String(), nil
}

// webhookHost is the part of an address that may be shown and logged: the
// host and port, never the path, which often holds a secret webhook ID.
func webhookHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "the webhook address"
	}
	return u.Host
}

// webhookEvent is what each webhook address receives for a call event, as
// JSON. The "ended" event has the same fields as the one webhook event before
// 1.0.22, plus event and call_id.
type webhookEvent struct {
	Event     string `json:"event"`            // "ringing", "answered", "ended" or "voicemail"
	CallID    string `json:"call_id"`          // the same in every event for one call
	Time      string `json:"time"`             // when it happened (for "ended", when the call ended), RFC 3339 in local time
	Direction string `json:"direction"`        // "incoming" or "outgoing"
	Caller    string `json:"caller"`           // name from the caller list, else the phone number
	Number    string `json:"number"`           // phone number with +, "" when unknown
	Name      string `json:"name"`             // name from the caller list, "" when there is none
	Line      string `json:"line"`             // the WhatsApp account's name in Ringmeow
	Result    string `json:"result,omitempty"` // "ended" only: as in Call history, such as "Answered"
	Duration  int    `json:"duration"`         // "ended" only: seconds from answering to hanging up, 0 if not answered
	Test      bool   `json:"test,omitempty"`
	// "voicemail" only: how many messages are new, and how many there are.
	NewMessages *int `json:"new_messages,omitempty"`
	Messages    *int `json:"messages,omitempty"`
}

func newWebhookEvent(entry callLogEntry, line string, zone *time.Location) webhookEvent {
	direction := "incoming"
	if entry.Outgoing {
		direction = "outgoing"
	}
	id := entry.ID
	if id == "" {
		id = newCallID()
	}
	return webhookEvent{Event: webhookEnded, CallID: id, Time: entry.At.In(zone).Format(time.RFC3339), Direction: direction, Caller: entry.Caller, Number: entry.Number, Name: entry.Name, Line: line, Result: entry.Outcome, Duration: entry.Seconds}
}

// newCallStartEvent is the "ringing" or "answered" event of an incoming call.
func newCallStartEvent(kind, id string, who caller, line string, at time.Time, zone *time.Location) webhookEvent {
	return webhookEvent{Event: kind, CallID: id, Time: at.In(zone).Format(time.RFC3339), Direction: "incoming", Caller: callerLabel(who), Number: callerNumber(who), Name: who.Username, Line: line}
}

// testWebhookEvent is the sample call "Send a test event" sends. The number
// is one set aside for drama and examples, so it never belongs to anyone.
func testWebhookEvent(now time.Time, zone *time.Location) webhookEvent {
	return webhookEvent{Event: webhookEnded, CallID: "test", Time: now.In(zone).Format(time.RFC3339), Direction: "incoming", Caller: "Test caller", Number: "+447700900123", Name: "Test caller", Line: "WhatsApp account 1", Result: callAnswered, Duration: 42, Test: true}
}

// webhookClient sends webhooks. It connects only to an address that was
// checked to be on the home network at the moment of connecting, so a host
// name cannot be pointed elsewhere after the check, and it never follows
// redirects.
func webhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: webhookTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if addr, err := netip.ParseAddr(host); err == nil {
				addrs = []netip.Addr{addr}
			} else if addrs, err = webhookResolve(ctx, host); err != nil {
				return nil, err
			}
			var last error = errWebhookNotHome
			for _, addr := range addrs {
				if !webhookAddressAllowed(addr) {
					return nil, errWebhookNotHome
				}
			}
			for _, addr := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
				last = err
			}
			return nil, last
		},
		TLSHandshakeTimeout:   webhookTimeout,
		ResponseHeaderTimeout: webhookTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       webhookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// postWebhook sends one event to one address once.
func postWebhook(ctx context.Context, client *http.Client, raw string, event webhookEvent) error {
	// Saved settings can come from a restored backup: check them again.
	if _, err := checkWebhookURL(ctx, raw, false); err != nil {
		return errWebhookNotHome
	}
	body, err := json.Marshal(event)
	if err != nil || len(body) > webhookMaxPayload {
		return errors.New("the call details could not be prepared")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Ringmeow/"+appVersion)
	resp, err := client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) && errors.Is(urlErr.Err, errWebhookNotHome) {
			return errWebhookNotHome
		}
		if errors.Is(err, errWebhookNotHome) {
			return errWebhookNotHome
		}
		return errors.New("no answer (is the device on, and the address and port right?)")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("it answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

// webhookSender sends call webhooks in the background, one at a time, so a
// slow or switched-off device never holds up a call or the Dashboard.
type webhookSender struct {
	queue    chan webhookJob
	client   *http.Client
	settings func() webhookSettings
	sleep    func(context.Context, time.Duration) bool
	skipped  atomic.Uint64 // calls skipped because the queue was full
}

// savedWebhook is how webhook settings are saved, in the settings and in
// backups. Ringmeow 1.0.22 and earlier read only URLs and send every call's
// end to them, so when Ended is unticked the addresses are saved as
// EventURLs, which those versions ignore: a backup restored into one of
// them then has the webhook turned off, never sending what was unticked.
type savedWebhook struct {
	URLs      []string `json:",omitempty"`
	EventURLs []string `json:",omitempty"` // when Ended is not sent; since 1.0.23
	Events    []string `json:",omitempty"`
}

func (w webhookSettings) MarshalJSON() ([]byte, error) {
	saved := savedWebhook{Events: w.Events}
	if w.sends(webhookEnded) {
		saved.URLs = w.URLs
	} else {
		saved.EventURLs = w.URLs
	}
	return json.Marshal(saved)
}

func (w *webhookSettings) UnmarshalJSON(data []byte) error {
	var saved savedWebhook
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	*w = webhookSettings{URLs: append(saved.URLs, saved.EventURLs...), Events: saved.Events}
	return nil
}

// webhookJob is one call event to send. urls are the addresses saved when
// the event happened: it is never sent to an address added afterwards.
type webhookJob struct {
	event          webhookEvent
	urls           []string
	generation     uint64
	kindGeneration uint64 // KindGenerations[kind] when the event happened
	// line, if set, gives the event's line name. The worker calls it, so for
	// "ended" events finding the name never holds up a call.
	line func() string
}

// eventKind is the kind of an event; events made before 1.0.22 are "ended".
func eventKind(event webhookEvent) string {
	if event.Event == "" {
		return webhookEnded
	}
	return event.Event
}

func newWebhookSender(settings func() webhookSettings) *webhookSender {
	return &webhookSender{
		queue:    make(chan webhookJob, webhookQueueSize),
		client:   webhookClient(),
		settings: settings,
		sleep: func(ctx context.Context, d time.Duration) bool {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-timer.C:
				return true
			}
		},
	}
}

// add queues an event for the addresses saved when the call happened. It
// never waits, not even to log: when the queue is full, because devices have
// not answered for a long time, the event is counted as skipped and the
// worker logs that.
func (s *webhookSender) add(event webhookEvent, saved webhookSettings) {
	s.addJob(event, saved, nil)
}

// addJob is add with the line's name found later by the worker, if line is set.
// It reports whether there was room.
func (s *webhookSender) addJob(event webhookEvent, saved webhookSettings, line func() string) bool {
	if s == nil || len(saved.URLs) == 0 {
		return false
	}
	select {
	case s.queue <- webhookJob{event: event, urls: append([]string(nil), saved.URLs...), generation: saved.Generation, kindGeneration: saved.KindGenerations[eventKind(event)], line: line}:
		return true
	default:
		s.skipped.Add(1)
		return false
	}
}

// callStart returns the bridge's callEvent for one line: it queues a
// "ringing" or "answered" event when that event is chosen, with the webhook
// settings and the line's name of that moment. It runs while the call is
// waiting, so it never waits for anything: neither state nor line may take
// a lock (webhookStateNow and lineTitles.now do not).
func (s *webhookSender) callStart(state func() webhookSettings, line func() string) func(kind, id string, who caller) {
	return func(kind, id string, who caller) {
		saved := state()
		if !saved.sends(kind) || len(saved.URLs) == 0 {
			return
		}
		title := line()
		s.addJob(newCallStartEvent(kind, id, who, "", time.Now(), time.Local), saved, func() string { return title })
	}
}

// reportSkipped logs how many calls were skipped since it last ran.
func (s *webhookSender) reportSkipped() {
	switch n := s.skipped.Swap(0); {
	case n == 1:
		log.Print("Call webhook: too many calls were waiting to be sent, so one was skipped.")
	case n > 1:
		log.Printf("Call webhook: too many calls were waiting to be sent, so %d were skipped.", n)
	}
}

// run sends queued events until ctx ends.
func (s *webhookSender) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.queue:
			s.send(ctx, job)
			s.reportSkipped()
		}
	}
}

// send names the job's line if that was left to the worker, then sends it
// to each of its addresses in turn.
func (s *webhookSender) send(ctx context.Context, job webhookJob) {
	if job.line != nil {
		job.event.Line = job.line()
	}
	for _, raw := range job.urls {
		s.deliver(ctx, raw, job)
	}
}

// stillWanted reports whether the job may still go to raw: the address is
// still saved, no address has been removed, nor the webhook turned off, and
// its kind of event has stayed ticked, since the event happened.
func (s *webhookSender) stillWanted(raw string, job webhookJob) bool {
	now := s.settings()
	kind := eventKind(job.event)
	return now.Generation == job.generation && slices.Contains(now.URLs, raw) && now.sends(kind) && now.KindGenerations[kind] == job.kindGeneration
}

// deliver tries one address up to webhookTries times. Before every try it
// checks the job is still wanted, so removing an address or turning the
// webhook off stops calls waiting to be sent and their retries for good.
func (s *webhookSender) deliver(ctx context.Context, raw string, job webhookJob) {
	event := job.event
	for try := 1; ; try++ {
		if !s.stillWanted(raw, job) {
			return
		}
		sendCtx, cancel := context.WithTimeout(ctx, webhookTimeout)
		err := postWebhook(sendCtx, s.client, raw, event)
		cancel()
		if err == nil {
			return
		}
		if errors.Is(err, errWebhookNotHome) {
			log.Printf("Call webhook to %s was not sent: the address is not on the home network.", webhookHost(raw))
			return
		}
		if try >= webhookTries {
			log.Printf("Call webhook to %s failed after %d tries: %v", webhookHost(raw), try, err)
			return
		}
		if !s.sleep(ctx, webhookRetryDelays[try-1]) {
			return
		}
	}
}

// saveWebhook stores new webhook addresses after checking the admin password,
// keeping the chosen events.
func (p *adminPasswords) saveWebhook(ctx context.Context, text, admin string) error {
	return p.saveWebhookSettings(ctx, text, nil, true, admin)
}

// saveWebhookSettings stores new webhook addresses and, unless keepEvents,
// the call events ticked, after checking the admin password.
func (p *adminPasswords) saveWebhookSettings(ctx context.Context, text string, chosen []string, keepEvents bool, admin string) error {
	// Check the password before looking up any address.
	p.mu.RLock()
	ok := p.values.matchesAdmin(admin)
	p.mu.RUnlock()
	if !ok {
		return errors.New("The current admin password is incorrect.")
	}
	var events []string
	if !keepEvents {
		var err error
		if events, err = parseWebhookEvents(chosen); err != nil {
			return err
		}
		if len(chosen) == 0 && strings.TrimSpace(text) != "" {
			return errors.New("Choose at least one call event to send.")
		}
	}
	urls, err := parseWebhookURLs(ctx, text)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	if keepEvents {
		events = p.values.Webhook.Events
	}
	next := p.values
	next.Webhook = webhookSettings{URLs: urls, Events: events}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the webhook settings.")
	}
	p.noteWebhookChange(next.Webhook)
	p.values = next
	p.publishWebhookState()
	return nil
}

// noteWebhookChange is called with p.mu held just before the saved webhook
// settings become next: it moves the generations on for what is removed.
func (p *adminPasswords) noteWebhookChange(next webhookSettings) {
	p.noteWebhookURLs(next.URLs)
	for _, kind := range webhookEventKinds {
		if p.values.Webhook.sends(kind) && !next.sends(kind) {
			if p.webhookKindGenerations == nil {
				p.webhookKindGenerations = map[string]uint64{}
			}
			p.webhookKindGenerations[kind]++
		}
	}
}

// noteWebhookURLs is called with p.mu held just before the saved addresses
// become urls. If any saved address is being removed (turning the webhook
// off removes them all), the generation goes up, which stops every call still
// waiting to be sent, for good.
func (p *adminPasswords) noteWebhookURLs(urls []string) {
	for _, old := range p.values.Webhook.URLs {
		if !slices.Contains(urls, old) {
			p.webhookGeneration++
			return
		}
	}
}

// publishWebhookState is called with p.mu held (or before p is shared)
// whenever the webhook settings or generations change: it replaces the copy
// webhookStateNow reads.
func (p *adminPasswords) publishWebhookState() {
	now := p.webhookStateLocked()
	p.webhookNow.Store(&now)
}

// webhookStateNow is webhookState without waiting for p.mu, which a save
// can hold for seconds, for a call that must never wait. Until p has been
// loaded, there is no webhook.
func (p *adminPasswords) webhookStateNow() webhookSettings {
	if now := p.webhookNow.Load(); now != nil {
		return *now
	}
	return webhookSettings{}
}

// webhookState is the saved webhook settings with the current generations.
func (p *adminPasswords) webhookState() webhookSettings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.webhookStateLocked()
}

// webhookStateLocked is webhookState for a caller that holds p.mu.
func (p *adminPasswords) webhookStateLocked() webhookSettings {
	return webhookSettings{URLs: append([]string(nil), p.values.Webhook.URLs...), Events: append([]string(nil), p.values.Webhook.Events...), Generation: p.webhookGeneration, KindGenerations: maps.Clone(p.webhookKindGenerations)}
}

// testWebhooks sends the sample call once to each saved address and says what
// happened to each.
func testWebhooks(ctx context.Context, client *http.Client, urls []string, now time.Time) (string, bool) {
	if len(urls) == 0 {
		return "Enter at least one webhook address before sending a test event.", false
	}
	event := testWebhookEvent(now, time.Local)
	var results []string
	ok := true
	for _, raw := range urls {
		sendCtx, cancel := context.WithTimeout(ctx, webhookTimeout)
		err := postWebhook(sendCtx, client, raw, event)
		cancel()
		switch {
		case err == nil:
			results = append(results, "Test event sent to "+webhookHost(raw)+".")
		case errors.Is(err, errWebhookNotHome):
			ok = false
			results = append(results, "Not sent to "+webhookHost(raw)+": it is not on your home network.")
		default:
			ok = false
			results = append(results, "Could not send to "+webhookHost(raw)+": "+err.Error()+".")
		}
	}
	return strings.Join(results, " "), ok
}

// lineTitles holds each WhatsApp account's name, as callLineTitle gives it,
// ready to read without waiting for anything, so a call event can carry the
// name of its line at that moment. refresh publishes the names again; it is
// called at start-up (a restored backup always starts Ringmeow again) and
// whenever an account is added, replaced, removed, paired or renamed.
type lineTitles struct {
	accounts *whatsappAccounts
	settings func() passwordValues
	mu       sync.Mutex // one refresh at a time, so an older one never wins
	titles   atomic.Pointer[map[*pairing]string]
	byID     atomic.Pointer[map[string]string] // the same names, by SIP identity
}

func (l *lineTitles) refresh() {
	l.mu.Lock()
	defer l.mu.Unlock()
	settings := l.settings()
	titles := make(map[*pairing]string)
	byID := make(map[string]string)
	for i, pair := range l.accounts.list() {
		title := accountTitle(accountStatus{Number: i + 1, FriendlyName: settings.AccountNames[pair.sipIdentity()]})
		titles[pair] = title
		// The first account with this identity, as callLineTitle picks it:
		// a revoked account still listed must not take over its name.
		if _, seen := byID[pair.sipIdentity()]; !seen {
			byID[pair.sipIdentity()] = title
		}
	}
	l.titles.Store(&titles)
	l.byID.Store(&byID)
}

// forAccount is the name of the line with SIP identity id as last
// published. It never waits.
func (l *lineTitles) forAccount(id string) string {
	if titles := l.byID.Load(); titles != nil {
		if title, ok := (*titles)[id]; ok {
			return title
		}
	}
	return "Removed account"
}

// now is the name of pair's line as last published. It never waits.
func (l *lineTitles) now(pair *pairing) string {
	if titles := l.titles.Load(); titles != nil {
		if title, ok := (*titles)[pair]; ok {
			return title
		}
	}
	return "Removed account"
}

// callLineTitle is the name of a call's WhatsApp account as the Dashboard
// shows it in Call history.
func callLineTitle(accounts *whatsappAccounts, settings passwordValues, identity string) string {
	if accounts != nil {
		for i, pair := range accounts.list() {
			if pair.sipIdentity() == identity {
				return accountTitle(accountStatus{Number: i + 1, FriendlyName: settings.AccountNames[identity]})
			}
		}
	}
	return "Removed account"
}
