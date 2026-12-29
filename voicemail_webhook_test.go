package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

// John, 2026-12-28: "Do you know if a webhook can show voicemail numbers or a
// new one?"
func TestWebhookSaysHowManyMessages(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	box := voicemailTestBox(t)
	box.line = func(account string) string { return "Line " + account }
	settings := webhookSettings{URLs: []string{"http://192.168.1.20/hook"}, Events: []string{webhookVoicemail}}
	var sent []webhookEvent
	room := true
	count := &voicemailCount{box: box, state: func() webhookSettings { return settings }, send: func(event webhookEvent, saved webhookSettings) bool {
		if room {
			sent = append(sent, event)
		}
		return room
	}}
	expect := func(what string, fresh, all int, caller string) {
		t.Helper()
		sent = nil
		count.check(ctx, now)
		if len(sent) != 1 || *sent[0].NewMessages != fresh || *sent[0].Messages != all || sent[0].Caller != caller {
			t.Errorf("%s: %+v, want %d of %d from %q", what, sent, fresh, all, caller)
		}
		if sent = nil; true {
			if count.check(ctx, now); len(sent) != 0 {
				t.Errorf("%s: sent again although nothing changed", what)
			}
		}
	}
	nothing := func(what string) {
		t.Helper()
		sent = nil
		if count.check(ctx, now); len(sent) != 0 {
			t.Errorf("%s: %+v", what, sent)
		}
	}
	leave := func(id, caller, number string, at time.Time) {
		t.Helper()
		if err := box.store(ctx, voicemailMessage{ID: id, Account: "441", Caller: caller, Number: number, At: at, Seconds: 21}, make([]byte, 1600), false); err != nil {
			t.Fatal(err)
		}
	}
	expect("at the start", 0, 0, "")
	leave("a", "Granny", "+447700900123", now)
	expect("one came in", 1, 1, "Granny")
	leave("b", "+447700900124", "+447700900124", now.Add(time.Second))
	count.check(ctx, now)
	if e := sent[0]; *e.NewMessages != 2 || e.Number != "+447700900124" || e.Name != "" || e.Line != "Line 441" || e.Duration != 21 || e.Event != "voicemail" || e.CallID != "" {
		t.Errorf("%+v", e)
	}
	if err := box.markHeard(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	expect("the newest was played", 1, 2, "Granny")
	// One goes and another comes between two looks: the numbers are the same.
	if err := box.remove(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	leave("c", "Mum", "+447700900125", now.Add(2*time.Second))
	expect("another one", 1, 2, "Mum")
	if err := box.remove(ctx, "all"); err != nil {
		t.Fatal(err)
	}
	room = false
	nothing("no room")
	room = true
	expect("tried again", 0, 0, "")
	// Unticked, nothing; ticked again, or with another address, the number.
	settings.Events = []string{webhookEnded}
	leave("d", "Mum", "+447700900125", now)
	nothing("not ticked")
	settings.Events = []string{webhookEnded, webhookVoicemail}
	expect("ticked again", 1, 1, "Mum")
	settings.URLs = append(settings.URLs, "http://192.168.1.21/hook")
	expect("a new address", 1, 1, "Mum")
	// Codex, 2026-12-28: undone before anyone looked, but what was waiting to
	// be sent is gone all the same.
	settings.KindGenerations = map[string]uint64{webhookVoicemail: 1}
	expect("unticked and ticked", 1, 1, "Mum")
	settings.Generation++
	expect("an address removed and added", 1, 1, "Mum")
	settings.KindGenerations = map[string]uint64{webhookVoicemail: 1, webhookEnded: 1}
	nothing("another event unticked")
	settings.URLs = nil
	nothing("turned off")
	// Someone saved under the very words used for a caller without a number.
	settings.URLs = []string{"http://192.168.1.20/hook"}
	leave("named", "Unknown caller", "+447700900126", now.Add(2*time.Second))
	sent = nil
	if count.check(ctx, now); len(sent) != 1 || sent[0].Name != "Unknown caller" || sent[0].Number != "+447700900126" {
		t.Fatalf("a saved name is lost: %+v", sent)
	}
	// Without a number and not in a list: there is no name to give either.
	settings.URLs = []string{"http://192.168.1.20/hook"}
	leave("hidden", callerLabel(caller{}), "", now.Add(3*time.Second))
	sent = nil
	if count.check(ctx, now); len(sent) != 1 || sent[0].Caller != "Unknown caller" || sent[0].Name != "" || sent[0].Number != "" {
		t.Errorf("a hidden number: %+v", sent)
	}
	// Whatever changes a message wakes it at once.
	for len(box.counted) != 0 {
		<-box.counted
	}
	<-box.save(voicemailMessage{ID: "e", Account: "441", At: now}, make([]byte, 1600)).done
	if len(box.counted) != 1 {
		t.Error("a new message does not wake it")
	}
	if <-box.counted; box.markHeard(ctx, "e") != nil || len(box.counted) != 1 {
		t.Error("playing one does not wake it")
	}
	if <-box.counted; box.remove(ctx, "e") != nil || len(box.counted) != 1 {
		t.Error("deleting one does not wake it")
	}
}

// Zero is a number too, and other events stay as they were.
func TestVoicemailWebhookOnTheWire(t *testing.T) {
	got := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body
	}))
	defer server.Close()
	allowed := webhookAddressAllowed
	webhookAddressAllowed = func(netip.Addr) bool { return true }
	defer func() { webhookAddressAllowed = allowed }()
	settings := webhookSettings{URLs: []string{server.URL}, Events: []string{webhookVoicemail, webhookEnded}}
	sender := newWebhookSender(func() webhookSettings { return settings })
	go sender.run(t.Context())
	count := &voicemailCount{box: voicemailTestBox(t), state: sender.settings, send: func(event webhookEvent, saved webhookSettings) bool { return sender.addJob(event, saved, nil) }}
	count.check(t.Context(), time.Now())
	if body := <-got; body["event"] != "voicemail" || body["new_messages"] != 0.0 || body["messages"] != 0.0 || body["caller"] != "" || body["result"] != nil {
		t.Error(body)
	}
	// The same with the real settings: unticked and ticked, and an address
	// taken out and put back, each between two looks.
	passwords, admin := testPasswords(t)
	save := func(urls string, events ...string) {
		t.Helper()
		if err := passwords.saveWebhookSettings(t.Context(), urls, events, false, admin); err != nil {
			t.Fatal(err)
		}
	}
	queued := 0
	real := &voicemailCount{box: voicemailTestBox(t), state: passwords.webhookState, send: func(webhookEvent, webhookSettings) bool { queued++; return true }}
	save(server.URL, webhookVoicemail)
	real.check(t.Context(), time.Now())
	save(server.URL, webhookEnded)
	save(server.URL, webhookVoicemail)
	real.check(t.Context(), time.Now())
	save("")
	save(server.URL, webhookVoicemail)
	real.check(t.Context(), time.Now())
	real.check(t.Context(), time.Now())
	if queued != 3 {
		t.Errorf("queued %d times, want 3", queued)
	}
	sender.add(newWebhookEvent(callLogEntry{Outcome: callVoicemail, Seconds: 9}, "Home", time.UTC), settings)
	if body := <-got; body["result"] != "Left a voicemail" || body["duration"] != 9.0 || len(body) != 10 {
		t.Error(body)
	}
}
