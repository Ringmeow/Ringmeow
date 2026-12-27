package main

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
)

func TestMailProvidersAreComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range mailProviders {
		if p.ID == "" || p.ID == "other" || seen[p.ID] {
			t.Errorf("%q: missing or repeated ID", p.Name)
		}
		seen[p.ID] = true
		if p.Name == "" || p.UserHint == "" || p.AccessHint == "" || p.LinkText == "" {
			t.Errorf("%s: missing text", p.ID)
		}
		if p.Port != 587 && p.Port != 465 || (p.Port == 587) != (p.Security == "starttls") {
			t.Errorf("%s: port %d with %s", p.ID, p.Port, p.Security)
		}
		s := mailOK
		s.Host, s.Port, s.Security = p.Host, p.Port, p.Security
		if _, err := s.validate(); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
		if u, err := url.Parse(p.Link); err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("%s: link %q", p.ID, p.Link)
		}
	}
}

func TestMailProviderChoice(t *testing.T) {
	typed := alertSettings{Host: "smtp.example.com", Port: 2525, Security: "starttls", Username: "me"}
	if got := useMailProvider(typed, "other"); got != typed {
		t.Error("Other must keep the typed details")
	}
	if got := useMailProvider(typed, "no-such-provider"); got != typed {
		t.Error("an unknown provider must keep the typed details")
	}
	got := useMailProvider(typed, "yahoo")
	if got.Host != "smtp.mail.yahoo.com" || got.Port != 465 || got.Security != "tls" || got.Username != "me" {
		t.Errorf("yahoo: %+v", got)
	}
	if got := useMailProvider(typed, "sendgrid"); got.Username != "apikey" {
		t.Errorf("sendgrid username %q", got.Username)
	}
	for _, p := range mailProviders {
		if id := mailProviderFor(useMailProvider(alertSettings{}, p.ID)); id != p.ID {
			t.Errorf("%s shown as %q", p.ID, id)
		}
	}
	if mailProviderFor(alertSettings{Host: "SMTP.GMAIL.COM ", Port: 587, Security: "starttls"}) != "gmail" {
		t.Error("saved Gmail details are not recognised")
	}
	if mailProviderFor(alertSettings{Host: "smtp.gmail.com", Port: 465, Security: "tls"}) != "other" {
		t.Error("different details must show as Other")
	}
	if mailProviderFor(alertSettings{}) != "" {
		t.Error("nothing saved must show Choose your provider")
	}
}

func TestMailProviderTipsOnPage(t *testing.T) {
	view := dashboardView{Version: "test", FormToken: "tok", ShowAlerts: true, AlertRingLengths: alertRingLengths, AlertDelays: alertDelays, CallListDays: callListDays,
		MailProviders: mailProviders, MailProvider: "gmail", AppPasswordNote: appPasswordNote,
		Alerts: alertSettings{Host: "smtp.gmail.com", Port: 587, Security: "starttls", Minutes: 10}}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, part := range []string{
		`<option value="gmail" data-host="smtp.gmail.com" data-port="587" data-security="starttls" data-username="" selected>Gmail</option>`,
		`<div class="provider-tip" data-provider-tip="gmail" >`,
		`<div class="provider-tip" data-provider-tip="yahoo" hidden>`,
		`<div class="provider-tip" data-provider-tip="other" hidden>`,
		`<div class="fields" data-provider-manual hidden>`,
		`href="https://support.google.com/accounts/answer/185833" target="_blank" rel="noopener noreferrer"`,
		appPasswordNote,
		`Outlook.com, Hotmail and Live addresses cannot be used`,
	} {
		if !strings.Contains(html, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(html, "Many, such as Gmail and Outlook") {
		t.Error("the page still says Outlook works with an app password")
	}
}
