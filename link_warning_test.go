package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store"
)

func TestLinkWarningAfterTwoMinutesOffline(t *testing.T) {
	offline := func(name string, paired bool, since time.Duration) liveStatus {
		pair := &pairing{name: name, paired: paired, client: whatsmeow.NewClient(&store.Device{}, nil), offlineSince: time.Now().Add(-since)}
		return pair.statusSnapshot(nil)
	}
	if status := offline("+447700900100", true, 3*time.Minute); !status.LinkWarning || status.LinkRemoved || status.WhatsApp != "Reconnecting" || status.OfflineSince == "" {
		t.Fatalf("a linked account offline for 3 minutes must warn: %+v", status)
	}
	if status := offline("+447700900100", true, 30*time.Second); status.LinkWarning {
		t.Fatal("a short reconnect must not warn")
	}
	if status := offline("+447700900100", false, 3*time.Minute); !status.LinkWarning || !status.LinkRemoved {
		t.Fatal("an account unpaired on the phone must warn that the link was removed")
	}
	if status := offline("", false, time.Hour); status.LinkWarning {
		t.Fatal("an account that was never linked must not warn")
	}
	fresh := &pairing{name: "+447700900100", paired: true, client: whatsmeow.NewClient(&store.Device{}, nil)}
	if status := fresh.statusSnapshot(nil); status.LinkWarning || fresh.offlineSince.IsZero() {
		t.Fatal("the first offline check must start the timer without warning")
	}
	fresh.markOffline(time.Now())
	if fresh.offlineSince.Before(time.Now().Add(-time.Second)) {
		t.Fatal("unexpected offline time")
	}
	started := fresh.offlineSince
	fresh.markOffline(time.Now().Add(time.Hour))
	if !fresh.offlineSince.Equal(started) {
		t.Fatal("a later disconnect must keep the start of the same outage")
	}
}

func TestOfflineTimeShowsDateForEarlierDays(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	if got := offlineTime(now.Add(-time.Hour), now); got != "08:00" {
		t.Fatalf("same day: %q", got)
	}
	if got := offlineTime(now.Add(-12*time.Hour), now); got != "21:00 on 14 December" {
		t.Fatalf("earlier day: %q", got)
	}
}

func TestDashboardShowsLinkWarning(t *testing.T) {
	render := func(rows []accountStatus) string {
		var buf bytes.Buffer
		if err := dashboardTemplate.Execute(&buf, dashboardView{Version: "0.1.78-1", Accounts: rows, DNDOverview: "Off"}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	quiet := render([]accountStatus{{Number: 1, liveStatus: liveStatus{Name: "+447700900100", WhatsApp: "Connected"}}})
	if !strings.Contains(quiet, `id="link-warning" class="link-warning" role="alert" hidden`) {
		t.Fatal("the warning must be hidden while WhatsApp is connected")
	}
	html := render([]accountStatus{
		{Number: 1, FriendlyName: "Home", liveStatus: liveStatus{Name: "+447700900100", WhatsApp: "Reconnecting", LinkWarning: true, OfflineSince: "08:00"}},
		{Number: 2, liveStatus: liveStatus{Name: "+447700900101", WhatsApp: "Disconnected", LinkWarning: true, LinkRemoved: true, OfflineSince: "07:30"}},
	})
	for _, part := range []string{
		`id="link-warning" class="link-warning" role="alert" >`,
		`<li>Home (&#43;447700900100): disconnected since 08:00. WhatsSIP keeps trying to reconnect.</li>`,
		`<li>WhatsApp account 2 (&#43;447700900101): disconnected since 07:30. The link was removed on the phone. Pair it again.</li>`,
		`<a href="#pairing">Check WhatsApp accounts`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
}
