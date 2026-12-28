package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

//go:embed admin_assets
var dashboardFiles embed.FS

func christmasTheme(now time.Time) bool { return now.Month() == time.December }

var seasonalTemplateFunctions = template.FuncMap{"christmasTheme": func() bool { return christmasTheme(time.Now()) }}

var dashboardTemplate = template.Must(template.New("dashboard.html").Funcs(seasonalTemplateFunctions).Funcs(template.FuncMap{
	"callerKey":          callerKey,
	"linkedAccountCount": linkedAccountCount,
	"linkWarning":        linkWarning,
	"badgeText":          badgeText,
	"ticked": func(lines []lineChoice) []lineChoice {
		return slices.DeleteFunc(slices.Clone(lines), func(line lineChoice) bool { return !line.Ticked })
	},
	"sipDeviceSummary":   sipDeviceSummary,
	"healthItems":        healthItems,
	"anyRegistered":      anyRegistered,
	"accountCallerLists": accountCallerLists,
	"displayWebAddress":  func(address string) string { return strings.TrimSuffix(address, "/") },
}).ParseFS(dashboardFiles, "admin_assets/dashboard.html"))

var signInTemplate = template.Must(template.New("signin.html").Funcs(seasonalTemplateFunctions).ParseFS(dashboardFiles, "admin_assets/signin.html"))

var mfaTemplate = template.Must(template.New("mfa.html").Funcs(seasonalTemplateFunctions).ParseFS(dashboardFiles, "admin_assets/mfa.html"))

type accountStatus struct {
	CallerPolicy accountCallerPolicy `json:"-"`
	DND          dndSchedule         `json:"-"`
	DNDHistory   []dndHistoryEntry   `json:"-"`
	ID           string
	Number       int
	FriendlyName string
	Rings        []lineChoice `json:"-"`
	identity     string       // linked account identity, never sent to the browser
	liveStatus
}

type liveStatus struct {
	LinkWarning        bool
	LinkRemoved        bool
	OfflineSince       string
	RemovedName        string // number of a link the phone removed, shown until paired again
	CanFix             bool
	CanRemove          bool
	Name               string
	WhatsApp           string
	SIP                string
	Pairing            string
	PairingActive      bool
	CanCancelPairing   bool
	CanSetSIP          bool
	SIPUser            string
	RegisteredSIPUsers string
	AccountSIPPeer     string
	Hidden             bool
	QR                 bool
	QRVersion          uint64
}

var appVersion = "0.1.12"

type dashboardView struct {
	Phones                 phonesView
	GuidePending           bool
	SetupPending           bool
	LinuxSetup             bool
	RestoreSetupAuthorized bool
	Version                string
	InitialView            string
	DNDOverview            string
	GlobalDND              dndSchedule
	CanBackup              bool
	BackupOverTLS          bool
	BackupOpen             bool
	AllowAll               bool
	UnlistedVoicemail      bool
	Blocked                []caller
	BlockWarning           bool
	Ports                  servicePorts
	ShowPorts              bool
	OutgoingCalls          bool
	OutgoingRegion         string
	DiallingRegions        []diallingRegion
	ShowOutgoing           bool
	Alerts                 alertSettings
	AlertPasswordSaved     bool
	AlertDelays            []int
	AlertRingLengths       []int
	CallListDays           []string
	MailProviders          []mailProvider
	MailProvider           string
	AppPasswordNote        string
	ShowAlerts             bool
	Household              bool // signed in with the household password
	HouseholdSet           bool
	AlertsNotSaved         bool // the form has what was typed, not what is in use
	WebhookURLs            string
	WebhookRinging         bool
	WebhookAnswered        bool
	WebhookEnded           bool
	WebhookVoicemail       bool
	LogRows                []logRow
	ShowWebhook            bool
	NextAddress            string
	ReturnView             string // section to open after signing in, already checked

	FormToken             string
	MFAEnabled            bool
	CanRestart            bool
	ConnectionMode        string
	CanToggleHTTP         bool
	HTTPAllowed           bool
	SecondaryWebPort      int
	HTTPSAddress          string
	HTTPAddress           string
	ExpectedSecondaryPort int
	AllowListWarning      bool
	CallerFileIgnored     bool
	Status                liveStatus
	Callers               []caller
	SIPMode               string
	SIPTransport          string
	SIPHost               string
	SIPListenPort         string
	SIPAddress            string
	SIPNetworkAddress     string
	MissingBind           string
	SIPDeviceIP           string
	SIPDeviceStatuses     []sipDeviceStatus
	SIPBrowserIP          string
	SIPLocalOnly          bool
	SIPHomeMode           bool   // any phone on the home network may log in
	SIPHomeNetwork        string // the home network, shown in the SIP setup choices
	AddPhoneAvailable     bool
	AddPhone              addPhoneStatus
	SIPPeer               string
	AdditionalSIPPeers    []netip.Addr
	SIPDeviceNames        map[string]string
	ManagedSIPDevices     bool
	AdditionalSIPPeerText string
	SIPExtension          string
	SharedLineEnabled     bool
	Message               string
	Failed                bool
	PasswordChanged       bool
	ShowPasswords         bool
	Accounts              []accountStatus
	CanAddAccount         bool
	CanScheduleUpdates    bool
	ServerTime            string
	System                systemInfo
	CanPower              bool
	UpdateResult          string
	AutomaticUpdates      bool
	AutomaticUpdateTime   string
	UpdatesOpen           bool
	AvailableUpdate       string
	RecentCalls           []recentCallRow // the overview's latest calls
	MoreCalls             []recentCallRow // the rest, only on the Call history page
	AllCalls              []recentCallRow // the Call history page
	MaxCalls              int
	BackupDue             bool
	LastBackup            string
	LastBackupMail        string
	CanMailBackup         bool
	CanReset              bool // a factory reset, on Debian only
	BackupMailSaved       bool // a backup password is saved
	WhatsNew              string
	UpdatePending         bool
	Voicemail             voicemailView
	Reset                 *resetView // the forgotten password page
	MailReset             bool
	Menu                  menuSettings
	VoicemailOnly         bool // voicemail is on and no home phone is set up: nothing asks for one
	MenuOffer             bool // ask a new installation about the simple view
	ResetMailReady        bool // the e-mail settings it needs are saved
}

// Opens reports whether this visitor's page includes a section.
func (v dashboardView) Opens(page string) bool { return !v.Household || v.Menu.Shows(page) }

// dashboardSection keeps form results on the page where the user submitted them.
func dashboardSection(path, dndID string) string {
	switch path {
	case "/callers", "/blocked-callers", "/call-policy":
		return "callers"
	case "/pair", "/pair/cancel", "/accounts", "/account-sip", "/account-recovery", "/unpair", "/account-callers", "/account-name":
		return "pairing"
	case "/dnd":
		if dndID != "" && dndID != "all" {
			return "pairing"
		}
		return "dnd-all"
	case "/outgoing":
		return "outgoing"
	case "/alerts":
		return "alerts"
	case "/webhook":
		return "webhook"
	case "/phones/rings":
		return "pairing"
	case "/phones/calls-from":
		return "outgoing"
	case "/phones/add", "/phones/remove", "/phones/rename", "/phones/all", "/sip-devices", "/shared-line", "/sip-device-name", "/sip-devices/test-ring", "/sip-devices/add-phone":
		return "sip-setup"
	case "/menu":
		return "menu"
	case "/password", "/password-reset", "/household":
		return "passwords"
	case "/ports":
		return "connection"
	case "/backup", "/restore", "/factory-reset":
		return "backup"
	case "/calls/clear":
		return "call-history"
	case "/log/clear":
		return "log"
	}
	if strings.HasPrefix(path, "/updates/") {
		return "updates"
	}
	if path == "/voicemail" || strings.HasPrefix(path, "/voicemail/") {
		return "voicemail"
	}
	return "overview"
}

func linkedAccountCount(rows []accountStatus) int {
	count := 0
	for _, row := range rows {
		if !row.Hidden && (row.Name != "" || row.WhatsApp == "Connected" || row.WhatsApp == "Reconnecting") {
			count++
		}
	}
	return count
}

// typedAlertsKey holds, in the request's context, alert settings that could
// not be saved, so the page shows them again.
type typedAlertsKey struct{}

func dndOverview(global dndSchedule, rows []accountStatus, now time.Time) string {
	if global.reason(now) != "" {
		return "On for all"
	}
	for _, row := range rows {
		if !row.Hidden && row.DND.reason(now) != "" {
			return "On for some"
		}
	}
	// Quiet hours that are set up but not silencing calls yet say when they
	// next start, so a schedule is not mistaken for being switched off.
	next := global.nextQuiet(now)
	for _, row := range rows {
		if row.Hidden {
			continue
		}
		if at := row.DND.nextQuiet(now); !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	if !next.IsZero() {
		return dndFrom(next, now)
	}
	return "Off"
}

// dndFrom words the next start briefly for the overview badge, in the time
// zone of the schedule it came from: "From 22:00" today, "From Mon 22:00"
// within the week, "From 2 Jan 22:00" within about a year, else with the
// year, "From 2 Jan 2028 22:00".
func dndFrom(at, now time.Time) string {
	today := now.In(at.Location())
	switch {
	case at.Year() == today.Year() && at.YearDay() == today.YearDay():
		return "From " + at.Format("15:04")
	case at.Before(today.AddDate(0, 0, 6)):
		return "From " + at.Format("Mon 15:04")
	case at.Before(today.AddDate(0, 11, 0)):
		return "From " + at.Format("2 Jan 15:04")
	}
	return "From " + at.Format("2 Jan 2006 15:04")
}

// linkWarningDelay keeps short reconnects, such as after a restart, from
// showing the Dashboard warning.
const linkWarningDelay = 2 * time.Minute

func linkWarning(rows []accountStatus) bool {
	for _, row := range rows {
		if row.LinkWarning {
			return true
		}
	}
	return false
}

func offlineTime(since, now time.Time) string {
	if since.YearDay() == now.YearDay() && since.Year() == now.Year() {
		return since.Format("15:04")
	}
	return since.Format("15:04 on 2 January")
}

func (p *pairing) statusSnapshot(registry *registrar) liveStatus {
	connected := p.client.IsLoggedIn()
	now := time.Now()
	p.mu.Lock()
	snapshot := liveStatus{Name: p.name, CanSetSIP: p.paired && !p.active && !p.revoked && p.identity != "", WhatsApp: "Disconnected", SIP: "Waiting for registration", Pairing: p.status, PairingActive: p.active, Hidden: p.cancelled && !p.paired && p.name == "", CanCancelPairing: p.cancelQR != nil && p.name == "" && !p.revoked, QR: len(p.qr) != 0, QRVersion: p.qrVersion}
	snapshot.CanRemove = !connected && !p.active && p.forgetLocal != nil
	snapshot.CanFix = snapshot.CanRemove && (p.paired || p.name != "")
	if connected && !p.revoked {
		snapshot.WhatsApp = "Connected"
	} else if p.paired {
		snapshot.WhatsApp = "Reconnecting"
	}
	if snapshot.WhatsApp == "Connected" {
		p.offlineSince = time.Time{}
	} else if p.offlineSince.IsZero() {
		p.offlineSince = now
	}
	if !snapshot.Hidden && p.name != "" && snapshot.WhatsApp != "Connected" && now.Sub(p.offlineSince) >= linkWarningDelay {
		snapshot.LinkWarning, snapshot.LinkRemoved = true, !p.paired
		snapshot.OfflineSince = offlineTime(p.offlineSince, now)
	} else if !snapshot.Hidden && p.name == "" && !p.paired && p.unlinked != "" && now.Sub(p.unlinkedSince) >= linkWarningDelay {
		// A fresh account that replaced a link the phone removed.
		snapshot.LinkWarning, snapshot.LinkRemoved, snapshot.RemovedName = true, true, p.unlinked
		snapshot.OfflineSince = offlineTime(p.unlinkedSince, now)
	}
	p.mu.Unlock()
	if registry != nil {
		target, state := registry.registrationStatus()
		snapshot.SIP = state
		if state == "Registered" {
			snapshot.SIPUser = target.User
		}
	}
	return snapshot
}

// Some VPNs use the IPv4 shared address space.
var dashboardVPNRange = netip.MustParsePrefix("100.64.0.0/10")

func (p *pairing) dashboardHandler(passwords *adminPasswords, callers *allowedCallers, registry *registrar, accounts *whatsappAccounts, connection dashboardConnection) http.Handler {
	return p.dashboardHandlerWithLoginClock(passwords, callers, registry, accounts, connection, time.Now)
}

func (p *pairing) dashboardHandlerWithLoginClock(passwords *adminPasswords, callers *allowedCallers, registry *registrar, accounts *whatsappAccounts, connection dashboardConnection, loginNow func() time.Time) http.Handler {
	mux := http.NewServeMux()
	formToken := rand.Text()
	sessions := adminSessions{active: make(map[string]adminSession)}
	household := adminSessions{active: make(map[string]adminSession)} // signed in with the household password
	registerMFA(mux, passwords, &sessions, formToken)
	listStatus := func() ([]accountStatus, liveStatus) {
		pairs := []*pairing{p}
		if accounts != nil {
			pairs = accounts.list()
		}
		rows := make([]accountStatus, 0, len(pairs))
		overview := p.statusSnapshot(registry)
		overview.WhatsApp = "Disconnected"
		var registeredUsers []string
		if overview.SIP == "Registered" {
			registeredUsers = append(registeredUsers, overview.SIPUser)
		}
		for i, pair := range pairs {
			route, user := passwords.accountRoute(pair.sipIdentity(), registry)
			status := pair.statusSnapshot(route)
			status.SIPUser = user
			if user == "" && route != registry {
				// The number's own login, switched off for now: show it as
				// Disabled rather than as the shared line, so the admin can
				// still choose Use shared line.
				target, _ := route.registrationStatus()
				status.SIPUser = target.User
			}
			if user != "" && status.SIP == "Waiting for registration" && !status.Hidden && overview.SIP == "Disabled" {
				overview.SIP = "Waiting for registration"
			}
			if user != "" && status.SIP == "Registered" && !status.Hidden {
				registeredUsers = append(registeredUsers, user)
			}
			settings := passwords.snapshot()
			identity := pair.sipIdentity()
			status.AccountSIPPeer = settings.AccountSIP[identity].PeerIP
			rows = append(rows, accountStatus{ID: pair.id, Number: i + 1, FriendlyName: settings.AccountNames[identity], identity: identity, liveStatus: status, CallerPolicy: settings.AccountCallerPolicies[identity], DND: settings.DND[identity], DNDHistory: settings.DNDHistory[identity]})
			if status.WhatsApp == "Connected" || (status.WhatsApp == "Reconnecting" && overview.WhatsApp != "Connected") {
				overview.WhatsApp = status.WhatsApp
			}
		}
		if len(registeredUsers) > 0 {
			overview.SIP = "Registered"
		}
		overview.RegisteredSIPUsers = strings.Join(registeredUsers, ", ")
		return rows, overview
	}
	findAccount := func(id string) *pairing {
		if accounts == nil {
			return p
		}
		return accounts.find(id)
	}
	// voicemailAccounts lists the linked accounts, by the names shown.
	voicemailAccounts := func() []voicemailAccount {
		if accounts == nil {
			return nil
		}
		settings := passwords.snapshot()
		var linked []voicemailAccount
		for _, pair := range accounts.list() {
			if identity := pair.sipIdentity(); identity != "" {
				linked = append(linked, voicemailAccount{ID: pair.id + "-" + shortHash(identity), Name: callLineTitle(accounts, settings, identity), identity: identity})
			}
		}
		return linked
	}
	renderDashboard := func(w http.ResponseWriter, r *http.Request, status int, message string, passwordChanged bool, updateTag string, nextAddress ...string) {
		rows, overview := listStatus()
		view := dashboardView{Version: appVersion, Accounts: rows, CanAddAccount: accounts != nil, FormToken: formToken, CanRestart: p.restart != nil, AllowListWarning: callers.invalidFile(), CallerFileIgnored: callers.fileIgnored() || callers.blocked.fileIgnored(), Status: overview, Callers: callers.list(), Message: message, Failed: status >= 400, PasswordChanged: passwordChanged, ShowPasswords: r.URL.Path == "/password"}
		view.InitialView = dashboardSection(r.URL.Path, r.PostForm.Get("id"))
		if view.HouseholdSet = passwords.snapshot().Household.set(); forHousehold(r) {
			// The main page and the ticked pages, and nothing on them that is
			// about running Ringmeow.
			view.Household = true
		}
		saved := passwords.snapshot()
		view.RecentCalls = recentCallRows(saved.RecentCalls, rows, time.Local)
		view.AllCalls, view.MaxCalls = view.RecentCalls, maxRecentCalls
		if len(view.RecentCalls) > shownRecentCalls {
			view.RecentCalls, view.MoreCalls = view.RecentCalls[:shownRecentCalls], view.RecentCalls[shownRecentCalls:]
		}
		view.UpdatePending = status == http.StatusAccepted && (r.URL.Path == "/updates/install" || r.URL.Path == "/updates/local")
		if !saved.LastBackup.IsZero() {
			view.LastBackup = saved.LastBackup.In(time.Local).Format("2 January 2006")
		}
		if !saved.BackupMail.Sent.IsZero() {
			view.LastBackupMail = saved.BackupMail.Sent.In(time.Local).Format("2 January 2006")
		}
		view.CanMailBackup, view.BackupMailSaved = connection.backupMailer != nil, saved.BackupMail.ready()
		lastBackup := saved.LastBackup
		if saved.BackupMail.Sent.After(lastBackup) {
			lastBackup = saved.BackupMail.Sent
		}
		view.BackupDue = connection.backup != nil && p.restart != nil && (lastBackup.IsZero() || time.Since(lastBackup) > backupReminderAge)
		if saved.SeenVersion != appVersion && !passwords.setupPending() {
			view.WhatsNew = whatsNewSince(saved.SeenVersion, appVersion)
		}
		if r.URL.Path == "/password" && r.PostForm.Get("account") == "sip" && r.PostForm.Get("guide") == "sip" {
			view.InitialView = "sip-setup"
		}
		if r.URL.Path == "/account-callers" {
			for _, row := range rows {
				if row.ID == r.PostForm.Get("id") && row.CanSetSIP {
					view.InitialView = "account-rules-" + row.ID
					break
				}
			}
		}
		view.ConnectionMode = connection.mode
		view.CanToggleHTTP = connection.httpConfigurable
		view.HTTPAllowed = connection.mode == "both" || connection.mode == "http"
		view.SecondaryWebPort = connection.secondaryWebPort
		view.ExpectedSecondaryPort = connection.companionPort()
		host := (&url.URL{Host: r.Host}).Hostname()
		if host != "" && connection.ports.Web != 0 {
			if view.HTTPAllowed {
				port := connection.ports.Web
				if connection.secondaryWebPort == 80 {
					port = 80
				}
				target := url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/"}
				view.HTTPAddress = target.String()
			}
			if connection.mode != "http" {
				port := connection.ports.Web
				if connection.secondaryWebPort == 443 {
					port = 443
				}
				target := url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/"}
				view.HTTPSAddress = target.String()
			}
		}
		view.UpdatesOpen = strings.HasPrefix(r.URL.Path, "/updates/")
		if connection.localAdmin {
			view.CanScheduleUpdates = true
			view.System = readSystemInfo()
			view.CanPower = powerAvailable()
			view.CanReset = connection.backup != nil && p.restart != nil
			view.GuidePending = passwords.snapshot().GuidePending
			if _, err := os.Lstat("/var/lib/ringmeow-update-settings/local-update"); err == nil {
				view.UpdateResult = "Files pending verification or waiting for calls to finish."
			} else if data, err := readUpdateResult(); err == nil {
				view.UpdateResult = string(data)
			}
			view.AvailableUpdate = updateTag
			view.AutomaticUpdates, view.AutomaticUpdateTime = savedUpdateSchedule()
			view.ServerTime = time.Now().Format("15:04 MST")
		}
		view.CanBackup = connection.backup != nil
		if view.CanBackup && connection.backup.resetUncertain.Load() {
			// Nothing here may restart Ringmeow or the computer now, and a backup or
			// restore cannot run either.
			view.CanBackup, view.CanReset, view.CanRestart, view.CanPower, view.BackupDue = false, false, false, false, false
		}
		view.BackupOverTLS = r.TLS != nil
		view.BackupOpen = r.URL.Path == "/backup" || r.URL.Path == "/restore" || r.URL.Path == "/factory-reset"
		settings := passwords.snapshot()
		view.AllowAll = settings.AllowAllCalls
		view.UnlistedVoicemail = settings.UnlistedVoicemail
		view.SharedLineEnabled = !settings.SharedSIPDisabled
		view.OutgoingCalls = settings.OutgoingCalls
		if registry != nil {
			view.Phones = passwords.phonesView(registry, voicemailAccounts())
			for i := range view.Accounts {
				if identity := view.Accounts[i].identity; identity != "" {
					view.Accounts[i].Rings = passwords.ringChoices(registry, identity, view.Phones.Lines)
				}
			}
		}
		view.VoicemailOnly = settings.Voicemail.On && !passwords.phoneSetUp(registry)
		view.Menu, view.MenuOffer = settings.Menu, settings.Menu.Offer && !settings.Menu.Simple
		view.MailReset, view.ResetMailReady = !settings.NoMailReset, settings.Alerts.mailReady()
		view.OutgoingRegion = settings.OutgoingRegion
		view.DiallingRegions = diallingRegions()
		view.ShowOutgoing = r.URL.Path == "/outgoing"
		view.Voicemail = connection.voicemail.view(r.Context(), settings, voicemailAccounts(), forHousehold(r), time.Local)
		view.Alerts = settings.Alerts
		if typed, ok := r.Context().Value(typedAlertsKey{}).(alertSettings); ok {
			view.Alerts, view.AlertsNotSaved = typed, true
		}
		view.AlertPasswordSaved = settings.Alerts.Password != ""
		view.Alerts.Password = ""
		if view.Alerts.Minutes == 0 {
			view.Alerts.Minutes = defaultAlertMinutes
		}
		if view.Alerts.Security == "" {
			view.Alerts.Security = "starttls"
		}
		view.Alerts.DailyAt = view.Alerts.dailyAt()
		view.Alerts.WeeklyAt = view.Alerts.weeklyAt()
		view.Alerts.WeeklyOn = view.Alerts.weeklyOn()
		view.AlertDelays = alertDelays
		view.AlertRingLengths = alertRingLengths
		view.CallListDays = callListDays
		view.MailProviders = mailProviders
		view.MailProvider = mailProviderFor(view.Alerts)
		view.AppPasswordNote = appPasswordNote
		view.ShowAlerts = r.URL.Path == "/alerts"
		view.WebhookURLs = strings.Join(settings.Webhook.URLs, "\n")
		view.WebhookRinging = settings.Webhook.sends(webhookRinging)
		view.WebhookAnswered = settings.Webhook.sends(webhookAnswered)
		view.WebhookEnded = settings.Webhook.sends(webhookEnded)
		view.WebhookVoicemail = settings.Webhook.sends(webhookVoicemail)
		view.ShowWebhook = r.URL.Path == "/webhook"
		view.LogRows = logRows(systemLog.list(), time.Local, time.Now())
		view.GlobalDND = settings.DND[allAccountsDND]
		view.DNDOverview = dndOverview(view.GlobalDND, rows, time.Now())
		view.Ports = connection.ports
		view.SIPTransport = connection.sipProtocol
		view.ShowPorts = r.URL.Path == "/ports"
		if len(nextAddress) != 0 {
			view.NextAddress = nextAddress[0]
		}
		if callers.blocked != nil {
			view.Blocked = callers.blocked.list()
			view.BlockWarning = callers.blocked.invalidFile()
		}
		if registry != nil {
			if connection.sipRecovery {
				view.MissingBind = connection.savedDevices.Bind
			}
			view.SIPExtension = passwords.snapshot().SIPUser
			view.SIPDeviceStatuses = passwords.sipDeviceStatuses(registry)
			view.SIPAddress = registry.listenAddress
			view.SIPHost, view.SIPListenPort, _ = net.SplitHostPort(registry.listenAddress)
			view.SIPLocalOnly = connection.address.IsLoopback()
			primary, approved := registry.devices()
			if primary.IsValid() {
				view.SIPPeer = primary.String()
			}
			if primary.IsValid() && !primary.IsLoopback() {
				view.SIPDeviceIP = view.SIPPeer
			}
			if view.SIPLocalOnly && connection.canConfigureSIP() && connection.lanAddress.IsValid() {
				view.SIPNetworkAddress = netip.AddrPortFrom(connection.lanAddress, port16(connection.ports.SIP)).String()
			}
			view.AdditionalSIPPeers = approved
			view.SIPDeviceNames = passwords.snapshot().SIPDeviceNames
			view.ManagedSIPDevices = connection.canConfigureSIP()
			if home, _ := registry.access.homeNetwork(); home.IsValid() {
				view.SIPHomeMode, view.SIPHomeNetwork = true, home.String()
			} else if network, err := homeNetworkFor(connection); err == nil {
				view.SIPHomeNetwork = network.String()
			}
			// Every phone on the home network can already log in in home-network mode.
			view.AddPhoneAvailable = registry.access != nil && !connection.address.IsLoopback() && !view.SIPHomeMode && view.SIPHomeNetwork != ""
			view.AddPhone = registry.access.addPhoneStatus(time.Now())
			if view.ManagedSIPDevices {
				if remote, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
					ip := remote.Addr().Unmap()
					if ip.Is4() && ip.IsPrivate() {
						view.SIPBrowserIP = ip.String()
					}
				}
			}
			peers := make([]string, len(approved))
			for i, addr := range approved {
				peers[i] = addr.String()
			}
			view.AdditionalSIPPeerText = strings.Join(peers, ", ")
			view.SIPMode = "TLS / SRTP"
			if registry.protocol == "udp" {
				view.SIPMode = "UDP / RTP"
				if sipDigestAlgorithm(registry.protocol) == "MD5" {
					view.SIPMode += " · MD5 Digest"
				}
			}
		}
		if view.Household {
			view.Menu = view.Menu.everyday()
			view.WhatsNew, view.BackupDue, view.GuidePending, view.MenuOffer, view.AvailableUpdate = "", false, false, false, ""
			if status == http.StatusForbidden {
				view.InitialView = "admin-only"
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = dashboardTemplate.Execute(w, view)
	}
	render := func(w http.ResponseWriter, r *http.Request, status int, message string, passwordChanged bool, nextAddress ...string) {
		renderDashboard(w, r, status, message, passwordChanged, "", nextAddress...)
	}
	var setupMu sync.Mutex
	setupRestoring := false
	setupAllowed := func(r *http.Request) bool {
		if connection.localAdmin && r.TLS != nil {
			return true
		}
		remote, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return false
		}
		ip := remote.Addr().Unmap()
		if ip.IsLoopback() {
			if !connection.localAdmin {
				return true
			}
			host := (&url.URL{Host: r.Host}).Hostname()
			address, err := netip.ParseAddr(host)
			return strings.EqualFold(host, "localhost") || err == nil && address.IsLoopback()
		}
		if !connection.localAdmin {
			return ip == connection.address
		}
		return ip.IsPrivate() || dashboardVPNRange.Contains(ip)
	}
	renderLogin := func(w http.ResponseWriter, r *http.Request, status int, message string, nextAddress ...string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		view := dashboardView{Version: appVersion, FormToken: formToken, Message: message, Failed: status >= 400, HouseholdSet: passwords.snapshot().Household.set(), MFAEnabled: len(passwords.snapshot().MFA.Secret) != 0, SetupPending: passwords.setupPending(), LinuxSetup: connection.localAdmin, RestoreSetupAuthorized: connection.localAdmin && setupAllowed(r), CanBackup: connection.backup != nil && p.restart != nil, ManagedSIPDevices: connection.backup != nil && connection.backup.activeDevices != nil}
		if len(nextAddress) != 0 {
			view.NextAddress = nextAddress[0]
		}
		// A wrong password or code keeps the section to go back to.
		if destination := signInDestination(r.PostFormValue("view")); destination != "/" {
			view.ReturnView = strings.TrimPrefix(destination, "/#")
		}
		_ = signInTemplate.Execute(w, view)
	}
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		inHousehold := r.URL.Query().Get("as") != "admin" && household.authorized(r, passwords.snapshot().Household.credential(), false)
		if inHousehold || sessions.authorized(r, passwords.snapshot().sessionCredential(), false) {
			http.Redirect(w, r, signInDestination(r.URL.Query().Get("view")), http.StatusSeeOther) // #nosec G710 -- signInDestination returns "/" or "/#" plus a checked section name, so it never leaves the Dashboard
			return
		}
		message := ""
		if r.URL.Query().Get("setup") == "complete" && !passwords.setupPending() {
			message = "Admin password created. Sign in to Ringmeow."
		} else if r.URL.Query().Get("signedout") == "1" {
			message = "You are signed out, on every device."
		} else if r.URL.Query().Get("signedout") == "here" {
			message = "You are signed out on this device."
		} else if r.URL.Query().Get("signedout") == "update" {
			message = "Sign in to see how the update went."
		} else if r.URL.Query().Get("signedout") == "expired" {
			message = "You were signed out to keep your Dashboard safe. Sign in to carry on where you were."
		} else if r.URL.Query().Get("reset") == "1" {
			message = "Password changed. Sign in with your new password."
		} else if r.URL.Query().Get("mfa") == "disabled" {
			message = "Two-step verification is disabled. Sign in again."
		}
		renderLogin(w, r, http.StatusOK, message)
	})
	loginSlots := make(chan struct{}, 4)
	var limitsMu sync.Mutex
	sources := make(map[netip.Addr]*rate.Limiter)
	global := rate.NewLimiter(rate.Every(3*time.Second), 15)
	allowLogin := func(w http.ResponseWriter, r *http.Request) bool {
		source, _ := netip.ParseAddrPort(r.RemoteAddr)
		ip := source.Addr().Unmap()
		now := loginNow()
		limitsMu.Lock()
		defer limitsMu.Unlock()
		if len(sources) >= 1024 && sources[ip] == nil {
			for key, lim := range sources {
				if lim.TokensAt(now) >= 5 {
					delete(sources, key)
				}
			}
		}
		if sources[ip] == nil && len(sources) < 1024 {
			sources[ip] = rate.NewLimiter(rate.Every(12*time.Second), 5)
		}
		if lim := sources[ip]; lim != nil && lim.AllowN(now, 1) && global.AllowN(now, 1) {
			return true
		}
		w.Header().Set("Retry-After", "12")
		log.Printf("Ringmeow Dashboard authentication rate limited from %s", ip) // #nosec G706 -- a parsed IP address, which cannot contain line breaks
		return false
	}
	registerPasswordReset(mux, newPasswordReset(passwords, connection, loginNow), connection.localAdmin, loginSlots, allowLogin,
		func(w http.ResponseWriter, _ *http.Request, status int, message string, reset resetView) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			_ = signInTemplate.Execute(w, dashboardView{Version: appVersion, FormToken: formToken, Message: message, Failed: status >= 400, Reset: &reset, MFAEnabled: len(passwords.snapshot().MFA.Secret) != 0})
		})
	mux.HandleFunc("POST /password-reset", func(w http.ResponseWriter, r *http.Request) {
		on := r.PostForm.Get("mail-reset") == "yes"
		values := passwords.snapshot()
		if !values.matchesAdmin(r.PostForm.Get("password")) {
			render(w, r, http.StatusForbidden, "The current admin password is incorrect.", false)
			return
		}
		if err := passwords.update(r.Context(), func(v *passwordValues) { v.NoMailReset = !on }); err != nil {
			render(w, r, http.StatusInternalServerError, "The setting could not be saved.", false)
			return
		}
		message := "A forgotten password can now be reset by e-mail."
		if !values.Alerts.mailReady() {
			message = "A forgotten password can be reset by e-mail once the e-mail settings under Alerts are filled in."
		}
		if !on {
			message = "A forgotten password can now only be reset on the server."
		}
		render(w, r, http.StatusOK, message, false)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		select {
		case loginSlots <- struct{}{}:
			defer func() { <-loginSlots }()
		default:
			renderLogin(w, r, http.StatusTooManyRequests, "Try signing in again in a moment.")
			return
		}
		if passwords.setupPending() {
			if !setupMu.TryLock() {
				renderLogin(w, r, http.StatusConflict, "Dashboard setup is already in progress.")
				return
			}
			defer setupMu.Unlock()
			if setupRestoring {
				renderLogin(w, r, http.StatusConflict, "Ringmeow is restarting to restore the backup.")
				return
			}
			if !passwords.setupPending() || !setupAllowed(r) {
				message := "Open the local Dashboard to create the admin password."
				if connection.localAdmin && passwords.setupPending() {
					message = "Use the Dashboard's https:// address to create the admin password."
				}
				renderLogin(w, r, http.StatusForbidden, message)
				return
			}
			if !allowLogin(w, r) {
				renderLogin(w, r, http.StatusTooManyRequests, "Too many setup attempts. Try again in a moment.")
				return
			}
			if err := passwords.changePassword(r.PostForm.Get("setup-code"), r.PostForm.Get("replacement"), r.PostForm.Get("confirmation"), "", nil, connection.localAdmin); err != nil {
				renderLogin(w, r, http.StatusBadRequest, err.Error())
				return
			}
			if path := passwords.setupCodePath; path != "" {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					log.Print("Could not remove the used Dashboard setup code.")
				}
			}
			http.Redirect(w, r, "/login?setup=complete", http.StatusSeeOther)
			return
		}
		if !allowLogin(w, r) {
			renderLogin(w, r, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a moment.")
			return
		}
		credentials, err := passwords.authenticate(r.Context(), r.PostForm.Get("password"), r.PostForm.Get("code"))
		if shared := passwords.snapshot().Household; err == errInvalidAdminPassword && shared.set() {
			if shared.matches(r.PostForm.Get("password")) {
				if !household.create(w, r, shared.credential()) {
					renderLogin(w, r, http.StatusTooManyRequests, "Too many active sessions. Sign out on another device.")
					return
				}
				http.Redirect(w, r, signInDestination(r.PostForm.Get("view")), http.StatusSeeOther) // #nosec G710 -- signInDestination returns "/" or "/#" plus a checked section name, so it never leaves the Dashboard
				return
			}
			err = errInvalidPassword
		}
		if err != nil {
			if err == errInvalidAdminPassword || err == errInvalidPassword || err == errInvalidAdminCode {
				if remote, parseErr := netip.ParseAddrPort(r.RemoteAddr); parseErr == nil {
					ip := remote.Addr().Unmap().WithZone("")
					log.Printf("Ringmeow Dashboard authentication failed from %s", ip) // #nosec G706 -- a parsed IP address, which cannot contain line breaks
				}
			}
			renderLogin(w, r, http.StatusUnauthorized, err.Error())
			return
		}
		if !sessions.create(w, r, credentials.sessionCredential()) {
			renderLogin(w, r, http.StatusTooManyRequests, "Too many active sessions. Sign out on another device.")
			return
		}
		http.Redirect(w, r, signInDestination(r.PostForm.Get("view")), http.StatusSeeOther) // #nosec G710 -- signInDestination returns "/" or "/#" plus a checked section name, so it never leaves the Dashboard
	})
	// The Dashboard sends this when the admin clicks, types or scrolls, at
	// most once a minute, as moving between its sections does not otherwise
	// reach Ringmeow. Reaching here has already restarted the 30 minutes.
	mux.HandleFunc("POST /activity", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	registerHousehold(mux, passwords, render)
	mux.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		if forHousehold(r) { // the admin stays signed in, and so do the others
			household.logout(w, r)
			http.Redirect(w, r, "/login?signedout=here", http.StatusSeeOther)
			return
		}
		household.logoutAll(w, r)
		sessions.logoutAll(w, r)
		http.Redirect(w, r, "/login?signedout=1", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		render(w, r, 200, "", false)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rows, overview := listStatus()
		var newMessages *int // left out if they cannot be counted now
		counting, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		count, latest, err := connection.voicemail.unheard(counting, forHousehold(r))
		if err == nil {
			newMessages = &count
		}
		_ = json.NewEncoder(w).Encode(struct {
			Version string
			liveStatus
			Accounts          []accountStatus
			DNDOverview       string
			LinkedAccounts    int
			SIPDevices        []sipDeviceStatus
			SharedLineEnabled bool
			Extensions        map[string]string
			AddPhone          *addPhoneStatus `json:",omitempty"`
			VoicemailOnly     bool            `json:",omitempty"`
			VoicemailNew      *int            `json:",omitempty"`
			VoicemailLatest   string          `json:",omitempty"`
		}{appVersion, overview, rows, dndOverview(passwords.snapshot().DND[allAccountsDND], rows, time.Now()), linkedAccountCount(rows), passwords.sipDeviceStatuses(registry), !passwords.snapshot().SharedSIPDisabled, passwords.extensionStates(registry, voicemailAccounts()), addPhoneJSON(registry), passwords.snapshot().Voicemail.On && !passwords.phoneSetUp(registry), newMessages, latest})
	})
	assets, _ := fs.Sub(dashboardFiles, "admin_assets")
	for _, filename := range []string{"dashboard.css", "dashboard.js", "setup.js", "theme.js", "login-cartoon.webp", "login-christmas.webp", "ringmeow-logo.svg", "ringmeow-logo-dark.svg", "ringmeow-icon.svg", "favicon.svg"} {
		mux.HandleFunc("GET /"+filename, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, assets, filename)
		})
	}
	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if account == nil {
			http.Error(w, "Reload the dashboard and try again.", http.StatusConflict)
			return
		}
		account.begin()
		http.Redirect(w, r, "/#pairing", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /pair/cancel", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if account == nil {
			http.Error(w, "Reload the dashboard and try again.", http.StatusConflict)
			return
		}
		account.cancelPairing()
		http.Redirect(w, r, "/#pairing", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		if accounts == nil {
			http.NotFound(w, r)
			return
		}
		accounts.add()
		http.Redirect(w, r, "/#pairing", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /account-recovery", func(w http.ResponseWriter, r *http.Request) {
		if accounts == nil {
			http.NotFound(w, r)
			return
		}
		action := r.PostForm.Get("action")
		if action != "fix" && action != "remove" {
			http.Error(w, "Choose Fix or Remove.", http.StatusBadRequest)
			return
		}
		account := accounts.find(r.PostForm.Get("id"))
		if account == nil {
			http.Error(w, "Reload the dashboard and try again.", http.StatusConflict)
			return
		}
		if err := account.forgetDisconnected(r.Context(), action == "fix"); err != nil {
			render(w, r, http.StatusConflict, err.Error(), false)
			return
		}
		if action == "fix" {
			if fresh := accounts.replace(account); fresh != nil {
				fresh.begin()
			}
		} else {
			accounts.remove(account)
		}
		http.Redirect(w, r, "/#pairing", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /unpair", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if account == nil || account.restart == nil {
			render(w, r, http.StatusServiceUnavailable, "Unpairing is unavailable.", false)
			return
		}
		if err := account.unpair(r.Context()); err != nil {
			render(w, r, http.StatusConflict, err.Error(), false)
			return
		}
		if account.reset != nil {
			account.resetAfterUnpair()
			render(w, r, http.StatusOK, "WhatsApp account unpaired.", false)
			return
		}
		render(w, r, http.StatusAccepted, "WhatsApp unpaired. Sign in again after Ringmeow restarts.", false)
		time.AfterFunc(400*time.Millisecond, account.resetAfterUnpair)
	})
	mux.HandleFunc("GET /qr", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.URL.Query().Get("id"))
		if account == nil {
			http.NotFound(w, r)
			return
		}
		account.mu.Lock()
		image, status := account.qr, account.status
		account.mu.Unlock()
		if len(image) == 0 {
			if status == "" {
				status = "No active QR code. Start pairing or refresh."
			}
			http.Error(w, status, 404)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(image)
	})
	editCaller := func(w http.ResponseWriter, r *http.Request) {
		list := callers
		if r.URL.Path == "/blocked-callers" {
			list = callers.blocked
		}
		if list == nil {
			http.NotFound(w, r)
			return
		}
		key := r.PostForm.Get("key")
		var replacement *caller
		switch r.PostForm.Get("action") {
		case "save":
			replacement = &caller{Important: list == callers && r.PostForm.Get("important") == "yes", Phone: strings.TrimSpace(r.PostForm.Get("phone")), LID: strings.TrimSpace(r.PostForm.Get("lid")), Username: strings.TrimSpace(r.PostForm.Get("username"))}
		case "remove":
			if key != "" {
				break
			}
			fallthrough
		default:
			render(w, r, 400, "Choose a caller action.", false)
			return
		}
		if err := list.change(key, replacement); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#callers", http.StatusSeeOther)
	}
	mux.HandleFunc("POST /callers", editCaller)
	mux.HandleFunc("POST /blocked-callers", editCaller)
	mux.HandleFunc("POST /account-name", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if account == nil || account.id != r.PostForm.Get("id") || !account.statusSnapshot(nil).CanSetSIP {
			render(w, r, 400, "Pair this WhatsApp account before naming it.", false)
			return
		}
		if err := passwords.setAccountName(r.Context(), account.sipIdentity(), r.PostForm.Get("name")); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#pairing", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /sip-device-name", func(w http.ResponseWriter, r *http.Request) {
		if err := passwords.setSIPDeviceName(r.Context(), passwords.sipDeviceStatuses(registry), r.PostForm.Get("device"), r.PostForm.Get("name")); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#sip-setup", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /account-callers", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if account == nil || account.id != r.PostForm.Get("id") || !account.statusSnapshot(nil).CanSetSIP {
			render(w, r, 400, "Pair this WhatsApp account before changing caller rules.", false)
			return
		}
		identity := account.sipIdentity()
		var err error
		switch r.PostForm.Get("action") {
		case "mode":
			err = passwords.setAccountCallerMode(r.Context(), identity, r.PostForm.Get("mode"))
		case "save":
			replacement := &caller{Phone: strings.TrimSpace(r.PostForm.Get("phone")), LID: strings.TrimSpace(r.PostForm.Get("lid")), Username: strings.TrimSpace(r.PostForm.Get("username")), Important: r.PostForm.Get("important") == "yes"}
			err = passwords.editAccountCaller(r.Context(), identity, r.PostForm.Get("list"), r.PostForm.Get("key"), replacement)
		case "remove":
			err = passwords.editAccountCaller(r.Context(), identity, r.PostForm.Get("list"), r.PostForm.Get("key"), nil)
		default:
			err = errors.New("Choose a caller action.")
		}
		if err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#account-rules-"+account.id, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /dnd", func(w http.ResponseWriter, r *http.Request) {
		scope := r.PostForm.Get("id")
		identity := allAccountsDND
		if scope != "all" {
			account := findAccount(scope)
			if account == nil || account.sipIdentity() == "" {
				render(w, r, 400, "Pair this WhatsApp account first.", false)
				return
			}
			identity = account.sipIdentity()
		}
		schedule := dndSchedule{Zone: strings.TrimSpace(r.PostForm.Get("zone")),
			Manual: r.PostForm.Get("manual") == "yes",
			Weekly: strings.TrimSpace(r.PostForm.Get("weekly")), Calendar: strings.TrimSpace(r.PostForm.Get("calendar"))}
		switch r.PostForm.Get("action") {
		case "30":
			schedule.Until = time.Now().Add(30 * time.Minute)
		case "60":
			schedule.Until = time.Now().Add(time.Hour)
		case "clear":
		case "save":
			if input := r.PostForm.Get("until"); input != "" {
				loc, err := schedule.location()
				if err != nil {
					render(w, r, 400, "Enter a valid time zone.", false)
					return
				}
				schedule.Until, err = dndTimeInLocation(input, loc)
				if err != nil {
					render(w, r, 400, err.Error(), false)
					return
				}
			}
		default:
			render(w, r, 400, "Choose a Do Not Disturb action.", false)
			return
		}
		if err := passwords.saveDND(r.Context(), identity, schedule); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#dnd-"+scope, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /call-policy", func(w http.ResponseWriter, r *http.Request) {
		mode := r.PostForm.Get("mode")
		if mode != "allow-list" && mode != "all" {
			render(w, r, 400, "Choose a call policy.", false)
			return
		}
		if err := passwords.setCallPolicy(r.Context(), mode == "all", r.PostForm.Get("unlisted-voicemail") == "yes"); err != nil {
			render(w, r, 500, err.Error(), false)
			return
		}
		http.Redirect(w, r, "/#callers", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /outgoing", func(w http.ResponseWriter, r *http.Request) {
		enabled := r.PostForm.Get("outgoing-calls") == "yes"
		err := passwords.saveOutgoingCalls(r.Context(), enabled, r.PostForm.Get("outgoing-region"), r.PostForm.Get("password"))
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		message := "Outgoing WhatsApp calls are disabled."
		if enabled {
			message = "Outgoing WhatsApp calls are enabled."
		}
		render(w, r, http.StatusOK, message, false)
	})
	// "Ring my phones": rings each connected phone line once so a new user
	// can check setup without waiting for a WhatsApp call.
	phoneTest := func(w http.ResponseWriter, r *http.Request) {
		if accounts == nil {
			render(w, r, http.StatusNotFound, "Ringing cannot be tested here.", false)
			return
		}
		var more []*registrar
		if accounts.testLines != nil {
			more = accounts.testLines()
		}
		message, ok := startPhoneTest(accounts.list(), accounts.lineRoute, accounts.ringLine, more...)
		status := http.StatusOK
		if !ok {
			status = http.StatusConflict
		}
		render(w, r, status, message, false)
	}
	mux.HandleFunc("POST /test-ring", phoneTest)
	registerMenu(mux, passwords, render)
	registerPhones(mux, passwords, registry, findAccount, voicemailAccounts, render)
	voicemailRoutes(mux, connection.voicemail, passwords, voicemailAccounts, render)
	mux.HandleFunc("POST /calls/clear", func(w http.ResponseWriter, r *http.Request) {
		if err := passwords.clearCalls(r.Context()); err != nil {
			render(w, r, 500, "Could not clear the call list. Try again.", false)
			return
		}
		render(w, r, 200, "The call history was cleared.", false)
	})
	mux.HandleFunc("POST /whats-new", func(w http.ResponseWriter, r *http.Request) {
		if err := passwords.update(r.Context(), func(v *passwordValues) { v.SeenVersion = appVersion }); err != nil {
			render(w, r, 500, "Could not save this change. Try again.", false)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /sip-devices/test-ring", phoneTest)
	mux.HandleFunc("POST /sip-devices/add-phone", func(w http.ResponseWriter, r *http.Request) {
		if registry == nil || registry.access == nil || connection.address.IsLoopback() {
			render(w, r, http.StatusConflict, "Set up SIP on your home network first: choose how phones connect under Set up a SIP device.", false)
			return
		}
		if r.PostForm.Get("action") == "stop" {
			registry.access.stopAddPhone()
			render(w, r, http.StatusOK, "Stopped waiting for a new phone.", false)
			return
		}
		if home, _ := registry.access.homeNetwork(); home.IsValid() {
			render(w, r, http.StatusConflict, "Add a phone is not needed: any phone on your home network can already log in with the SIP username and password.", false)
			return
		}
		network, _ := homeNetworkFor(connection)
		until, err := registry.access.startAddPhone(network, time.Now())
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		render(w, r, http.StatusOK, "Waiting for a new phone until "+until.Local().Format("15:04")+". On the phone, enter the Server, Port, Username and SIP password shown in Phone settings. Ringmeow keeps the first phone that logs in with a correct password.", false)
	})
	mux.HandleFunc("POST /alerts", func(w http.ResponseWriter, r *http.Request) {
		port, _ := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("alert-port")))
		minutes, _ := strconv.Atoi(r.PostForm.Get("alert-minutes"))
		ringSeconds, _ := strconv.Atoi(r.PostForm.Get("alert-ring-seconds"))
		requested := alertSettings{
			Ring:        r.PostForm.Get("alert-ring") == "yes",
			Enabled:     r.PostForm.Get("alerts") == "yes",
			To:          r.PostForm.Get("alert-to"),
			From:        r.PostForm.Get("alert-from"),
			Host:        r.PostForm.Get("alert-host"),
			Port:        port,
			Security:    r.PostForm.Get("alert-security"),
			Username:    r.PostForm.Get("alert-username"),
			Password:    r.PostForm.Get("alert-password"),
			Minutes:     minutes,
			RingSeconds: ringSeconds,
			// Call history e-mails.
			Missed:         r.PostForm.Get("call-missed") == "yes",
			MissedSilenced: r.PostForm.Get("call-missed-silenced") == "yes",
			Blocked:        r.PostForm.Get("call-blocked") == "yes",
			PhoneOffline:   r.PostForm.Get("phone-offline") == "yes",
			Updates:        r.PostForm.Get("update-mail") == "yes",
			Daily:          r.PostForm.Get("call-daily") == "yes",
			DailyAt:        strings.TrimSpace(r.PostForm.Get("call-daily-at")),
			Weekly:         r.PostForm.Get("call-weekly") == "yes",
			WeeklyOn:       r.PostForm.Get("call-weekly-on"),
			WeeklyAt:       strings.TrimSpace(r.PostForm.Get("call-weekly-at")),
			QuietDays:      r.PostForm.Get("call-quiet-days") == "yes",
			BackupMail:     connection.backupMailer != nil && r.PostForm.Get("backup-mail") == "yes",
			BackupMonthly:  r.PostForm.Get("backup-mail-every") == "month",
		}
		requested = useMailProvider(requested, r.PostForm.Get("alert-provider"))
		backupPassword := r.PostForm.Get("backup-mail-password")
		err := checkBackupMailPassword(requested.BackupMail, passwords.snapshot().BackupMail.ready(), backupPassword, r.PostForm.Get("backup-mail-confirm"))
		var backupKey *backupMail
		if admin := r.PostForm.Get("password"); err == nil && requested.BackupMail && backupPassword != "" {
			if passwords.snapshot().matchesAdmin(admin) {
				var made backupMail
				made, err = newBackupMailKey(backupPassword)
				backupKey = &made
			} else {
				err = errAlertAdmin(admin)
			}
		}
		if err == nil {
			err = passwords.saveAlertsAndBackupKey(r.Context(), requested, r.PostForm.Get("password"), backupKey)
		}
		if err != nil {
			// The page keeps what was typed, except the passwords.
			render(w, r.WithContext(context.WithValue(r.Context(), typedAlertsKey{}, requested)), http.StatusBadRequest, err.Error(), false)
			return
		}
		saved := passwords.snapshot().Alerts
		message := "Alert settings saved."
		if action := r.PostForm.Get("action"); action == "test-ring" {
			result, ok := startTestRing(accounts)
			status := http.StatusOK
			if !ok {
				status = http.StatusBadRequest
			}
			render(w, r, status, "Settings saved. "+result, false)
			return
		} else if action == "test-backup" && connection.backupMailer != nil {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Minute))
			if !saved.BackupMail || !saved.mailReady() {
				render(w, r, http.StatusBadRequest, "Settings saved. Tick E-mail me an encrypted backup and fill in the e-mail settings first.", false)
				return
			}
			to, err := connection.backupMailer.mail(r.Context(), time.Now())
			if err != nil {
				render(w, r, http.StatusBadGateway, "Settings saved. The backup could not be e-mailed. "+err.Error(), false)
				return
			}
			render(w, r, http.StatusOK, "Settings saved. A backup was e-mailed to "+to+".", false)
			return
		} else if kind, found := strings.CutPrefix(action, "test-"); found {
			settings := passwords.snapshot()
			subject, text, ok := sampleMail(kind, settings, time.Now(), time.Local, func(account string) string {
				return callLineTitle(accounts, settings, account)
			}, func() string { return ringmeowHealth(accounts, passwords, registry) })
			if !ok {
				render(w, r, http.StatusBadRequest, "Settings saved. Unknown test.", false)
				return
			}
			if !saved.mailReady() {
				render(w, r, http.StatusBadRequest, "Settings saved. Fill in the e-mail settings before sending a test.", false)
				return
			}
			if err := sendAlertEmail(r.Context(), saved, subject, text); err != nil {
				render(w, r, http.StatusBadGateway, "Settings saved. The test e-mail could not be sent. "+err.Error(), false)
				return
			}
			render(w, r, http.StatusOK, "Settings saved. A test e-mail was sent to "+saved.To+".", false)
			return
		}
		if r.PostForm.Get("action") == "test" {
			if !saved.Ring && !saved.mailReady() {
				render(w, r, http.StatusBadRequest, "Settings saved. Fill in the e-mail settings or tick Ring my phones before sending a test.", false)
				return
			}
			// Test each chosen channel on its own and report each result.
			var tested []string
			status := http.StatusOK
			if saved.mailReady() {
				if err := sendAlertEmail(r.Context(), saved, "Ringmeow: test e-mail", "This is a test e-mail from Ringmeow.\n\nThe e-mails you ticked under Alerts in the Ringmeow Dashboard come to this address.\n\nThis message was sent by Ringmeow."); err != nil {
					status = http.StatusBadGateway
					tested = append(tested, "The test e-mail could not be sent. "+err.Error())
				} else {
					tested = append(tested, "A test e-mail was sent to "+saved.To+".")
				}
			} else {
				tested = append(tested, "No test e-mail was sent, because the e-mail settings are not filled in.")
			}
			if saved.Ring {
				result, ok := startTestRing(accounts)
				if !ok && status == http.StatusOK {
					status = http.StatusBadRequest
				}
				tested = append(tested, result)
			} else {
				tested = append(tested, "Your phones were not rung, because Ring my phones is not ticked.")
			}
			render(w, r, status, "Settings saved. "+strings.Join(tested, " "), false)
			return
		}
		render(w, r, http.StatusOK, message, false)
	})
	mux.HandleFunc("POST /log/clear", func(w http.ResponseWriter, r *http.Request) {
		if err := systemLog.clear(r.Context()); err != nil {
			log.Print("The Dashboard log was cleared, but saving that failed; trying again shortly.")
			render(w, r, http.StatusInternalServerError, "The log was cleared here, but could not be saved yet. Ringmeow will try again shortly.", false)
			return
		}
		log.Print("The Dashboard log was cleared.")
		render(w, r, http.StatusOK, "Log cleared.", false)
	})
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		// A page from before 1.0.22 has no event choices: keep the saved ones.
		keepEvents := r.PostForm.Get("webhook-events") != "shown"
		if err := passwords.saveWebhookSettings(r.Context(), r.PostForm.Get("webhook-urls"), r.PostForm["webhook-event"], keepEvents, r.PostForm.Get("password")); err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		saved := passwords.snapshot().Webhook
		if r.PostForm.Get("action") == "test" {
			result, ok := testWebhooks(r.Context(), webhookClient(), saved.URLs, time.Now())
			status := http.StatusOK
			if !ok {
				status = http.StatusBadGateway
			}
			render(w, r, status, "Webhook saved. "+result, false)
			return
		}
		if len(saved.URLs) == 0 {
			render(w, r, http.StatusOK, "Webhook saved. It is off, because no address is entered.", false)
			return
		}
		render(w, r, http.StatusOK, "Webhook saved.", false)
	})
	mux.HandleFunc("POST /ports", func(w http.ResponseWriter, r *http.Request) {
		if p.restart == nil || !connection.address.IsValid() {
			http.NotFound(w, r)
			return
		}
		web, webErr := strconv.Atoi(r.PostForm.Get("web"))
		sip, sipErr := strconv.Atoi(r.PostForm.Get("sip"))
		if webErr != nil || sipErr != nil {
			render(w, r, 400, "Enter numeric ports.", false)
			return
		}
		requested := servicePorts{Web: web, SIP: sip}
		protocol := connection.sipProtocol
		if selected := r.PostForm.Get("sip-transport"); connection.canConfigureSIP() && selected != "" {
			if selected != "udp" && selected != "tls" {
				render(w, r, 400, "Choose UDP or TLS for SIP transport.", false)
				return
			}
			protocol = selected
		}
		transportChanged := protocol != connection.sipProtocol
		httpDisabled := connection.savedHTTPDisabled
		if connection.httpConfigurable && r.PostForm.Get("http-setting") == "1" {
			httpDisabled = r.PostForm.Get("allow-http") != "yes"
		}
		httpChanged := httpDisabled != connection.savedHTTPDisabled
		if httpChanged && httpDisabled && r.TLS == nil {
			render(w, r, 400, "To turn off HTTP, sign in over HTTPS first, then save this setting.", false)
			return
		}
		if requested == connection.ports && !transportChanged && !httpChanged {
			http.Redirect(w, r, "/#connection", http.StatusSeeOther)
			return
		}
		available := connection
		if transportChanged {
			available.sipProtocol = protocol
			available.ports.SIP = 0
			if protocol == "tls" {
				if _, _, err := loadSIPTLS(connection.certificates); err != nil {
					render(w, r, 400, err.Error(), false)
					return
				}
			}
		}
		if err := available.checkPorts(requested, connection.address); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		if !restartConfirmed(r) {
			render(w, r, 400, restartNotConfirmed, false)
			return
		}
		if err := syncSIPFirewall(r.Context(), connection.firewallSocket, protocol, requested.SIP, true); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		if err := passwords.savePorts(r.Context(), connection, requested, protocol, r.PostForm.Get("password"), httpDisabled); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		current := url.URL{Host: r.Host}
		address := url.URL{Scheme: "http", Host: net.JoinHostPort(current.Hostname(), strconv.Itoa(web)), Path: "/"}
		if r.TLS != nil || httpDisabled {
			address.Scheme = "https"
		}
		message := "Ringmeow is restarting. Open the dashboard at the address below."
		if sip != connection.ports.SIP || transportChanged {
			message += " Update the port or transport on each SIP device and wait for registration."
		}
		render(w, r, http.StatusAccepted, message, false, address.String())
		time.AfterFunc(400*time.Millisecond, p.restart)
	})
	if backup := connection.backup; backup != nil {
		backupAction := func(w http.ResponseWriter, r *http.Request) {
			setupRestore := r.URL.Path == "/restore" && r.URL.Query().Get("setup") == "restore"
			show := func(status int, message string, nextAddress ...string) {
				if setupRestore {
					renderLogin(w, r, status, message, nextAddress...)
					return
				}
				render(w, r, status, message, false, nextAddress...)
			}
			if setupRestore {
				if !setupMu.TryLock() {
					show(http.StatusConflict, "Dashboard setup is already in progress.")
					return
				}
				defer setupMu.Unlock()
				if setupRestoring || !setupAllowed(r) || !passwords.setupPending() {
					show(http.StatusForbidden, "Open Restore from backup on the Ringmeow Dashboard from the server, a private LAN, or a VPN.")
					return
				}
				if !allowLogin(w, r) || (!connection.localAdmin && !passwords.snapshot().matchesAdmin(r.PostForm.Get("setup-code"))) {
					show(http.StatusUnauthorized, "Setup could not be authorized. Try again later.")
					return
				}
			} else if !passwords.snapshot().matchesAdmin(r.PostForm.Get("password")) {
				render(w, r, 400, "The current admin password is incorrect.", false)
				return
			}
			if !backup.mu.TryLock() {
				show(409, "A backup or restore is already in progress.")
				return
			}
			defer backup.mu.Unlock()

			passphrase := r.PostForm.Get("passphrase")
			if r.URL.Path == "/backup" {
				if passphrase != r.PostForm.Get("confirm-passphrase") || len(passphrase) < 16 || len(passphrase) > 256 {
					render(w, r, 400, "Enter and confirm a backup passphrase of 16 to 256 characters.", false)
					return
				}
				if callers.invalidFile() || callers.blocked.invalidFile() {
					render(w, r, 409, "Correct the unreadable caller list before making a backup.", false)
					return
				}
				lists := backupLists{Allow: callers.list(), Block: callers.blocked.list()}
				data, err := backup.download(r.Context(), lists, connection.ports, passphrase)
				if err != nil {
					render(w, r, 500, "Could not create the encrypted backup. Check available storage and backup size.", false)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Disposition", "attachment; filename=ringmeow-"+time.Now().UTC().Format("20060102-150405")+".ringmeow-backup")
				if _, err := w.Write(data); err == nil { // #nosec G705 -- an encrypted backup file sent as a download (octet-stream attachment), not a page
					if err := passwords.update(r.Context(), func(v *passwordValues) { v.LastBackup = time.Now().UTC() }); err != nil {
						log.Print("Could not record the backup time")
					}
				}
				return
			}
			if p.restart == nil || r.PostForm.Get("replace") != "yes" {
				show(400, "Confirm that this backup will replace the current Ringmeow data.")
				return
			}
			data, _ := r.Context().Value(restoreDataKey{}).([]byte)
			access := restoreDashboardAccess{HTTPSRequest: r.TLS != nil}
			ports, restoredAddress, err := backup.prepareRestore(r.Context(), data, passphrase, connection,
				strings.TrimSpace(r.PostForm.Get("restore-sip-device")), r.PostForm.Get("restore-local-only") == "yes", r.PostForm.Get("restore-free-ports") == "yes", &access)
			if err != nil {
				show(400, "Restore could not be prepared. "+err.Error())
				return
			}
			web := connection.ports.Web
			if ports.Web != 0 {
				web = ports.Web
			}
			current := url.URL{Host: r.Host}
			host := current.Hostname()
			if !connection.localAdmin && restoredAddress.IsValid() && restoredAddress != connection.address {
				host = restoredAddress.String()
			}
			address := url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(web)), Path: "/"}
			if r.TLS != nil || access.HTTPDisabled {
				address.Scheme = "https"
			}
			if setupRestore {
				setupRestoring = true
			}
			message := "The backup is ready. Ringmeow is restarting to apply it. Sign in with the credentials from the backup."
			if ports.SIP != 0 && ports.SIP != connection.ports.SIP {
				message += fmt.Sprintf(" The SIP port after restart will be %d.", ports.SIP)
			}
			if restoredAddress.IsLoopback() && connection.canConfigureSIP() {
				message += " SIP is local to this PC. Add a network SIP device in the Dashboard to create inbound firewall rules."
			}
			show(202, message, address.String())
			time.AfterFunc(400*time.Millisecond, p.restart)
		}
		mux.HandleFunc("POST /backup", backupAction)
		mux.HandleFunc("POST /restore", backupAction)
	}
	mux.HandleFunc("POST /updates/local", func(w http.ResponseWriter, r *http.Request) {
		if !connection.localAdmin {
			http.NotFound(w, r)
			return
		}
		if err := queueLocalUpdate(r, "/var/lib/ringmeow-update-settings"); err != nil {
			render(w, r, http.StatusBadRequest, "Choose one valid Ringmeow offline archive (.tar) and wait for any pending upload to finish.", false)
			return
		}
		render(w, r, http.StatusAccepted, "Update file received. Ringmeow checks that it is genuine and newer, then installs it, which takes a few minutes. Afterwards, check the version at the bottom of the menu.", false)
	})
	mux.HandleFunc("POST /updates/settings", func(w http.ResponseWriter, r *http.Request) {
		if !connection.localAdmin {
			http.NotFound(w, r)
			return
		}
		enabled := r.PostForm.Get("automatic-updates") == "yes"
		at := r.PostForm.Get("update-time")
		if enabled && !validUpdateTime(at) {
			render(w, r, http.StatusBadRequest, "Choose a daily update time.", false)
			return
		}
		if err := saveUpdateSchedule(enabled, at); err != nil {
			render(w, r, http.StatusInternalServerError, "Could not save automatic update settings.", false)
			return
		}
		message := "Automatic updates are off."
		if enabled {
			message = "Automatic updates are on. Ringmeow will check daily at " + at + " server time."
		}
		render(w, r, http.StatusOK, message, false)
	})
	mux.HandleFunc("POST /updates/check", func(w http.ResponseWriter, r *http.Request) {
		message, tag, err := dashboardUpdateStatus(r.Context(), appVersion)
		if err != nil {
			render(w, r, http.StatusBadGateway, "Could not check GitHub for a Ringmeow update. Try again later.", false)
			return
		}
		renderDashboard(w, r, http.StatusOK, message, false, tag)
	})
	mux.HandleFunc("POST /updates/install", func(w http.ResponseWriter, r *http.Request) {
		if !connection.localAdmin {
			http.NotFound(w, r)
			return
		}
		message, latest, err := dashboardUpdateStatus(r.Context(), appVersion)
		if err != nil {
			render(w, r, http.StatusBadGateway, "Could not confirm the latest Ringmeow release. Try again later.", false)
			return
		}
		if latest == "" || r.PostForm.Get("version") != latest {
			renderDashboard(w, r, http.StatusConflict, message, false, latest)
			return
		}

		if err := saveAdminFile(manualUpdatePath, latest); err != nil {
			renderDashboard(w, r, http.StatusInternalServerError, "Could not schedule the update. Try again later.", false, latest)
			return
		}
		render(w, r, http.StatusAccepted, "Hang on to your handset! Update requested. Ringmeow waits for any active call to finish, verifies the update and then restarts if it installs.", false)
	})
	registerReset(mux, connection, passwords, accounts.logoutEverywhere, p.restart, render)
	mux.HandleFunc("POST /restart", func(w http.ResponseWriter, r *http.Request) {
		if p.restart == nil {
			render(w, r, http.StatusServiceUnavailable, "Restart is unavailable.", false)
			return
		}
		if callers.pendingFileError() != nil || callers.blocked.pendingFileError() != nil {
			render(w, r, http.StatusBadRequest, "The saved caller list is invalid. Correct it before restarting.", false)
			return
		}
		render(w, r, http.StatusAccepted, "Restarting Ringmeow. Sign in again when the page returns.", false)
		time.AfterFunc(400*time.Millisecond, p.restart)
	})
	mux.HandleFunc("POST /system/power", func(w http.ResponseWriter, r *http.Request) {
		if !connection.localAdmin || !powerAvailable() || connection.backup != nil && connection.backup.resetUncertain.Load() {
			render(w, r, http.StatusServiceUnavailable, "Shutting down or restarting the machine is not available here.", false)
			return
		}
		action := r.PostForm.Get("action")
		words := map[string]string{"shutdown": "SHUTDOWN", "reboot": "RESTART"}
		word, ok := words[action]
		if !ok {
			render(w, r, http.StatusBadRequest, "Choose Shut down or Restart machine.", false)
			return
		}
		if r.PostForm.Get("confirmation") != word {
			render(w, r, http.StatusBadRequest, "Cancelled. Type "+word+" exactly to confirm.", false)
			return
		}
		if err := powerRequest(action); err != nil {
			log.Printf("Ringmeow could not request machine %s: %v", action, err) // #nosec G706 -- action is one of two fixed words checked above
			render(w, r, http.StatusInternalServerError, "The request could not be saved. Nothing was changed.", false)
			return
		}
		log.Printf("Ringmeow Dashboard requested machine %s", action) // #nosec G706 -- action is one of two fixed words checked above
		message := "The machine is shutting down. Calls have ended. Turn it back on at the machine itself."
		if action == "reboot" {
			message = "The machine is restarting. Calls have ended. Sign in again when it is back, usually within a few minutes."
		}
		render(w, r, http.StatusAccepted, message, false)
	})
	mux.HandleFunc("POST /guide/finish", func(w http.ResponseWriter, r *http.Request) {
		if !connection.localAdmin {
			http.NotFound(w, r)
			return
		}
		if err := passwords.finishGuide(r.Context()); err != nil {
			http.Error(w, "Unable to save setup progress", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /shared-line", func(w http.ResponseWriter, r *http.Request) {
		if registry == nil {
			http.NotFound(w, r)
			return
		}
		enabled := r.PostForm.Get("enabled")
		if enabled != "yes" && enabled != "no" {
			render(w, r, 400, "Choose whether the shared SIP line is enabled.", false)
			return
		}
		if err := passwords.setSharedLineEnabled(r.Context(), registry, enabled == "yes"); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		message := "Shared SIP line disabled. Dedicated SIP accounts are unchanged."
		if enabled == "yes" {
			message = "Shared SIP line enabled. Register the shared extension on your SIP device."
		}
		render(w, r, 200, message, false)
	})
	mux.HandleFunc("POST /sip-devices", func(w http.ResponseWriter, r *http.Request) {
		if !connection.canConfigureSIP() || !connection.address.IsValid() || p.restart == nil {
			http.NotFound(w, r)
			return
		}
		deviceIP := strings.TrimSpace(r.PostForm.Get("default-peer"))
		home := r.PostForm.Get("sip-access") == "home"
		if home {
			// The address fields are hidden in home-network mode but still sent.
			deviceIP = ""
		}
		bind := connection.address
		var err error
		switch {
		case connection.managedHostFirewall:
		case home:
			bind, err = homeSIPBind(connection)
		default:
			bind, err = selectSIPListeningAddress(deviceIP, connection.ports.SIP)
		}
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		devices := sipDevices{Bind: bind.String(), Default: deviceIP, Additional: strings.TrimSpace(r.PostForm.Get("additional-peers"))}
		if home {
			devices.Additional, devices.Home = "", true
		}
		if !restartConfirmed(r) {
			render(w, r, 400, restartNotConfirmed, false)
			return
		}
		if err := passwords.saveSIPDevices(r.Context(), connection, devices, r.PostForm.Get("password")); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		destination := url.URL{Scheme: scheme, Host: net.JoinHostPort(connection.webAddress(bind).String(), strconv.Itoa(connection.ports.Web)), Path: "/"}
		if connection.localAdmin {
			destination.Host = r.Host
		}
		render(w, r, 202, "SIP devices saved. Ringmeow is restarting and will update its managed firewall rules.", false, destination.String())
		time.AfterFunc(400*time.Millisecond, p.restart)
	})
	mux.HandleFunc("POST /sip-devices/remove", func(w http.ResponseWriter, r *http.Request) {
		if registry == nil || !connection.canConfigureSIP() {
			http.NotFound(w, r)
			return
		}
		device := strings.TrimSpace(r.PostForm.Get("device"))
		addr, err := netip.ParseAddr(device)
		if err != nil || !validSIPDeviceKey(device) {
			render(w, r, 400, errPhoneNotListed.Error(), false)
			return
		}
		if home, _ := registry.access.homeNetwork(); home.IsValid() {
			if !passwords.forgetHomePhone(r.Context(), registry, addr) {
				render(w, r, 400, errPhoneNotListed.Error(), false)
				return
			}
			render(w, r, http.StatusOK, "Phone removed. If it still has the SIP account set up, it comes back the next time it logs in. To remove it for good, delete the SIP account on the phone, or change its SIP password under Passwords.", false)
			return
		}
		if !connection.address.IsValid() || p.restart == nil {
			http.NotFound(w, r)
			return
		}
		devices, err := devicesWithout(registry, connection.address, addr)
		if err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		if !restartConfirmed(r) {
			render(w, r, 400, restartNotConfirmed, false)
			return
		}
		if err := passwords.saveSIPDevices(r.Context(), connection, devices, r.PostForm.Get("password")); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		passwords.clearSIPDeviceName(r.Context(), device)
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		destination := url.URL{Scheme: scheme, Host: net.JoinHostPort(connection.webAddress(connection.address).String(), strconv.Itoa(connection.ports.Web)), Path: "/"}
		if connection.localAdmin {
			destination.Host = r.Host
		}
		render(w, r, 202, "Phone removed. Ringmeow is restarting and will update its managed firewall rules.", false, destination.String())
		time.AfterFunc(400*time.Millisecond, p.restart)
	})
	mux.HandleFunc("POST /account-sip", func(w http.ResponseWriter, r *http.Request) {
		account := findAccount(r.PostForm.Get("id"))
		if accounts == nil || registry == nil || account == nil || !account.statusSnapshot(nil).CanSetSIP {
			render(w, r, http.StatusConflict, "Pair this WhatsApp account before changing its SIP settings.", false)
			return
		}
		switch r.PostForm.Get("action") {
		case "save", "shared":
		default:
			render(w, r, http.StatusBadRequest, "Choose a SIP settings action.", false)
			return
		}
		useShared := r.PostForm.Get("action") == "shared"
		err := passwords.changeAccountSIP(r.Context(), registry, account.sipIdentity(), r.PostForm.Get("current"),
			strings.TrimSpace(r.PostForm.Get("sip-user")), r.PostForm.Get("replacement"), r.PostForm.Get("confirmation"), strings.TrimSpace(r.PostForm.Get("sip-peer")), useShared)
		if err != nil {
			render(w, r, http.StatusBadRequest, err.Error(), false)
			return
		}
		message := "Dedicated SIP credentials saved. Set up the matching account on your SIP device and wait for registration."
		if useShared {
			message = "This account now uses the shared SIP line."
		}
		render(w, r, http.StatusOK, message, false)
	})
	mux.HandleFunc("POST /password", func(w http.ResponseWriter, r *http.Request) {
		account := r.PostForm.Get("account")
		var sip *registrar
		var message string
		switch account {
		case "admin":
			message = "Admin password changed. Open the dashboard and sign in with the new password."
		case "sip":
			if registry != nil {
				sip = registry
				message = "SIP credentials saved. Enter the same username and password on your SIP device and wait for registration."
				break
			}
			fallthrough
		default:
			render(w, r, 400, "Choose a password to change.", false)
			return
		}
		if err := passwords.change(r.PostForm.Get("current"), r.PostForm.Get("replacement"), r.PostForm.Get("confirmation"), strings.TrimSpace(r.PostForm.Get("sip-user")), sip); err != nil {
			render(w, r, 400, err.Error(), false)
			return
		}
		if account == "admin" {
			sessions.logout(w, r)
		}
		render(w, r, 200, message, account == "admin")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		if connection.mode == "https-mtls" && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) {
			http.Error(w, "Client certificate required", http.StatusUnauthorized)
			return
		}
		public := ((r.URL.Path == "/login" || r.URL.Path == "/forgot") && (r.Method == http.MethodGet || r.Method == http.MethodPost)) ||
			(r.URL.Path == "/reset" && r.Method == http.MethodPost) ||
			((r.URL.Path == "/dashboard.css" || r.URL.Path == "/setup.js" || r.URL.Path == "/theme.js" || r.URL.Path == "/ringmeow-logo-dark.svg" || r.URL.Path == "/login-cartoon.webp" || r.URL.Path == "/login-christmas.webp" || r.URL.Path == "/ringmeow-logo.svg" || r.URL.Path == "/ringmeow-icon.svg" || r.URL.Path == "/favicon.svg") && r.Method == http.MethodGet)
		setupRestore := r.Method == http.MethodPost && r.URL.Path == "/restore" && r.URL.Query().Get("setup") == "restore" &&
			connection.backup != nil && setupAllowed(r) && passwords.setupPending()
		signedIn := !public && !setupRestore
		using := &sessions
		if shared := passwords.snapshot().Household; signedIn && shared.set() && household.authorized(r, shared.credential(), false) {
			using, r = &household, asHousehold(r)
		} else if signedIn && !sessions.authorized(r, passwords.snapshot().sessionCredential(), false) {
			if r.Method == http.MethodGet && r.URL.Path == "/" {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			} else {
				http.Error(w, "Sign in to Ringmeow again.", http.StatusUnauthorized)
			}
			return
		}
		// Refused before anything is read. Whose Do Not Disturb it is about is
		// in the form, so that one is checked below.
		if forHousehold(r) && r.URL.Path != "/dnd" && !passwords.snapshot().Menu.opens(r.Method, r.URL.Path, "") {
			render(w, r, http.StatusForbidden, errAdminOnly, false)
			return
		}
		if r.Method == http.MethodPost {
			origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if (origin != "" && origin != "null" && origin != scheme+"://"+r.Host) ||
				(site != "" && site != "same-origin") {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			var parseErr error
			if r.URL.Path == "/updates/local" && connection.localAdmin {
				controller := http.NewResponseController(w)
				_ = controller.SetReadDeadline(time.Now().Add(10 * time.Minute))
				_ = controller.SetWriteDeadline(time.Now().Add(11 * time.Minute))
				r.Body = http.MaxBytesReader(w, r.Body, 205<<20)
				parseErr = r.ParseMultipartForm(1 << 20) // #nosec G120 -- body is capped by MaxBytesReader on the line above
				if r.MultipartForm != nil {
					defer r.MultipartForm.RemoveAll()
				}
				if r.MultipartForm == nil {
					parseErr = errors.New("multipart required")
				}
			} else if r.URL.Path == "/voicemail/greeting" {
				r.Body = http.MaxBytesReader(w, r.Body, maxGreetingUpload)
				parseErr = r.ParseMultipartForm(maxGreetingUpload) // #nosec G120 -- body is capped by MaxBytesReader on the line above
				if r.MultipartForm != nil {
					defer r.MultipartForm.RemoveAll()
				}
			} else if r.URL.Path == "/restore" && connection.backup != nil {
				r.Body = http.MaxBytesReader(w, r.Body, backupLimit+8192)
				r, parseErr = parseRestoreForm(r)
			} else {
				limit := int64(4096)
				switch r.URL.Path {
				case "/dnd":
					limit = 24 << 10
				case "/alerts", "/voicemail":
					limit = 8 << 10
				}
				r.Body = http.MaxBytesReader(w, r.Body, limit)
				parseErr = r.ParseForm()
			}
			if parseErr != nil {
				http.Error(w, "Invalid form", http.StatusBadRequest)
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(formToken)) != 1 {
				http.Error(w, "This form has expired. Go back to the dashboard and reload it.", http.StatusForbidden)
				return
			}
		}
		// The activity signal says nothing else, so if the session ran out
		// while it arrived, it answers signed out (CodeRabbit, PR #18).
		// Other requests carry on as before: a long upload is not cut off.
		if signedIn && adminActivity(r) && !using.touch(r) && r.URL.Path == "/activity" {
			http.Error(w, "Sign in to Ringmeow again.", http.StatusUnauthorized)
			return
		}
		// The household must not be able to guess the admin password on a page
		// that asks for it: as many tries as at the sign-in, counted together.
		if forHousehold(r) && r.Method == http.MethodPost && r.PostForm.Get("password")+r.PostForm.Get("current") != "" && !allowLogin(w, r) {
			render(w, r, http.StatusTooManyRequests, "Too many attempts. Try again in a moment.", false)
			return
		}
		if forHousehold(r) && r.URL.Path == "/dnd" && !passwords.snapshot().Menu.opens(r.Method, r.URL.Path, r.PostForm.Get("id")) {
			render(w, r, http.StatusForbidden, errAdminOnly, false)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// signInDestination is where signing in leads: the Dashboard section the
// admin was on (a name like "call-history", from the address after #), or
// the overview. Only such names are accepted, so it always stays on the
// Dashboard.
//
// After an update signed the admin out, the name is "updated-from-" and the
// version the update started from, dots as hyphens (updated-from-1-0-31-1). If
// a different version is running now, the update installed, so signing in
// leads to the overview, where "What's new" says what changed; if not, it
// leads to Software updates, which says why.
func signInDestination(view string) string {
	if len(view) == 0 || len(view) > 40 || view[0] < 'a' || view[0] > 'z' {
		return "/"
	}
	for _, c := range view {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return "/"
		}
	}
	if from, ok := strings.CutPrefix(view, "updated-from-"); ok {
		// Compare in the page's form: appVersion can carry the package
		// revision (1.0.32-1), so hyphens cannot be turned back into dots.
		if from != strings.ReplaceAll(appVersion, ".", "-") {
			return "/"
		}
		return "/#updates"
	}
	return "/#" + view
}

// restartNotConfirmed is shown when a form that restarts Ringmeow arrives
// without the browser's confirmation, for example when a password manager
// fills in the admin password and submits the form on its own.
const restartNotConfirmed = "Nothing was changed and Ringmeow did not restart. Click the save button again and choose OK to confirm the restart."

// restartConfirmed reports whether the person confirmed the restart. The
// dashboard script sets this field only after they choose OK in the
// confirmation prompt.
func restartConfirmed(r *http.Request) bool {
	return r.PostForm.Get("restart-confirmed") == "yes"
}
