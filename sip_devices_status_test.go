package main

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestSIPDeviceStatusesShowsAllConfiguredDevices(t *testing.T) {
	primary := netip.MustParseAddr("192.168.50.10")
	extra := netip.MustParseAddr("192.168.50.20")
	unassigned := netip.MustParseAddr("192.168.50.30")
	shared := &registrar{peer: primary, user: "6001", approvedPeers: []netip.Addr{extra, unassigned}, bindingExpiry: time.Now().Add(time.Hour)}
	p := &adminPasswords{routes: map[string]*registrar{
		"one":   {peer: extra, user: "6002", bindingExpiry: time.Now().Add(time.Hour)},
		"two":   {peer: extra, user: "6003", bindingExpiry: time.Now().Add(-time.Hour)},
		"three": {peer: primary, user: "6004"},
	}}
	rows := p.sipDeviceStatuses(shared)
	if len(rows) != 3 || !rows[0].Primary || rows[0].IP != primary.String() || rows[0].State != "Registered" || len(rows[0].Extensions) != 2 || rows[1].IP != extra.String() || rows[1].State != "Registered" || len(rows[1].Extensions) != 2 || rows[1].Extensions[0].State != "Registered" || rows[1].Extensions[1].State != "Waiting for registration" || rows[2].State != "No SIP extension assigned" || len(rows[2].Extensions) != 0 {
		t.Fatalf("unexpected device rows %+v", rows)
	}
	// The table must render on non-managed Docker installations as well.
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, dashboardView{SIPAddress: "192.168.50.5:5060", SIPDeviceStatuses: rows}); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"Configured SIP devices", "192.168.50.10", "192.168.50.20", "192.168.50.30", "Extension 6001", "Extension 6002", "Extension 6003", "No SIP extension assigned", "Docker configuration"} {
		if !strings.Contains(buf.String(), part) {
			t.Fatalf("missing device detail %q", part)
		}
	}
}

// Device names are private labels: shown in the list and the per-account
// picker, refused for unknown devices or bad text, and never change routing.
func TestSIPDeviceNames(t *testing.T) {
	primary := netip.MustParseAddr("192.168.50.10")
	extra := netip.MustParseAddr("192.168.50.20")
	shared := &registrar{peer: primary, user: "6001", approvedPeers: []netip.Addr{extra}}
	p := &adminPasswords{values: passwordValues{SIPDeviceNames: map[string]string{"192.168.50.20": "Kitchen phone", "192.168.50.99": "Old phone"}}}
	rows := p.sipDeviceStatuses(shared)
	if len(rows) != 2 || rows[0].Name != "" || rows[1].Name != "Kitchen phone" {
		t.Fatalf("names not attached to devices: %+v", rows)
	}
	var buf bytes.Buffer
	view := dashboardView{SIPAddress: "192.168.50.5:5060", SIPDeviceStatuses: rows, SIPPeer: primary.String(), AdditionalSIPPeers: []netip.Addr{extra}, SIPDeviceNames: p.values.SIPDeviceNames, CanAddAccount: true,
		Accounts: []accountStatus{{ID: "a", Number: 1, liveStatus: liveStatus{CanSetSIP: true}}}}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{"<strong>Kitchen phone</strong><p class=\"detail\">192.168.50.20 · Additional SIP device", "<strong>192.168.50.10</strong>", `action="/sip-device-name"`, `name="device" value="192.168.50.20"`, ">Kitchen phone (192.168.50.20)</option>", "Default device (192.168.50.10)"} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(html, "Old phone") {
		t.Error("a name for a device that is no longer configured was shown")
	}
	for name, device := range map[string]string{
		"unknown device":   "192.168.50.99",
		"not an address":   "kitchen",
		"non-canonical IP": "192.168.050.20",
	} {
		if err := p.setSIPDeviceName(t.Context(), rows, device, "Phone"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for _, bad := range []string{strings.Repeat("x", 61), "line\nbreak", "tab\there"} {
		if err := p.setSIPDeviceName(t.Context(), rows, "192.168.50.20", bad); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if !validSIPDeviceKey("fd00::1") || validSIPDeviceKey("fe80::1%eth0") || validSIPDeviceKey("") {
		t.Error("device key validation")
	}
}

// The Dashboard overview lists each SIP device by its friendly name, with its
// extensions and live state, and account SIP settings name their device.
func TestOverviewShowsSIPDeviceNames(t *testing.T) {
	primary := netip.MustParseAddr("192.168.50.10")
	extra := netip.MustParseAddr("192.168.50.20")
	shared := &registrar{peer: primary, user: "6001", approvedPeers: []netip.Addr{extra}, bindingExpiry: time.Now().Add(time.Hour)}
	names := map[string]string{"192.168.50.10": "Office PBX", "192.168.50.20": "Kitchen phone"}
	p := &adminPasswords{values: passwordValues{SIPDeviceNames: names}, routes: map[string]*registrar{"one": {peer: extra, user: "6002"}}}
	rows := p.sipDeviceStatuses(shared)
	var buf bytes.Buffer
	view := dashboardView{Version: "test", DNDOverview: "Off", SIPAddress: "192.168.50.5:5060", SIPDeviceStatuses: rows, SIPPeer: primary.String(), AdditionalSIPPeers: []netip.Addr{extra}, SIPDeviceNames: names, CanAddAccount: true,
		Accounts: []accountStatus{
			{ID: "a", Number: 1, liveStatus: liveStatus{CanSetSIP: true, SIPUser: "6002", SIP: "Waiting for registration", AccountSIPPeer: "192.168.50.20"}},
			{ID: "b", Number: 2, liveStatus: liveStatus{CanSetSIP: true}},
		}}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`data-overview-sip-device="192.168.50.10"><span class="overview-avatar sip-avatar" aria-hidden="true">☎</span><div class="overview-row-details"><strong>Office PBX</strong><p class="detail">192.168.50.10 · <span data-overview-sip-extensions>6001</span>`,
		`<strong>Kitchen phone</strong><p class="detail">192.168.50.20 · <span data-overview-sip-extensions>6002</span>`,
		`data-overview-sip-device-state data-state="Registered" title="Registered">Registered</span>`,
		`data-sip-device-state data-state="Waiting for registration" title="Waiting for registration">Waiting</span>`,
		`<span id="registered-sip-users" data-device-count="2">1 of 2 devices registered</span>`,
		`<span class="account-sip-device">· Kitchen phone</span>`,
		`<span class="account-sip-device">· Office PBX</span>`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
}
