package main

import (
	"bytes"
	"context"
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
		`<li>Home (&#43;447700900100): disconnected since 08:00. Ringmeow keeps trying to reconnect.</li>`,
		`<li>WhatsApp account 2 (&#43;447700900101): disconnected since 07:30. The link was removed on the phone. Pair it again. If it had its own SIP login, pairing the same number within 30 days brings it back. <form class="pair-again" action="/pair" method="post">`,
		`<a href="#pairing">Check WhatsApp accounts`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
}

// When the phone removes the link, the account is replaced at once by a
// fresh, unnamed one. The warning must survive that replacement, without
// carrying the identity or any usable SIP setting (only the name of the parked
// login, so removing the slot can delete it), until the number is paired
// again or the fresh account is cancelled.
func TestRemovedLinkWarningSurvivesReplacement(t *testing.T) {
	newClient := func() *whatsmeow.Client { return whatsmeow.NewClient(&store.Device{}, nil) }
	accounts := &whatsappAccounts{create: func() *pairing { return &pairing{id: "fresh", client: newClient()} }}
	old := &pairing{id: "old", name: "+447700900100", identity: "447700900100@s.whatsapp.net", paired: true, client: newClient(), root: t.Context(),
		offlineSince: time.Now().Add(-3 * time.Minute)}
	old.reset = func() { accounts.replace(old) }
	accounts.entries = []*pairing{old}
	old.phoneUnpaired(func(context.Context) bool { return true })

	fresh := accounts.list()[0]
	if fresh == old || fresh.id != "fresh" {
		t.Fatal("the unlinked account was not replaced")
	}
	status := fresh.statusSnapshot(nil)
	if !status.LinkWarning || !status.LinkRemoved || status.RemovedName != "+447700900100" || status.Name != "" || status.OfflineSince == "" {
		t.Fatalf("the replacement must keep warning that the link was removed: %+v", status)
	}
	if fresh.sipIdentity() != "" || status.CanSetSIP || fresh.paired {
		t.Fatal("the replacement must not carry the old identity or SIP settings")
	}
	if fresh.unlinkedID != "447700900100@s.whatsapp.net" {
		t.Fatalf("the replacement must name the parked login to remove: %q", fresh.unlinkedID)
	}
	var buf bytes.Buffer
	rows := []accountStatus{{Number: 1, liveStatus: status}}
	if err := dashboardTemplate.Execute(&buf, dashboardView{Version: "test", DNDOverview: "Off", Accounts: rows, AlertDelays: alertDelays}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "WhatsApp account 1 (&#43;447700900100): disconnected since") {
		t.Fatal("the Dashboard banner does not name the removed number")
	}
	if label := alertLabel(rows[0]); label != "WhatsApp account 1 (+447700900100)" {
		t.Fatalf("alert label %q", label)
	}

	// Paired again: the notice goes.
	fresh.mu.Lock()
	fresh.name, fresh.paired, fresh.unlinked = "+447700900100", true, ""
	fresh.offlineSince = time.Now()
	fresh.mu.Unlock()
	if status := fresh.statusSnapshot(nil); status.LinkWarning || status.RemovedName != "" {
		t.Fatalf("warning kept after pairing again: %+v", status)
	}

	// Cancelled instead of paired: the fresh account is hidden, and so is the notice.
	other := &pairing{client: newClient(), unlinked: "+447700900200", unlinkedSince: time.Now().Add(-time.Hour), cancelled: true}
	if status := other.statusSnapshot(nil); status.LinkWarning {
		t.Fatal("a cancelled replacement must not keep warning")
	}

	// The Dashboard's own Unpair never sets the notice.
	manual := &pairing{id: "manual", name: "+447700900300", paired: true, client: newClient()}
	accounts.entries = []*pairing{manual}
	accounts.replace(manual)
	if status := accounts.list()[0].statusSnapshot(nil); status.LinkWarning {
		t.Fatal("a link removed from the Dashboard must not warn")
	}
}
