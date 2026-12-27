package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHealthItems(t *testing.T) {
	ok := dashboardView{SIPAddress: "192.168.50.5:5060",
		Accounts:          []accountStatus{{Number: 1, liveStatus: liveStatus{Name: "+447700900100", WhatsApp: "Connected"}}},
		SIPDeviceStatuses: []sipDeviceStatus{{IP: "192.168.50.10", Name: "Office PBX", State: "Registered"}}}
	if items := healthItems(ok); len(items) != 0 {
		t.Fatalf("working setup reported %+v", items)
	}
	bad := ok
	bad.MissingBind = "192.168.50.5"
	bad.AllowListWarning = true
	bad.Accounts = []accountStatus{{Number: 2, FriendlyName: "Home", liveStatus: liveStatus{Name: "+447700900100", LinkWarning: true}}}
	bad.SIPDeviceStatuses = []sipDeviceStatus{
		{IP: "192.168.50.10", Name: "Office PBX", State: "Registered"},
		{IP: "192.168.50.20", State: "Waiting for registration"},
		{IP: "192.168.50.30", Name: "Kitchen", State: "No SIP extension assigned"},
	}
	var got []string
	for _, item := range healthItems(bad) {
		got = append(got, fmt.Sprintf("%s|%s|%t", item.Text, item.Link, item.Static))
	}
	want := []string{
		"Phones cannot connect: the saved IP address 192.168.50.5 is unavailable.|#sip-setup|true",
		"Your caller list needs attention, so calls are not being forwarded.|#callers|true",
		"Home is disconnected from WhatsApp.|#pairing|false",
		"192.168.50.20 is offline. Check the phone's settings.|#sip-setup|false",
		"Kitchen has no number assigned.|#pairing|false",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("health items:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	empty := dashboardView{SIPAddress: "192.168.50.5:5060"}
	if items := healthItems(empty); len(items) != 2 || items[0].Text != "Link your WhatsApp account." || items[1].Text != "Set up a phone." {
		t.Fatalf("new installation: %+v", items)
	}
}

func TestOverviewHealthAndChecklist(t *testing.T) {
	view := dashboardView{Version: "test", DNDOverview: "Off", GuidePending: true, MFAEnabled: true, FormToken: "tok", SIPAddress: "192.168.50.5:5060", SIPHost: "192.168.50.5", SIPListenPort: "5060", SIPMode: "UDP / RTP",
		Accounts:          []accountStatus{{Number: 1, liveStatus: liveStatus{Name: "+447700900100", WhatsApp: "Connected"}}},
		SIPDeviceStatuses: []sipDeviceStatus{{IP: "192.168.50.10", Name: "Office PBX", State: "Registered", Extensions: []sipExtensionStatus{{User: "6001", State: "Registered"}}}}}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`<h2 id="health-title">Everything is working</h2>`,
		`<form action="/test-ring" method="post" class="health-test"><input type="hidden" name="token" value="tok">`,
		`<li data-guide-step="mfa" class="done">`,
		`<li data-guide-step="pair" class="done">`,
		`<li data-guide-step="phone" class="done">`,
		`<li data-guide-step="address">`,
		`<dt>Server (registrar)</dt><dd><span class="copy-value">192.168.50.5</span></dd>`,
		`<dt>Username</dt><dd><span class="copy-value">6001</span></dd>`,
		`<form action="/sip-devices/test-ring" method="post" class="phone-test">`,
		`<summary>Advanced mail settings</summary>`,
		`<a href="#sip-setup"><span aria-hidden="true">▣</span> Phones</a>`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
}

func TestStartPhoneTestRingsEachLineOnce(t *testing.T) {
	shared, own := &registrar{user: "6001"}, &registrar{user: "6002"}
	lines := map[string]*registrar{"441": shared, "442": shared, "443": own}
	route := func(pair *pairing) (*registrar, error) {
		if line := lines[pair.sipIdentity()]; line != nil {
			return line, nil
		}
		return nil, errors.New("no SIP phone is registered for this account")
	}
	rung := make(chan string, 4)
	release := make(chan struct{})
	ring := func(_ context.Context, line *registrar) error {
		rung <- line.user
		<-release
		return nil
	}
	pairs := []*pairing{{id: "unlinked"}, {identity: "441"}, {identity: "442"}, {identity: "443"}, {identity: "444"}}
	message, ok := startPhoneTest(pairs, route, ring)
	if !ok || !strings.Contains(message, "on 2 lines") || !strings.Contains(message, testCallerName) {
		t.Fatalf("%q %v", message, ok)
	}
	got := map[string]bool{<-rung: true, <-rung: true}
	if !got["6001"] || !got["6002"] {
		t.Fatalf("rang %v", got)
	}
	if message, ok := startPhoneTest(pairs, route, ring); ok || !strings.Contains(message, "already ringing") {
		t.Fatalf("second test while ringing: %q %v", message, ok)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for phoneTestActive.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case extra := <-rung:
		t.Fatalf("rang %s twice", extra)
	default:
	}
	silenced := func(*pairing) (*registrar, error) {
		return nil, fmt.Errorf("%w: Do Not Disturb (always)", errAlertSilenced)
	}
	if message, ok := startPhoneTest(pairs, silenced, ring); ok || !strings.Contains(message, "Do Not Disturb is on") {
		t.Fatalf("DND: %q %v", message, ok)
	}
	if message, ok := startPhoneTest([]*pairing{{id: "unlinked"}}, route, ring); ok || !strings.Contains(message, "link a WhatsApp account") {
		t.Fatalf("nothing linked: %q %v", message, ok)
	}
	if testCallerName == "" || len(testCallerName) > 20 {
		t.Fatalf("caller name %q must fit phone displays", testCallerName)
	}
}

// A new installation's placeholder phone (this server's own address, with no
// name) says no phone is set up yet; a real phone on a line that is turned off
// says it can't ring and where to fix it (John, 1.0.33). dashboard.js shows the
// same wording when the health list refreshes.
func TestHealthWordingForPlaceholderAndTurnedOffLine(t *testing.T) {
	for _, tc := range []struct {
		device sipDeviceStatus
		want   string
	}{
		{sipDeviceStatus{IP: "127.0.0.1", State: "Disabled"}, "No phone is set up yet. Add one under Phones."},
		{sipDeviceStatus{IP: "127.0.0.1", State: "Waiting for registration"}, "No phone is set up yet. Add one under Phones."},
		{sipDeviceStatus{IP: "::1", State: "Disabled"}, "No phone is set up yet. Add one under Phones."},
		{sipDeviceStatus{IP: "127.0.0.1", State: "Registered"}, ""},
		{sipDeviceStatus{IP: "127.0.0.1", Name: "Softphone", State: "Disabled"}, "Softphone can't ring: its line is turned off. Turn it on under Phones."},
		{sipDeviceStatus{IP: "192.168.50.40", State: "Disabled"}, "192.168.50.40 can't ring: its line is turned off. Turn it on under Phones."},
		{sipDeviceStatus{IP: "192.168.50.20", State: "Waiting for registration"}, "192.168.50.20 is offline. Check the phone's settings."},
	} {
		if got, _ := deviceHealth(tc.device); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.device, got, tc.want)
		}
	}
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"No phone is set up yet. Add one under Phones."`, `" can't ring: its line is turned off. Turn it on under Phones."`, `/^(127\.|::1$)/.test(device.IP || "")`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("dashboard.js is missing %s", want)
		}
	}
	if strings.Contains(string(js), "is on a line that is turned off") {
		t.Error("dashboard.js still has the old wording")
	}
}

// Messages on the Software updates page are for home users: they say what
// happened and what to check, and leave the journal to the system log
// (John, 1.0.33).
func TestUpdateMessagesArePlain(t *testing.T) {
	updater, err := os.ReadFile("installers/linux/auto-update.py")
	if err != nil {
		t.Fatal(err)
	}
	dashboard, err := os.ReadFile("dashboard.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(updater), "\n") {
		if strings.Contains(line, "report(") && strings.Contains(strings.ToLower(line), "journal") {
			t.Errorf("auto-update.py shows the journal to the admin: %s", strings.TrimSpace(line))
		}
	}
	// A failure can come after the new version is installed (clean-up), so
	// the messages never say which version was kept, and they promise no
	// retry (one runs only within the update window). The updater suite
	// (.github/scripts/test-debian-updater.py) checks when each is sent.
	for _, want := range []string{"report(LOCAL_FAILED)", "report(ONLINE_FAILED)", "report(MANUAL_SUPERSEDED)", "Check the version at the bottom of the menu"} {
		if !strings.Contains(string(updater), want) {
			t.Errorf("auto-update.py is missing %s", want)
		}
	}
	if strings.Contains(string(updater), "kept your current version") || strings.Contains(string(updater), "try again in a while") {
		t.Error("auto-update.py claims the current version was kept")
	}
	if !strings.Contains(string(dashboard), `"Update file received. Ringmeow checks that it is genuine and newer, then installs it, which takes a few minutes. Afterwards, check the version at the bottom of the menu."`) || strings.Contains(string(dashboard), "Check the update service journal") {
		t.Error("dashboard.go: the uploaded update file message is not the plain one")
	}
}
