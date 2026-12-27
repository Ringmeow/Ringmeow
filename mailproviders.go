package main

import "strings"

// mailProvider holds the outgoing mail (SMTP) details of a well-known e-mail
// service, so the Alerts page can fill them in. Each entry was checked
// against the provider's own help pages; keep Link on the provider's site.
type mailProvider struct {
	ID         string
	Name       string
	Host       string
	Port       int
	Security   string // "starttls" or "tls"
	Username   string // set only when every account uses the same username
	UserHint   string // what to type as the username
	AccessHint string // what to type as the password
	Tip        string // anything else worth knowing
	Link       string // the provider's own page about the password
	LinkText   string
}

// appPasswordNote explains app passwords for providers that need one.
const appPasswordNote = "An app password is a separate password made just for Ringmeow. Your normal password stays private, and you can delete the app password at any time to stop Ringmeow sending."

var mailProviders = []mailProvider{
	{ID: "gmail", Name: "Gmail", Host: "smtp.gmail.com", Port: 587, Security: "starttls",
		UserHint:   "your full Gmail address",
		AccessHint: "a Google app password, 16 letters long. You can only make one once 2-Step Verification is on in your Google Account. Changing your Google password deletes your app passwords, so make a new one then.",
		Link:       "https://support.google.com/accounts/answer/185833", LinkText: "Google: sign in with app passwords"},
	{ID: "icloud", Name: "iCloud Mail", Host: "smtp.mail.me.com", Port: 587, Security: "starttls",
		UserHint:   "your full iCloud Mail address, such as name@icloud.com",
		AccessHint: "an app-specific password from your Apple Account. It needs two-factor authentication. Changing your Apple Account password deletes your app-specific passwords, so make a new one then.",
		Link:       "https://support.apple.com/en-us/102654", LinkText: "Apple: app-specific passwords"},
	{ID: "yahoo", Name: "Yahoo Mail", Host: "smtp.mail.yahoo.com", Port: 465, Security: "tls",
		UserHint:   "your full Yahoo address",
		AccessHint: "a Yahoo app password, made on your Account Security page. It keeps working when you change your Yahoo password, so delete it there when you no longer need it.",
		Link:       "https://help.yahoo.com/kb/SLN15241.html", LinkText: "Yahoo: app passwords"},
	{ID: "aol", Name: "AOL Mail", Host: "smtp.aol.com", Port: 465, Security: "tls",
		UserHint:   "your full AOL address",
		AccessHint: "an AOL app password, made on your Account Security page. It keeps working when you change your AOL password, so delete it there when you no longer need it.",
		Link:       "https://help.aol.com/articles/create-and-manage-app-password", LinkText: "AOL: app passwords"},
	{ID: "bt", Name: "BT Email", Host: "mail.btinternet.com", Port: 465, Security: "tls",
		UserHint:   "your full BT email address",
		AccessHint: "your BT email password. BT does not use app passwords.",
		Link:       "https://www.bt.com/help/email/manage-email-account/manual-settings/what-are-the-settings-for-outgoing-and-incoming-bt-email-servers", LinkText: "BT: e-mail server settings"},
	{ID: "brevo", Name: "Brevo", Host: "smtp-relay.brevo.com", Port: 587, Security: "starttls",
		UserHint:   "the SMTP login shown under Settings, SMTP & API in Brevo",
		AccessHint: "a Brevo SMTP key (not an API key). Brevo shows it only once, so copy it straight away.",
		Tip:        "Send from must be a sender address you have added in Brevo.",
		Link:       "https://help.brevo.com/hc/en-us/articles/7959631848850-Create-and-manage-your-SMTP-keys", LinkText: "Brevo: SMTP keys"},
	{ID: "sendgrid", Name: "SendGrid", Host: "smtp.sendgrid.net", Port: 587, Security: "starttls", Username: "apikey",
		UserHint:   "apikey, exactly like that (Ringmeow fills it in)",
		AccessHint: "a SendGrid API key, which starts with SG. SendGrid shows it only once, so copy it straight away.",
		Tip:        "Send from must be a sender address you have verified in SendGrid.",
		Link:       "https://www.twilio.com/docs/sendgrid/ui/account-and-settings/api-keys", LinkText: "SendGrid: API keys"},
	{ID: "mailgun", Name: "Mailgun (US region)", Host: "smtp.mailgun.org", Port: 587, Security: "starttls",
		UserHint:   "the SMTP username of your sending domain, often postmaster@ your domain",
		AccessHint: "that domain's SMTP password (not your API key).",
		Tip:        "Choose Mailgun (EU region) instead if your Mailgun domain is in the EU region.",
		Link:       "https://help.mailgun.com/hc/en-us/articles/203409084-Adding-SMTP-credentials", LinkText: "Mailgun: SMTP credentials"},
	{ID: "mailgun-eu", Name: "Mailgun (EU region)", Host: "smtp.eu.mailgun.org", Port: 587, Security: "starttls",
		UserHint:   "the SMTP username of your sending domain, often postmaster@ your domain",
		AccessHint: "that domain's SMTP password (not your API key).",
		Tip:        "Choose Mailgun (US region) instead if your Mailgun domain is in the US region.",
		Link:       "https://help.mailgun.com/hc/en-us/articles/203409084-Adding-SMTP-credentials", LinkText: "Mailgun: SMTP credentials"},
	{ID: "smtp2go", Name: "SMTP2GO", Host: "mail.smtp2go.com", Port: 587, Security: "starttls",
		UserHint:   "the username of an SMTP user from Sending, SMTP Users in SMTP2GO (not your SMTP2GO login)",
		AccessHint: "that SMTP user's password.",
		Link:       "https://support.smtp2go.com/hc/en-gb/articles/223087627", LinkText: "SMTP2GO: SMTP settings"},
}

// AppPassword reports whether the provider's password is an app password.
func (p mailProvider) AppPassword() bool {
	return strings.Contains(p.AccessHint, "app password") || strings.Contains(p.AccessHint, "app-specific password")
}

// mailProviderByID finds a listed provider; "other" and "" are not listed.
func mailProviderByID(id string) (mailProvider, bool) {
	for _, p := range mailProviders {
		if p.ID == id {
			return p, true
		}
	}
	return mailProvider{}, false
}

// mailProviderFor names the listed provider whose details match the saved
// settings, "other" for any other server, or "" when none is saved.
func mailProviderFor(s alertSettings) string {
	if strings.TrimSpace(s.Host) == "" {
		return ""
	}
	for _, p := range mailProviders {
		if strings.EqualFold(strings.TrimSpace(s.Host), p.Host) && s.Port == p.Port && s.Security == p.Security {
			return p.ID
		}
	}
	return "other"
}

// useMailProvider puts a listed provider's server details into the
// settings. Anything else leaves the typed details alone.
func useMailProvider(s alertSettings, id string) alertSettings {
	p, ok := mailProviderByID(id)
	if !ok {
		return s
	}
	s.Host, s.Port, s.Security = p.Host, p.Port, p.Security
	if p.Username != "" {
		s.Username = p.Username
	}
	return s
}
