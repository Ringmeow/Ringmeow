package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// allowLoopbackWebhooks lets a test send webhooks to its own test server on
// 127.0.0.1, which real Ringmeow refuses.
func allowLoopbackWebhooks(t *testing.T) {
	t.Helper()
	allowed := webhookAddressAllowed
	webhookAddressAllowed = func(addr netip.Addr) bool { return addr.Unmap().IsLoopback() || allowed(addr) }
	t.Cleanup(func() { webhookAddressAllowed = allowed })
}

func fakeWebhookResolve(t *testing.T, names map[string][]netip.Addr) {
	t.Helper()
	resolve := webhookResolve
	webhookResolve = func(_ context.Context, host string) ([]netip.Addr, error) {
		if addrs, ok := names[host]; ok {
			return addrs, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() { webhookResolve = resolve })
}

func TestWebhookAddressesStayOnTheHomeNetwork(t *testing.T) {
	fakeWebhookResolve(t, map[string][]netip.Addr{
		"homeassistant.local": {netip.MustParseAddr("192.168.1.20")},
		"example.com":         {netip.MustParseAddr("93.184.215.14")},
		"mixed.lan":           {netip.MustParseAddr("192.168.1.21"), netip.MustParseAddr("8.8.8.8")},
	})
	good := []string{
		"http://192.168.1.20:8123/api/webhook/ringmeow",
		"https://10.0.0.5/hook",
		"http://172.16.4.1/hook?x=1",
		"http://[fd00::20]:8123/api/webhook/abc",
		"http://homeassistant.local:8123/api/webhook/ringmeow",
		"http://nodered.lan:1880/calls", // cannot be found now: may be switched off
	}
	for _, raw := range good {
		if got, err := parseWebhookURLs(t.Context(), raw); err != nil || len(got) != 1 {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
	bad := []string{
		"http://8.8.8.8/hook",
		"https://example.com/hook",
		"http://mixed.lan/hook",
		"http://127.0.0.1:8080/hook",
		"http://localhost/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://100.64.0.1/hook",
		"http://[::1]/hook",
		"http://[fe80::1]/hook",
		"http://0.0.0.0/hook",
		"ftp://192.168.1.20/hook",
		"192.168.1.20/hook",
		"http://user:secret@192.168.1.20/hook",
		"http://192.168.1.20:99999/hook",
		"http://192.168.1.20/hook#part",
		"http://192.168.1.20/" + strings.Repeat("a", maxWebhookURL),
	}
	for _, raw := range bad {
		if got, err := parseWebhookURLs(t.Context(), raw); err == nil {
			t.Errorf("%s accepted as %v", raw, got)
		}
	}
	if got, err := parseWebhookURLs(t.Context(), " \n\n "); err != nil || got != nil {
		t.Fatalf("an empty box must turn the webhook off, got %v %v", got, err)
	}
	four := "http://192.168.1.1/a\nhttp://192.168.1.2/b\r\nhttp://192.168.1.3/c\nhttp://192.168.1.4/d"
	if _, err := parseWebhookURLs(t.Context(), four); err == nil {
		t.Fatal("more than three addresses accepted")
	}
	three, err := parseWebhookURLs(t.Context(), "  http://192.168.1.1/a \r\n\nhttp://192.168.1.2/b\nhttp://192.168.1.3/c\n")
	if err != nil || len(three) != 3 || three[0] != "http://192.168.1.1/a" {
		t.Fatalf("three addresses: %v %v", three, err)
	}
}

func TestWebhookPostsTheCallAsJSON(t *testing.T) {
	allowLoopbackWebhooks(t)
	var got webhookEvent
	var contentType, method string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, contentType = r.Method, r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
	}))
	defer server.Close()
	zone := time.FixedZone("GMT", 0)
	entry := callLogEntry{At: time.Date(2026, 12, 24, 17, 49, 0, 0, time.UTC), Account: "441", Caller: "Mum", Outcome: callAnswered, Number: "+447700900100", Name: "Mum", Seconds: 75, ID: "call-1"}
	event := newWebhookEvent(entry, "Home", zone)
	if err := postWebhook(t.Context(), webhookClient(), server.URL+"/api/webhook/secret-id", event); err != nil {
		t.Fatal(err)
	}
	want := webhookEvent{Event: webhookEnded, CallID: "call-1", Time: "2026-12-24T17:49:00Z", Direction: "incoming", Caller: "Mum", Number: "+447700900100", Name: "Mum", Line: "Home", Result: callAnswered, Duration: 75}
	if method != http.MethodPost || contentType != "application/json" || got != want {
		t.Fatalf("%s %s %+v", method, contentType, got)
	}
	entry.Outgoing = true
	if newWebhookEvent(entry, "Home", zone).Direction != "outgoing" {
		t.Fatal("outgoing calls must say outgoing")
	}
	test := testWebhookEvent(entry.At, zone)
	if !test.Test || test.Number != "+447700900123" || test.Duration == 0 {
		t.Fatalf("test event %+v", test)
	}
	raw, _ := json.Marshal(event)
	if strings.Contains(string(raw), `"test"`) {
		t.Fatal("a real call must not carry the test field")
	}
}

func TestWebhookRefusesRedirectsErrorsAndRebinding(t *testing.T) {
	allowLoopbackWebhooks(t)
	redirect := httptest.NewServer(http.RedirectHandler("http://8.8.8.8/elsewhere", http.StatusFound))
	defer redirect.Close()
	if err := postWebhook(t.Context(), webhookClient(), redirect.URL, webhookEvent{}); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("a redirect must not be followed or counted as sent: %v", err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer failing.Close()
	if err := postWebhook(t.Context(), webhookClient(), failing.URL, webhookEvent{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("an error answer must fail: %v", err)
	}
	// The name pointed to the home network when it was saved, but now points
	// to the internet: nothing is sent.
	fakeWebhookResolve(t, map[string][]netip.Addr{"homeassistant.local": {netip.MustParseAddr("93.184.215.14")}})
	if err := postWebhook(t.Context(), webhookClient(), "http://homeassistant.local:8123/api/webhook/x", webhookEvent{}); !errors.Is(err, errWebhookNotHome) {
		t.Fatalf("a name that now points to the internet must be refused: %v", err)
	}
	// An address from a restored backup is checked again before sending.
	if err := postWebhook(t.Context(), webhookClient(), "http://8.8.8.8/hook", webhookEvent{}); !errors.Is(err, errWebhookNotHome) {
		t.Fatalf("a saved internet address must be refused: %v", err)
	}
}

func TestWebhookSenderRetriesAndNeverLogsTheSecretPath(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	tries := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		tries++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	secret := server.URL + "/api/webhook/very-secret-webhook-id"
	s := newWebhookSender(func() webhookSettings { return webhookSettings{URLs: []string{secret}} })
	var pauses []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) bool { pauses = append(pauses, d); return true }
	s.deliver(t.Context(), secret, webhookJob{event: webhookEvent{Caller: "Mum"}})
	if tries != webhookTries || len(pauses) != webhookTries-1 {
		t.Fatalf("%d tries, pauses %v", tries, pauses)
	}
	if strings.Contains(logged.String(), "very-secret-webhook-id") || !strings.Contains(logged.String(), webhookHost(secret)) || !strings.Contains(logged.String(), "503") {
		t.Fatalf("log: %q", logged.String())
	}
}

func TestWebhookQueueNeverWaits(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	off := newWebhookSender(func() webhookSettings { return webhookSettings{} })
	off.add(webhookEvent{}, off.settings())
	if len(off.queue) != 0 {
		t.Fatal("nothing must be queued while the webhook is off")
	}
	s := newWebhookSender(func() webhookSettings { return webhookSettings{URLs: []string{"http://192.168.1.20/hook"}} })
	done := make(chan struct{})
	go func() {
		for range webhookQueueSize + 5 {
			s.add(webhookEvent{}, s.settings())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("adding a call waited for the queue")
	}
	// Adding never logs (logging could wait); the worker reports skips later.
	if len(s.queue) != webhookQueueSize || s.skipped.Load() != 5 || logged.Len() != 0 {
		t.Fatalf("queue %d, skipped %d, log %q", len(s.queue), s.skipped.Load(), logged.String())
	}
	s.reportSkipped()
	if !strings.Contains(logged.String(), "so 5 were skipped") || s.skipped.Load() != 0 {
		t.Fatalf("log %q", logged.String())
	}
}

func TestSavedCallsGoToTheWebhookAndSettingsPersist(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("d4", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for webhook test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for webhook test")
	if err != nil {
		t.Fatal(err)
	}
	// The password is checked before any address, so a wrong password is
	// reported even for an address that would be refused (or looked up).
	if err := p.saveWebhook(t.Context(), "http://8.8.8.8/hook", "wrong admin password"); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("wrong password with a bad address = %v", err)
	}
	if p.saveWebhook(t.Context(), "http://192.168.1.20:8123/api/webhook/x", "wrong admin password") == nil {
		t.Fatal("webhook saved without the admin password")
	}
	if p.saveWebhook(t.Context(), "http://8.8.8.8/hook", admin) == nil {
		t.Fatal("an internet address was saved")
	}
	if err := p.saveWebhook(t.Context(), "http://192.168.1.20:8123/api/webhook/x\n", admin); err != nil {
		t.Fatal(err)
	}
	restored, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil || len(restored.snapshot().Webhook.URLs) != 1 {
		t.Fatal("webhook addresses were not kept in the encrypted database")
	}
	var seen []callLogEntry
	var addresses []webhookSettings
	restored.onCall = func(entry callLogEntry, saved webhookSettings, _ alertSettings) {
		seen, addresses = append(seen, entry), append(addresses, saved)
	}
	if err := restored.noteCall(t.Context(), callLogEntry{At: time.Now(), Account: "441", Caller: "Mum", Outcome: callAnswered}); err != nil {
		t.Fatal(err)
	}
	// The addresses come with the call, read when it was recorded.
	if len(seen) != 1 || seen[0].Caller != "Mum" || len(addresses[0].URLs) != 1 || addresses[0].URLs[0] != "http://192.168.1.20:8123/api/webhook/x" {
		t.Fatalf("webhook saw %v with %v", seen, addresses)
	}
	before := restored.webhookState().Generation
	if err := restored.saveWebhook(t.Context(), "http://192.168.1.20:8123/api/webhook/x\nhttp://192.168.1.21/hook", admin); err != nil || restored.webhookState().Generation != before {
		t.Fatal("adding an address must not cancel waiting calls")
	}
	if err := restored.saveWebhook(t.Context(), "", admin); err != nil || restored.snapshot().Webhook.URLs != nil {
		t.Fatal("an empty box must turn the webhook off")
	}
	if restored.webhookState().Generation == before {
		t.Fatal("turning the webhook off must cancel waiting calls")
	}
	// A call that could not be saved to Call history is not sent either.
	if err := restored.saveWebhook(t.Context(), "http://192.168.1.20:8123/api/webhook/x", admin); err != nil {
		t.Fatal(err)
	}
	seen = nil
	db.Close()
	if restored.noteCall(t.Context(), callLogEntry{At: time.Now(), Account: "441", Caller: "Unsaved", Outcome: callAnswered}) == nil {
		t.Fatal("saving the call should have failed with the database closed")
	}
	if len(seen) != 0 {
		t.Fatalf("an unsaved call went to the webhook: %v", seen)
	}
}

func TestTestWebhooksReportsEachAddressWithoutItsPath(t *testing.T) {
	allowLoopbackWebhooks(t)
	var got webhookEvent
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
	}))
	defer server.Close()
	message, ok := testWebhooks(t.Context(), webhookClient(), []string{server.URL + "/api/webhook/secret", "http://8.8.8.8/hook"}, time.Now())
	if ok || !got.Test || !strings.Contains(message, "Test event sent to "+webhookHost(server.URL)) || !strings.Contains(message, "not on your home network") || strings.Contains(message, "secret") {
		t.Fatalf("%v %q %+v", ok, message, got)
	}
	if _, ok := testWebhooks(t.Context(), webhookClient(), nil, time.Now()); ok {
		t.Fatal("a test with no address must fail")
	}
}

func TestDashboardWebhookSection(t *testing.T) {
	var buf bytes.Buffer
	view := dashboardView{Version: "1.0.20-1", DNDOverview: "Off", WebhookURLs: "http://192.168.1.20:8123/api/webhook/a\nhttp://192.168.1.21/b"}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{`data-dashboard-view="webhook"`, `<a href="#webhook">`, `<form class="add" action="/webhook" method="post">`, `name="webhook-urls"`, ">http://192.168.1.20:8123/api/webhook/a\nhttp://192.168.1.21/b</textarea>", `value="test"`} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
	if dashboardSection("/webhook", "") != "webhook" {
		t.Fatal("webhook form results must return to the webhook page")
	}
}

// A call is sent only to the addresses saved when it happened, and only
// while they are still saved: switching from /old to /new before the queue
// runs sends it nowhere, never to /new.
func TestWebhookCallsStayWithTheAddressesSavedAtTheTime(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
	}))
	defer server.Close()
	var settingsMu sync.Mutex
	saved := webhookSettings{URLs: []string{server.URL + "/old"}}
	s := newWebhookSender(func() webhookSettings { settingsMu.Lock(); defer settingsMu.Unlock(); return saved })
	s.add(webhookEvent{Caller: "before the change"}, s.settings())
	settingsMu.Lock()
	saved = webhookSettings{URLs: []string{server.URL + "/new"}}
	settingsMu.Unlock()
	s.add(webhookEvent{Caller: "after the change"}, s.settings())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go s.run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(paths)
		mu.Unlock()
		if n >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "/new" {
		t.Fatalf("sent to %v, want only the call made after the change, to /new", paths)
	}

	// Turning the webhook off stops calls still waiting to be sent.
	settingsMu.Lock()
	saved = webhookSettings{URLs: []string{server.URL + "/new"}}
	settingsMu.Unlock()
	off := newWebhookSender(func() webhookSettings { settingsMu.Lock(); defer settingsMu.Unlock(); return saved })
	off.add(webhookEvent{}, off.settings())
	settingsMu.Lock()
	saved = webhookSettings{}
	settingsMu.Unlock()
	job := <-off.queue
	for _, raw := range job.urls {
		off.deliver(t.Context(), raw, job)
	}
	if len(paths) != 1 {
		t.Fatalf("a call was sent after the webhook was turned off: %v", paths)
	}
}

// Removing an address during the pause between tries stops the retries.
func TestWebhookRetriesStopWhenTheAddressIsRemoved(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	tries := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		tries++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	raw := server.URL + "/hook"
	var settingsMu sync.Mutex
	saved := webhookSettings{URLs: []string{raw}}
	s := newWebhookSender(func() webhookSettings { settingsMu.Lock(); defer settingsMu.Unlock(); return saved })
	s.sleep = func(context.Context, time.Duration) bool {
		settingsMu.Lock()
		saved = webhookSettings{URLs: []string{server.URL + "/another"}}
		settingsMu.Unlock()
		return true
	}
	s.deliver(t.Context(), raw, webhookJob{})
	if tries != 1 {
		t.Fatalf("%d tries after the address was removed, want 1", tries)
	}
}

// A call waiting while the webhook is turned off is never sent, even if the
// same address is saved again before the worker reaches it.
func TestWebhookCallsStayCancelledWhenTheAddressComesBack(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer server.Close()
	raw := server.URL + "/hook"
	p := &adminPasswords{values: passwordValues{Webhook: webhookSettings{URLs: []string{raw}}}}
	s := newWebhookSender(p.webhookState)
	s.add(webhookEvent{Caller: "waiting"}, p.webhookState())
	save := func(urls []string) { // what saveWebhook does once the settings are stored
		p.mu.Lock()
		defer p.mu.Unlock()
		p.noteWebhookURLs(urls)
		p.values.Webhook.URLs = urls
	}
	save(nil)           // turned off
	save([]string{raw}) // and the same address saved again
	job := <-s.queue
	for _, u := range job.urls {
		s.deliver(t.Context(), u, job)
	}
	s.add(webhookEvent{Caller: "new"}, p.webhookState())
	job = <-s.queue
	for _, u := range job.urls {
		s.deliver(t.Context(), u, job)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("%d sends, want only the call made after the address came back", hits)
	}
}
