package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// webhookSettings hold the optional addresses that get each finished call,
// for home automation such as Home Assistant, ioBroker or Node-RED. They are
// kept with the other settings in the encrypted database. An address often
// holds a secret webhook ID, so it is never written to the log.
type webhookSettings struct {
	URLs []string `json:",omitempty"`
	// Generation goes up whenever a saved address is removed or the webhook
	// is turned off. A waiting call remembers it, so it is never sent once
	// that has happened, even if the address is added back. Not saved.
	Generation uint64 `json:"-"`
}

const (
	maxWebhooks       = 3
	maxWebhookURL     = 500
	webhookTimeout    = 5 * time.Second
	webhookQueueSize  = 50
	webhookTries      = 3
	webhookMaxPayload = 4096
)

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

// webhookEvent is what each webhook address receives for a call, as JSON.
type webhookEvent struct {
	Time      string `json:"time"`      // when the call ended, RFC 3339 in local time
	Direction string `json:"direction"` // "incoming" or "outgoing"
	Caller    string `json:"caller"`    // name from the caller list, else the phone number
	Number    string `json:"number"`    // phone number with +, "" when unknown
	Name      string `json:"name"`      // name from the caller list, "" when there is none
	Line      string `json:"line"`      // the WhatsApp account's name in Ringmeow
	Result    string `json:"result"`    // as in Call history, such as "Answered"
	Duration  int    `json:"duration"`  // seconds from answering to hanging up, 0 if not answered
	Test      bool   `json:"test,omitempty"`
}

func newWebhookEvent(entry callLogEntry, line string, zone *time.Location) webhookEvent {
	direction := "incoming"
	if entry.Outgoing {
		direction = "outgoing"
	}
	return webhookEvent{Time: entry.At.In(zone).Format(time.RFC3339), Direction: direction, Caller: entry.Caller, Number: entry.Number, Name: entry.Name, Line: line, Result: entry.Outcome, Duration: entry.Seconds}
}

// testWebhookEvent is the sample call "Send a test event" sends. The number
// is one set aside for drama and examples, so it never belongs to anyone.
func testWebhookEvent(now time.Time, zone *time.Location) webhookEvent {
	return webhookEvent{Time: now.In(zone).Format(time.RFC3339), Direction: "incoming", Caller: "Test caller", Number: "+447700900123", Name: "Test caller", Line: "WhatsApp account 1", Result: callAnswered, Duration: 42, Test: true}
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

// webhookJob is one call to send. urls are the addresses saved when the call
// happened: a call is never sent to an address added afterwards.
type webhookJob struct {
	event      webhookEvent
	urls       []string
	generation uint64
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
	if s == nil || len(saved.URLs) == 0 {
		return
	}
	select {
	case s.queue <- webhookJob{event: event, urls: append([]string(nil), saved.URLs...), generation: saved.Generation}:
	default:
		s.skipped.Add(1)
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
			for _, raw := range job.urls {
				s.deliver(ctx, raw, job)
			}
			s.reportSkipped()
		}
	}
}

// stillWanted reports whether the job may still go to raw: the address is
// still saved and no address has been removed, nor the webhook turned off,
// since the call happened.
func (s *webhookSender) stillWanted(raw string, job webhookJob) bool {
	now := s.settings()
	return now.Generation == job.generation && slices.Contains(now.URLs, raw)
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

// saveWebhook stores new webhook addresses after checking the admin password.
func (p *adminPasswords) saveWebhook(ctx context.Context, text, admin string) error {
	// Check the password before looking up any address.
	p.mu.RLock()
	ok := p.values.matchesAdmin(admin)
	p.mu.RUnlock()
	if !ok {
		return errors.New("The current admin password is incorrect.")
	}
	urls, err := parseWebhookURLs(ctx, text)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	next := p.values
	next.Webhook = webhookSettings{URLs: urls}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the webhook settings.")
	}
	p.noteWebhookURLs(urls)
	p.values = next
	return nil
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

// webhookState is the saved webhook addresses with the current generation.
func (p *adminPasswords) webhookState() webhookSettings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return webhookSettings{URLs: append([]string(nil), p.values.Webhook.URLs...), Generation: p.webhookGeneration}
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
