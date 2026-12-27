package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestBadgeText(t *testing.T) {
	for state, want := range map[string]string{"Waiting for registration": "Offline", "No SIP extension assigned": "No number", "Registered": "Online", "Disabled": "Disabled"} {
		if got := badgeText(state); got != want {
			t.Errorf("badgeText(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestSIPDeviceSummary(t *testing.T) {
	if got := sipDeviceSummary(nil, "6001"); got != "6001" {
		t.Errorf("no devices: %q", got)
	}
	if got := sipDeviceSummary([]sipDeviceStatus{{State: "Waiting for registration"}}, ""); got != "0 of 1 phone online" {
		t.Errorf("one device: %q", got)
	}
	if got := sipDeviceSummary([]sipDeviceStatus{{State: "Registered"}, {State: "No SIP extension assigned"}, {State: "Registered"}}, ""); got != "2 of 3 phones online" {
		t.Errorf("three devices: %q", got)
	}
}

func TestDashboardLayout(t *testing.T) {
	view := dashboardView{Version: "test", DNDOverview: "Off", GuidePending: true, SIPAddress: "192.168.50.5:5060", CanAddAccount: true, CanRestart: true, FormToken: "tok", AlertRingLengths: alertRingLengths, AlertDelays: []int{5},
		Accounts: []accountStatus{
			{ID: "a", Number: 1, liveStatus: liveStatus{CanSetSIP: true, WhatsApp: "Connected", Name: "+447700900100"}},
			{ID: "b", Number: 2, liveStatus: liveStatus{WhatsApp: "Disconnected", LinkWarning: true, LinkRemoved: true, RemovedName: "+447700900200", OfflineSince: "10:00", CanRemove: true}},
		}}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`id="guide-reminder"`,
		`<strong>No phones set up yet</strong>`,
		`<div class="sip-card-server">SIP server 192.168.50.5:5060</div>`,
		`<summary class="rename-button"><span aria-hidden="true">✎</span> Rename</summary>`,
		`<form class="pair-again" action="/pair" method="post"><input type="hidden" name="token" value="tok"><input type="hidden" name="id" value="b"><button><span aria-hidden="true">◉</span> Pair again</button></form>`,
		`<div class="option-sub" data-alert-reveal="alert-ring">`,
		`<div class="option-sub" data-alert-reveal="call-blocked">`,
		`<div class="option-sub" data-alert-reveal="alerts">`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
	for _, part := range []string{`id="overview-sip-state"`, `<strong>SIP registration</strong>`, `<summary>Friendly name</summary>`} {
		if strings.Contains(html, part) {
			t.Errorf("still has %q", part)
		}
	}
	// Remove and Unpair sit in the separated area at the end of each card,
	// after the settings, not next to Pair.
	first := html[strings.Index(html, `data-account="1"`):]
	first = first[:strings.Index(first, "</article>")]
	danger := strings.Index(first, `class="account-danger pair-actions"`)
	if danger < 0 || danger < strings.Index(first, `class="qr-box"`) || !strings.Contains(first[danger:], `action="/unpair"`) || strings.Contains(first[:danger], `action="/unpair"`) || strings.Contains(first[:danger], `action="/account-recovery"`) {
		t.Error("account danger actions are not at the end of the card")
	}
	// Only the e-mail settings are hidden by the script; the alert delay and
	// admin password stay outside both reveal groups.
	alerts := html[strings.Index(html, `data-alert-reveal="alerts"`):]
	alerts = alerts[:strings.Index(alerts, "</div>")]
	if strings.Contains(alerts, `name="alert-minutes"`) || strings.Contains(alerts, `name="password"`) {
		t.Error("shared alert fields are inside the e-mail group")
	}
}
