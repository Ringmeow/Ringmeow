package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Settings saved before 1.0.22 have no Events: they keep sending only the
// end of each call, in the same format plus event and call_id.
func TestWebhookSettingsFromBefore1022SendOnlyTheEnd(t *testing.T) {
	var old struct{ Webhook webhookSettings }
	if err := json.Unmarshal([]byte(`{"Webhook":{"URLs":["http://192.168.1.20:8123/api/webhook/x"]}}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.Webhook.sends(webhookEnded) || old.Webhook.sends(webhookRinging) || old.Webhook.sends(webhookAnswered) {
		t.Fatalf("old settings send %+v", old.Webhook)
	}
	// Only "ended" is saved as none, so a backup reads the same in 1.0.21.
	raw, _ := json.Marshal(webhookSettings{URLs: []string{"http://192.168.1.20/hook"}})
	if strings.Contains(string(raw), "Events") {
		t.Fatalf("ended-only settings saved as %s", raw)
	}
	// The end-of-call event keeps every field it had in 1.0.21, same values.
	entry := callLogEntry{At: time.Date(2026, 12, 24, 17, 49, 0, 0, time.UTC), Caller: "Mum", Outcome: callNotAnswered, Number: "+447700900100", Name: "Mum"}
	var fields map[string]any
	body, _ := json.Marshal(newWebhookEvent(entry, "Home", time.UTC))
	_ = json.Unmarshal(body, &fields)
	for key, want := range map[string]any{"time": "2026-12-24T17:49:00Z", "direction": "incoming", "caller": "Mum", "number": "+447700900100", "name": "Mum", "line": "Home", "result": callNotAnswered, "duration": float64(0), "event": "ended"} {
		if fields[key] != want {
			t.Fatalf("%s = %v, want %v (in %s)", key, fields[key], want, body)
		}
	}
	if id, _ := fields["call_id"].(string); len(id) < 20 {
		t.Fatalf("an ended event without a call ID gets a new one, got %q", id)
	}
}

func TestWebhookEventChoices(t *testing.T) {
	for _, c := range []struct {
		chosen []string
		want   []string
		bad    bool
	}{
		{chosen: []string{"ended"}, want: nil},
		{chosen: []string{"ended", "ringing"}, want: []string{"ringing", "ended"}},
		{chosen: []string{"answered", "ringing", "ended", "ringing"}, want: []string{"ringing", "answered", "ended"}},
		{chosen: []string{"ringing"}, want: []string{"ringing"}},
		{chosen: []string{"ringing", "hacked"}, bad: true},
	} {
		got, err := parseWebhookEvents(c.chosen)
		if (err != nil) != c.bad || !slices.Equal(got, c.want) {
			t.Fatalf("%v: %v %v", c.chosen, got, err)
		}
	}
	ringingOnly := webhookSettings{Events: []string{webhookRinging}}
	if !ringingOnly.sends(webhookRinging) || ringingOnly.sends(webhookEnded) || ringingOnly.sends(webhookAnswered) {
		t.Fatal("only the chosen events may be sent")
	}
}

func TestWebhookEventChoicesAreSaved(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("d5", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for webhook events test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for webhook events test")
	if err != nil {
		t.Fatal(err)
	}
	hook := "http://192.168.1.20:8123/api/webhook/x"
	if err := p.saveWebhookSettings(t.Context(), hook, []string{"ringing", "ended"}, false, "wrong admin password"); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("wrong password = %v", err)
	}
	if err := p.saveWebhookSettings(t.Context(), hook, nil, false, admin); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Fatalf("no events ticked = %v", err)
	}
	if err := p.saveWebhookSettings(t.Context(), hook, []string{"ringing", "bogus"}, false, admin); err == nil {
		t.Fatal("an unknown event was saved")
	}
	if err := p.saveWebhookSettings(t.Context(), hook, []string{"ended", "ringing"}, false, admin); err != nil {
		t.Fatal(err)
	}
	restored, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil || !slices.Equal(restored.snapshot().Webhook.Events, []string{"ringing", "ended"}) {
		t.Fatalf("events not kept: %v %v", restored.snapshot().Webhook, err)
	}
	// A Dashboard page from before 1.0.22 has no event boxes: keep the events.
	if err := restored.saveWebhook(t.Context(), hook+"\nhttp://192.168.1.21/hook", admin); err != nil || !slices.Equal(restored.webhookState().Events, []string{"ringing", "ended"}) {
		t.Fatalf("old form changed the events: %v %v", restored.webhookState(), err)
	}
	// Turning the webhook off needs no event ticked.
	if err := restored.saveWebhookSettings(t.Context(), "", nil, false, admin); err != nil || restored.snapshot().Webhook.URLs != nil {
		t.Fatalf("turning off = %v", err)
	}
	// The end of a call comes with the same call ID and the events chosen.
	if err := restored.saveWebhookSettings(t.Context(), hook, []string{"answered"}, false, admin); err != nil {
		t.Fatal(err)
	}
	var got []webhookSettings
	var ids []string
	restored.onCall = func(entry callLogEntry, saved webhookSettings, _ alertSettings) {
		got, ids = append(got, saved), append(ids, entry.ID)
	}
	if err := restored.noteCall(t.Context(), callLogEntry{At: time.Now(), Caller: "Mum", Outcome: callAnswered, ID: "call-7"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || ids[0] != "call-7" || got[0].sends(webhookEnded) || !got[0].sends(webhookAnswered) {
		t.Fatalf("onCall got %v %v", got, ids)
	}
	if strings.Contains(mustJSON(t, restored.snapshot().RecentCalls), "call-7") {
		t.Fatal("the call ID must not be stored in Call history")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The whole flow as the bridge drives it: ringing and answered are queued
// at once with one call ID, the end follows with the same ID, and only the
// chosen events go out, in order.
func TestWebhookRingingAnsweredAndEndedShareTheCallID(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	var got []webhookEvent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var event webhookEvent
		if err := json.Unmarshal(body, &event); err != nil || strings.Contains(string(body), `"result"`) != (event.Event == webhookEnded) {
			t.Errorf("event %s: %v", body, err)
		}
		mu.Lock()
		got = append(got, event)
		mu.Unlock()
	}))
	defer server.Close()
	hook := server.URL + "/api/webhook/secret"
	settings := webhookSettings{URLs: []string{hook}, Events: []string{webhookRinging, webhookAnswered, webhookEnded}}
	s := newWebhookSender(func() webhookSettings { return settings })
	start := s.callStart(func() webhookSettings { return settings }, func() string { return "Home" })
	mum := caller{Username: "Mum", Phone: "447700900100"}
	id := newCallID()
	start(webhookRinging, id, mum)
	start(webhookAnswered, id, mum)
	s.add(newWebhookEvent(callLogEntry{At: time.Now(), Caller: "Mum", Number: "+447700900100", Name: "Mum", Outcome: callAnswered, Seconds: 12, ID: id}, "Home", time.Local), settings)
	// A device that fails would be retried after real pauses: fail at once.
	s.sleep = func(context.Context, time.Duration) bool { t.Error("a webhook was retried"); return false }
	sent := func() []webhookEvent { mu.Lock(); defer mu.Unlock(); return slices.Clone(got) }
	for range 3 {
		s.send(t.Context(), <-s.queue)
	}
	events := sent()
	if len(events) != 3 || events[0].Event != webhookRinging || events[1].Event != webhookAnswered || events[2].Event != webhookEnded {
		t.Fatalf("events %+v", events)
	}
	for _, event := range events {
		if event.CallID != id || event.Caller != "Mum" || event.Number != "+447700900100" || event.Name != "Mum" || event.Line != "Home" || event.Direction != "incoming" || event.Time == "" {
			t.Fatalf("event %+v", event)
		}
	}
	if events[2].Duration != 12 || events[2].Result != callAnswered || events[0].Duration != 0 {
		t.Fatalf("durations %+v", events)
	}
	// Events not chosen are not queued at all.
	settings.Events = []string{webhookEnded}
	start(webhookRinging, newCallID(), mum)
	if len(s.queue) != 0 {
		t.Fatal("ringing was queued although only ended is chosen")
	}
	// An event already waiting is dropped once its kind is unticked.
	settings.Events = []string{webhookRinging}
	start(webhookRinging, newCallID(), mum)
	settings.Events = nil
	s.deliver(t.Context(), hook, <-s.queue)
	if len(sent()) != 3 {
		t.Fatal("a waiting ringing event was sent after ringing was unticked")
	}
}

// Ringing must never wait for the network, even when the device hangs.
func TestWebhookRingingNeverHoldsUpTheCall(t *testing.T) {
	settings := webhookSettings{URLs: []string{"http://192.168.1.20:8123/api/webhook/x"}, Events: []string{webhookRinging, webhookAnswered}}
	s := newWebhookSender(func() webhookSettings { return settings })
	// A device that never answers: every send waits until it is cancelled.
	s.client = &http.Client{Transport: hangingTransport{}}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { s.run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	start := s.callStart(func() webhookSettings { return settings }, func() string { return "Home" })
	began := time.Now()
	for range webhookQueueSize + 10 {
		id := newCallID()
		start(webhookRinging, id, caller{Phone: "447700900100"})
		start(webhookAnswered, id, caller{Phone: "447700900100"})
	}
	if waited := time.Since(began); waited > time.Second {
		t.Fatalf("queueing call events waited %v for a device that does not answer", waited)
	}
}

type hangingTransport struct{}

func (hangingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestDashboardWebhookEventBoxes(t *testing.T) {
	render := func(view dashboardView) string {
		var buf strings.Builder
		if err := dashboardTemplate.Execute(&buf, view); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	html := render(dashboardView{Version: "1.0.22-1", DNDOverview: "Off", WebhookRinging: true, WebhookEnded: true})
	for _, part := range []string{`name="webhook-events" value="shown"`, `name="webhook-event" value="ringing" checked`, `name="webhook-event" value="answered" >`, `name="webhook-event" value="ended" checked`} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
}

// Unticking an event stops waiting events of that kind for good, even if it
// is ticked again before they are sent or between retries; other kinds go on.
func TestWebhookUntickedEventsStayCancelledWhenTickedAgain(t *testing.T) {
	allowLoopbackWebhooks(t)
	var mu sync.Mutex
	var got []string
	failFirst := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event webhookEvent
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &event)
		mu.Lock()
		defer mu.Unlock()
		if failFirst[event.CallID] {
			failFirst[event.CallID] = false
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		got = append(got, event.Event+" "+event.CallID)
	}))
	defer server.Close()
	sent := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(got) }

	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("d6", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for re-ticked events test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for re-ticked events test")
	if err != nil {
		t.Fatal(err)
	}
	hook := server.URL + "/api/webhook/secret"
	choose := func(events ...string) {
		t.Helper()
		if err := p.saveWebhookSettings(t.Context(), hook, events, false, admin); err != nil {
			t.Fatal(err)
		}
	}
	s := newWebhookSender(p.webhookState)
	s.sleep = func(context.Context, time.Duration) bool { return true }
	queue := func(kind, id string) webhookJob {
		t.Helper()
		s.add(webhookEvent{Event: kind, CallID: id}, p.webhookState())
		return <-s.queue
	}

	// Queued: untick Ringing, tick it again, then deliver. Not sent.
	choose("ringing", "answered", "ended")
	stale := queue(webhookRinging, "queued")
	choose("answered", "ended")
	choose("ringing", "answered", "ended")
	s.deliver(t.Context(), hook, stale)
	// A ringing event made after it was ticked again is sent.
	s.deliver(t.Context(), hook, queue(webhookRinging, "fresh"))

	// Retrying: the first try of Answered fails; during the pause Answered
	// is unticked and ticked again. No retry is sent.
	retrying := queue(webhookAnswered, "retrying")
	mu.Lock()
	failFirst["retrying"] = true
	mu.Unlock()
	s.sleep = func(context.Context, time.Duration) bool {
		choose("ringing", "ended")
		choose("ringing", "answered", "ended")
		return true
	}
	s.deliver(t.Context(), hook, retrying)
	s.sleep = func(context.Context, time.Duration) bool { return true }

	// Other kinds go on: unticking Answered does not stop a waiting Ringing.
	other := queue(webhookRinging, "other")
	choose("ringing", "ended")
	s.deliver(t.Context(), hook, other)

	// The default Ended (no events saved): untick it, tick it again. Not sent.
	choose("ended")
	if p.snapshot().Webhook.Events != nil {
		t.Fatal("ended only should be saved as none")
	}
	ended := queue(webhookEnded, "default-ended")
	choose("ringing")
	choose("ended")
	s.deliver(t.Context(), hook, ended)
	// An ended event from before 1.0.22's fields (no "event") counts as ended.
	s.deliver(t.Context(), hook, queue("", "legacy"))

	want := []string{"ringing fresh", "ringing other", " legacy"}
	if got := sent(); !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

// A save can hold the settings lock for seconds (the firewall helper, the
// database). Ringing and answered events are queued while the call waits, so
// they must not wait for it: neither the settings nor the line's name.
func TestWebhookCallEventsNeverWaitForTheSettingsLock(t *testing.T) {
	allowLoopbackWebhooks(t)
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("d7", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "admin password for lock test"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "shared SIP password for lock test")
	if err != nil {
		t.Fatal(err)
	}
	hook := "http://127.0.0.1:9/api/webhook/lock"
	if err := p.saveWebhookSettings(t.Context(), hook, []string{"ringing", "answered", "ended"}, false, admin); err != nil {
		t.Fatal(err)
	}
	if got := p.webhookStateNow(); !slices.Equal(got.URLs, []string{hook}) || !got.sends(webhookRinging) {
		t.Fatalf("webhookStateNow = %+v after saving", got)
	}
	s := newWebhookSender(p.webhookState)
	pair := &pairing{identity: "123456@s.whatsapp.net"}
	titles := &lineTitles{accounts: &whatsappAccounts{entries: []*pairing{pair}}, settings: p.snapshot}
	titles.refresh()
	event := s.callStart(p.webhookStateNow, func() string { return titles.now(pair) }) // as main.go does

	p.mu.Lock() // a slow save in progress
	done := make(chan struct{})
	go func() {
		event(webhookRinging, "lock-call", caller{Phone: "447700900123", Username: "Misty"})
		event(webhookAnswered, "lock-call", caller{Phone: "447700900123", Username: "Misty"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		p.mu.Unlock()
		t.Fatal("a call event waited for the settings lock")
	}
	p.mu.Unlock()
	for _, want := range []string{webhookRinging, webhookAnswered} {
		job := <-s.queue
		if job.event.Event != want || job.event.CallID != "lock-call" || job.line == nil || job.line() != "WhatsApp account 1" {
			t.Fatalf("queued %+v, want %s on WhatsApp account 1", job.event, want)
		}
	}

	// Saving publishes the new settings for calls: unticking Ringing stops it.
	if err := p.saveWebhookSettings(t.Context(), hook, []string{"answered", "ended"}, false, admin); err != nil {
		t.Fatal(err)
	}
	event(webhookRinging, "after-save", caller{Phone: "447700900123"})
	select {
	case job := <-s.queue:
		t.Fatalf("queued %+v after Ringing was unticked", job.event)
	default:
	}
}

// A ringing or answered event carries the line's name from when it happened.
// Codex's case: the event is queued under "Home" while a rename to "Work" is
// saving (holding the settings lock); the rename then finishes. The event
// must still say "Home", the call must never wait for the lock, and the next
// event says "Work". Removing an account is published too.
func TestWebhookLineNameIsTheOneWhenTheEventHappened(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for line name test", "shared SIP password for line name test")
	if err != nil {
		t.Fatal(err)
	}
	home, other := "123456@s.whatsapp.net", "987654@s.whatsapp.net"
	if err := p.setAccountName(t.Context(), home, "Home"); err != nil {
		t.Fatal(err)
	}
	pair, second := &pairing{identity: home}, &pairing{identity: other}
	accounts := &whatsappAccounts{entries: []*pairing{pair, second}}
	titles := &lineTitles{accounts: accounts, settings: p.snapshot}
	titles.refresh()
	p.namesChanged, accounts.changed = titles.refresh, titles.refresh

	settings := webhookSettings{URLs: []string{"http://192.168.50.20:8123/api/webhook/x"}, Events: []string{webhookRinging, webhookAnswered, webhookEnded}}
	s := newWebhookSender(func() webhookSettings { return settings })
	start := s.callStart(func() webhookSettings { return settings }, func() string { return titles.now(pair) })

	p.mu.Lock() // a save is in progress
	renamed := make(chan error, 1)
	go func() { renamed <- p.setAccountName(context.Background(), home, "Work") }()
	queued := make(chan struct{})
	go func() { start(webhookRinging, "rename-call", caller{Phone: "447700900123"}); close(queued) }()
	select {
	case <-queued:
	case <-time.After(2 * time.Second):
		p.mu.Unlock()
		t.Fatal("the call waited for the settings lock")
	}
	p.mu.Unlock()
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	if got := (<-s.queue).line(); got != "Home" {
		t.Fatalf("line %q, want the name when the event happened", got)
	}
	start(webhookAnswered, "rename-call", caller{Phone: "447700900123"})
	if got := (<-s.queue).line(); got != "Work" {
		t.Fatalf("line %q after the rename, want Work", got)
	}

	// Removing an account publishes the change: the other line moves up.
	accounts.remove(pair)
	if got := titles.now(pair); got != "Removed account" {
		t.Fatalf("removed line %q", got)
	}
	if got := titles.now(second); got != "WhatsApp account 1" {
		t.Fatalf("remaining line %q, want WhatsApp account 1", got)
	}
}

// Restoring a backup into Ringmeow 1.0.22 or earlier, which read only "URLs"
// and send every call's end there, must never send what the admin unticked:
// with Ended unticked the addresses are saved where those versions do not
// look, so for them the webhook is off. Ended-only settings are saved exactly
// as before 1.0.22.
func TestWebhookBackupIsSafeInOlderVersions(t *testing.T) {
	hook := "http://192.168.50.20:8123/api/webhook/x"
	type olderVersion struct { // what 1.0.22 and earlier read
		Webhook struct {
			URLs []string
		}
	}
	for _, tc := range []struct {
		events    []string
		older     []string // addresses an older version would send ended calls to
		savedJSON string
	}{
		{nil, []string{hook}, `{"URLs":["` + hook + `"]}`},
		{[]string{webhookRinging, webhookEnded}, []string{hook}, `{"URLs":["` + hook + `"],"Events":["ringing","ended"]}`},
		{[]string{webhookRinging}, nil, `{"EventURLs":["` + hook + `"],"Events":["ringing"]}`},
		{[]string{webhookRinging, webhookAnswered}, nil, `{"EventURLs":["` + hook + `"],"Events":["ringing","answered"]}`},
	} {
		values := passwordValues{Webhook: webhookSettings{URLs: []string{hook}, Events: tc.events}}
		encoded, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		if got := mustJSON(t, values.Webhook); got != tc.savedJSON {
			t.Fatalf("events %v saved as %s, want %s", tc.events, got, tc.savedJSON)
		}
		var older olderVersion
		if err := json.Unmarshal(encoded, &older); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(older.Webhook.URLs, tc.older) {
			t.Fatalf("events %v: an older version would send ended calls to %v", tc.events, older.Webhook.URLs)
		}
		var back passwordValues
		if err := json.Unmarshal(encoded, &back); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(back.Webhook.URLs, []string{hook}) || !slices.Equal(back.Webhook.Events, tc.events) {
			t.Fatalf("events %v read back as %+v", tc.events, back.Webhook)
		}
	}
}
