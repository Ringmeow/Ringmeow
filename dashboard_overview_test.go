package main

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
	"time"
)

func TestDashboardSectionForFormResult(t *testing.T) {
	for _, tc := range []struct{ path, dnd, want string }{
		{"/", "", "overview"}, {"/callers", "", "callers"}, {"/blocked-callers", "", "callers"},
		{"/call-policy", "", "callers"}, {"/account-sip", "", "pairing"}, {"/account-name", "", "pairing"}, {"/shared-line", "", "sip-setup"}, {"/pair", "", "pairing"},
		{"/dnd", "all", "dnd-all"}, {"/dnd", "account1", "pairing"}, {"/outgoing", "", "outgoing"},
		{"/sip-devices", "", "sip-setup"}, {"/password", "", "passwords"}, {"/ports", "", "connection"},
		{"/restore", "", "backup"}, {"/backup", "", "backup"}, {"/updates/check", "", "updates"},
		{"/updates/install", "", "updates"}, {"/updates/settings", "", "updates"},
	} {
		if got := dashboardSection(tc.path, tc.dnd); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.path, got, tc.want)
		}
	}
}
func TestOverviewReflectsLinkedAccountsAndDND(t *testing.T) {
	rows := []accountStatus{{Number: 1, liveStatus: liveStatus{WhatsApp: "Connected"}}, {Number: 2, liveStatus: liveStatus{WhatsApp: "Disconnected", Hidden: true}, DND: dndSchedule{Manual: true}}}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if linkedAccountCount(rows) != 1 || dndOverview(dndSchedule{}, rows, now) != "Off" {
		t.Fatal("hidden account incorrectly affected overview")
	}
	rows[0].DND.Manual = true
	if dndOverview(dndSchedule{}, rows, now) != "On for some" {
		t.Fatal("account do not disturb was omitted")
	}
	if dndOverview(dndSchedule{Manual: true}, rows, now) != "On for all" {
		t.Fatal("global do not disturb was omitted")
	}
	var buf bytes.Buffer
	view := dashboardView{Version: "0.1.50-1", CanScheduleUpdates: true, Accounts: rows, InitialView: "updates", DNDOverview: "Off", CanBackup: true, SIPAddress: "192.168.50.10:5060"}
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if strings.Count(html, "Ringmeow v0.1.50-1") != 1 || strings.Count(html, "© Ringmeow.com") != 2 {
		t.Fatal("sidebar version should appear once and copyright should appear in sidebar and About")
	}
	if !strings.Contains(html, `<footer class="detail sidebar-footer"><span>Ringmeow v0.1.50-1</span><span>© Ringmeow.com</span></footer></aside>`) {
		t.Fatal("sidebar footer missing or in wrong order")
	}
	for _, part := range []string{`data-initial-view="updates"`, `data-dashboard-view="overview"`, `data-dashboard-view="system"`, `data-dashboard-view="about"`, `After an update: quick check`, `Press <strong>Ring my phones</strong>`, `data-title="About Ringmeow" data-description="">
      <img class="brand-image" src="/ringmeow-logo.svg" alt="Ringmeow" width="420" height="112">
      <p>Ringmeow version: <strong>0.1.50-1</strong></p>
      <p>Copyright: <strong>© Ringmeow.com</strong></p>
      <p>Licence: <strong>Free and open source · GPL-3.0</strong></p>
      <p>Trade mark: <strong>Ringmeow™</strong> and the Ringmeow logo are trade marks of the Ringmeow project.</p>
      <p>WhatsApp is a trade mark of WhatsApp LLC. Ringmeow is an independent project, not affiliated with or endorsed by WhatsApp or Meta.</p>
      <p>Chief Ringing Officer: <strong>Misty the Cat 🐾</strong></p>
      <h3 id="quick-check">After an update: quick check</h3>`, `data-dashboard-view="updates"`, `data-dashboard-view="backup"`, `data-dashboard-view="sip-setup"`, `1 linked account`, `SIP server 192.168.50.10:5060`, `docs/SETUP.md#6-configure-a-desk-phone-or-softphone`, `action="/restore"`, `action="/backup"`} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %s", part)
		}
	}
	if strings.Contains(html, "Project resources") || strings.Index(html, `id="help"`) <= strings.Index(html, `id="dashboard-heading"`) {
		t.Fatal("unexpected About resources or Help before heading")
	}
}

func TestDashboardNoticesAreScopedToOrigin(t *testing.T) {
	for _, tc := range []struct{ initial, message, tag string }{
		{"updates", "All caught up!", ""}, {"updates", "Ring ring! Update available.", "v0.2.0-1"},
		{"pairing", "Dedicated SIP credentials saved.", ""}, {"account-rules-example", "Could not save caller rules.", ""},
		{"sip-setup", "Shared SIP line disabled.", ""}, {"outgoing", "Outgoing calls saved.", ""},
	} {
		var buf bytes.Buffer
		view := dashboardView{InitialView: tc.initial, Message: tc.message, AvailableUpdate: tc.tag, CanScheduleUpdates: true, CanBackup: true}
		if err := dashboardTemplate.Execute(&buf, view); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), `data-notice-view="`+tc.initial+`"`) || !strings.Contains(buf.String(), tc.message) {
			t.Fatalf("missing scoped feedback for %s", tc.initial)
		}
	}
}

func TestDashboardWebAddressesDoNotDisplayTrailingSlash(t *testing.T) {
	for _, view := range []dashboardView{
		{CanBackup: true, HTTPAddress: "http://192.168.0.101:8443/", HTTPSAddress: "https://192.168.0.101:8443/"},
		{NextAddress: "https://192.168.0.101:8443/"},
	} {
		var buf bytes.Buffer
		if err := dashboardTemplate.Execute(&buf, view); err != nil {
			t.Fatal(err)
		}
		for _, address := range []string{view.HTTPAddress, view.HTTPSAddress, view.NextAddress} {
			if address == "" {
				continue
			}
			want := `href="` + address + `">` + strings.TrimSuffix(address, "/") + `</a>`
			if !strings.Contains(buf.String(), want) {
				t.Fatalf("missing tidy address %s", want)
			}
		}
	}
}

func TestLoginVersionShownAboveCopyright(t *testing.T) {
	for _, pending := range []bool{false, true} {
		var buf bytes.Buffer
		if err := signInTemplate.Execute(&buf, dashboardView{Version: "0.1.58", SetupPending: pending}); err != nil {
			t.Fatal(err)
		}
		text := buf.String()
		if strings.Count(text, "Ringmeow v0.1.58") != 1 || !strings.Contains(text, `<span>Ringmeow v0.1.58</span><span>© Ringmeow.com</span>`) {
			t.Fatal("login version was missing or duplicated")
		}
	}
}

func TestSeasonalSloganIsEmbeddedInArtwork(t *testing.T) {
	for _, christmas := range []bool{true, false} {
		tmpl, err := template.New("signin.html").Funcs(template.FuncMap{"christmasTheme": func() bool { return christmas }}).ParseFS(dashboardFiles, "admin_assets/signin.html")
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, dashboardView{Version: "0.1.59"}); err != nil {
			t.Fatal(err)
		}
		filename := "/login-cartoon.webp"
		if christmas {
			filename = "/login-christmas.webp"
		}
		html := buf.String()
		if !strings.Contains(html, `src="`+filename+`"`) || strings.Contains(html, `class="shout"`) || !strings.Contains(html, "Ringmeeeooow?!") {
			t.Fatalf("artwork %s should contain its own accessible slogan without a duplicate overlay", filename)
		}
		ben, jerry := "/ben-plain.svg", "/jerry-plain.svg"
		if christmas {
			ben, jerry = "/ben-santa.svg", "/jerry-santa.svg"
		}
		if !strings.Contains(html, `class="login-pigs" aria-hidden="true"`) || !strings.Contains(html, `src="`+ben+`"`) || !strings.Contains(html, `src="`+jerry+`"`) {
			t.Fatalf("sign-in page should show Ben (%s) and Jerry (%s)", ben, jerry)
		}
	}
}
