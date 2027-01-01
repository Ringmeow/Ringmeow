package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/polymorfa/hypermeow"
	wastore "github.com/polymorfa/hypermeow/store"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"google.golang.org/protobuf/proto"
)

var digits = regexp.MustCompile(`^[0-9]{1,20}$`)

func secret(dir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// sessionKey is the key of the encrypted data.
func sessionKey(secrets string) (string, error) {
	key, err := secret(secrets, "session-key")
	raw, decodeErr := hex.DecodeString(key)
	if err != nil || decodeErr != nil || len(raw) != 32 {
		return "", errors.New("session key must be 32 bytes in hex")
	}
	return key, nil
}

func localIP(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.Is4() || !(addr.IsPrivate() || addr.IsLoopback()) {
		return netip.Addr{}, errors.New("IPv4 loopback or private IP address required")
	}
	return addr, nil
}

var errRestartRequested = errors.New("restart requested")

// The optional second Dashboard port (80 or 443) can be held for a moment,
// for example by a program that is just closing it, so it is tried for about
// ten seconds before Ringmeow carries on without it.
const (
	companionListenTries = 20
	companionListenPause = 500 * time.Millisecond
)

// listenRetrying opens a TCP listener, trying up to tries times.
func listenRetrying(ctx context.Context, address string, tries int, pause time.Duration) (net.Listener, error) {
	for try := 1; ; try++ {
		listener, err := net.Listen("tcp", address)
		if err == nil || try >= tries {
			return listener, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pause):
		}
	}
}

const (
	// How long to wait for the saved SIP address to appear on an interface
	// before pausing SIP, and how often to re-check it while waiting.
	sipAddressWait = 30 * time.Second
	sipAddressPoll = 2 * time.Second
	// How often to re-check for the address once SIP has been paused for it.
	sipRecoveryPoll = 15 * time.Second
)

// validBindConfig reports whether value is a usable saved bind setting (a
// private or loopback IPv4). It looks at the setting only, not the interfaces,
// so it never races with the address coming up — it distinguishes a genuinely
// bad setting from an address that is simply not up yet.
func validBindConfig(value string) bool {
	_, err := localIP(value)
	return err == nil
}

// awaitBindAddress retries savedDevices.bindAddress until it succeeds or the
// deadline passes, re-checking every poll. After a power cut the interface can
// take a few seconds to bring the saved address up; by driving the wait from the
// bind attempt itself (not a separate availability check), a success that
// appears mid-wait is always used and never discarded as a stale failure.
func awaitBindAddress(ctx context.Context, savedDevices *sipDevices, bind netip.Addr, timeout, poll time.Duration) (netip.Addr, error) {
	resolved, err := savedDevices.bindAddress(bind)
	if err == nil {
		return resolved, nil
	}
	log.Printf("Saved SIP address is not up yet; waiting up to %s for the network to settle.", timeout.Round(time.Second))
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return resolved, err
		case <-ticker.C:
		}
		if resolved, err = savedDevices.bindAddress(bind); err == nil {
			log.Print("Saved SIP address is up; starting SIP.")
			return resolved, nil
		}
		if !time.Now().Before(deadline) {
			return resolved, err
		}
	}
}

// watchForLocalAddress restarts Ringmeow once present reports the saved SIP
// address has come back, so a cold boot slower than the startup wait still
// recovers SIP without a manual restart. It is used only when SIP was paused
// because the address was missing, never for a home-network mismatch.
func watchForLocalAddress(ctx context.Context, poll time.Duration, present func() bool, restart func()) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if present() {
			log.Print("Saved SIP address is available again; restarting to start SIP.")
			restart()
			return
		}
	}
}

// sipBindChoice is how SIP should start from the saved devices: the address to
// bind, the peer and additional peers, the home network, whether SIP is paused
// (recovery), and whether that pause was specifically because the saved address
// was missing (addressMissing) — the only case that arms the address watcher.
type sipBindChoice struct {
	bind           netip.Addr
	peer           netip.Addr
	peersSetting   string
	homeNetwork    netip.Prefix
	recovery       bool
	addressMissing bool
}

// chooseSIPBinding decides how SIP starts. After a power cut the whole network
// reboots at once and the saved SIP address can take a few seconds to appear, so
// a missing saved address is waited for before SIP is paused. If it stays
// missing, SIP is paused and the address watcher armed (addressMissing). If the
// address is present but its home network no longer fits, SIP is paused with the
// Dashboard reachable and the watcher NOT armed — the prefix is validated before
// resolve so it never returns a hard error the watcher would restart into a loop.
func chooseSIPBinding(ctx context.Context, savedDevices *sipDevices, bind, peer netip.Addr, peersSetting string, linuxSetup bool, waitTimeout, waitPoll time.Duration) (sipBindChoice, error) {
	choice := sipBindChoice{bind: bind, peer: peer, peersSetting: peersSetting}
	if savedDevices == nil {
		return choice, nil
	}
	resolved, err := savedDevices.bindAddress(bind)
	if err != nil && linuxSetup && validBindConfig(savedDevices.Bind) {
		// Valid saved address that isn't on an interface yet — the cold-boot
		// race. Retry the bind through the deadline so a success is never missed.
		resolved, err = awaitBindAddress(ctx, savedDevices, bind, waitTimeout, waitPoll)
	}
	if err != nil {
		// Still failing. A valid saved address that stays absent means pause SIP
		// and arm the watcher so it recovers when the address returns; anything
		// else (such as a bad saved setting) is a hard configuration error.
		if linuxSetup && validBindConfig(savedDevices.Bind) {
			log.Print("Saved SIP address unavailable. SIP paused until the network settings are repaired.")
			choice.bind = netip.MustParseAddr("127.0.0.1")
			choice.peer, choice.peersSetting = choice.bind, ""
			choice.recovery, choice.addressMissing = true, true
			return choice, nil
		}
		return choice, err
	}
	choice.bind = resolved
	if choice.homeNetwork, err = savedDevices.homeNetwork(resolved); err != nil {
		if !linuxSetup {
			return choice, err
		}
		log.Printf("Saved home network no longer fits this PC's network (%v). SIP paused until the SIP devices are saved again.", err)
		choice.bind, choice.homeNetwork = netip.MustParseAddr("127.0.0.1"), netip.Prefix{}
		choice.peer, choice.peersSetting = choice.bind, ""
		choice.recovery = true
		return choice, nil
	}
	p, _, err := savedDevices.resolve(resolved)
	if err != nil {
		return choice, err
	}
	choice.peer, choice.peersSetting = p, savedDevices.Additional
	return choice, nil
}

func main() {
	log.SetFlags(0)
	slog.SetDefault(slog.New(sipDiagnostics{enabled: setting("SIP_DIAGNOSTICS") == "1"}))
	systemLog = newLogBook(os.Stderr)
	log.SetOutput(systemLog)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); errors.Is(err, errRestartRequested) {
		if ctx.Err() != nil {
			return
		}
		if setting("SYSTEMD_RESTART") == "1" {
			os.Exit(75)
		}
		executable, err := os.Executable()
		if err != nil {
			log.Fatal("could not locate Ringmeow executable")
		}
		if err := restartProcess(executable, os.Args, os.Environ()); err != nil {
			log.Fatal("could not restart Ringmeow")
		}
	} else if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	webPort := setting("WEB_PORT")
	if webPort == "" {
		webPort = "8443"
	}
	sipPort := 5060
	if raw := setting("SIP_PORT"); raw != "" {
		var err error
		sipPort, err = strconv.Atoi(raw)
		if err != nil {
			return errors.New("invalid RINGMEOW_SIP_PORT")
		}
	}
	if root := setting("DATA_DIR"); root != "" {
		return runWithPaths(ctx, filepath.Join(root, "secrets"), filepath.Join(root, "config"),
			filepath.Join(root, "tls"), filepath.Join(root, "state", "session.db"), sipPort, webPort)
	}
	return runWithPaths(ctx, "/run/secrets", "/run/config", "/run/tls", containerState(), sipPort, webPort)
}

func runWithPaths(ctx context.Context, secrets, config, certificates, state string, sipPort int, adminPort string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bind, err := localIP(setting("BIND"))
	if err != nil {
		return errors.New("RINGMEOW_BIND must be a local private IPv4 address without a port; set the web and SIP ports separately")
	}
	peerAddress := setting("SIP_PEER_IP")
	if peerAddress == "" {
		peerAddress = setting("FRITZ_IP")
	}
	peer, err := localIP(peerAddress)
	if err != nil {
		return errors.New("RINGMEOW_SIP_PEER_IP must be a private IPv4 address without a port")
	}
	user := setting("SIP_USER")
	if !digits.MatchString(user) {
		return errors.New("SIP user must be a numeric extension")
	}
	if setting("DEBIAN_SETUP") == "1" {
		if err := activateReset(secrets, config, state); err != nil {
			return fmt.Errorf("could not finish the factory reset: %w", err)
		}
	}
	key, err := sessionKey(secrets)
	if err != nil {
		return err
	}

	restrictNewFiles()
	if err := activateRestore(state, config); err != nil {
		return errors.New("could not activate the staged Ringmeow restore")
	}
	db, err := openSessionDB(state, key)
	if err != nil {
		return errors.New("could not open session database")
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("could not initialise encrypted session database: %w", err)
	}
	if err := systemLog.attach(ctx, db); err != nil {
		log.Print("Could not open the saved Dashboard log; new messages are kept until Ringmeow restarts.")
	}
	defer systemLog.detach()
	if err := restoreCallerFiles(ctx, db, config); err != nil {
		return fmt.Errorf("could not finish restoring the caller lists: %w", err)
	}
	callers, err := openCallerLists(ctx, db, config)
	if err != nil {
		return fmt.Errorf("could not load the caller lists: %w", err)
	}
	if callers.blocked.invalidFile() {
		log.Print("Invalid block list; forwarding disabled until corrected.")
	}
	if callers.invalidFile() {
		log.Print("Invalid allow list; forwarding disabled until corrected.")
	}

	linuxSetup := setting("DEBIAN_SETUP") == "1"
	if linuxSetup {
		if err := renewGeneratedCertificate(certificates, time.Now()); err != nil {
			return fmt.Errorf("renew dashboard certificate: %w", err)
		}
	}
	sipPassword, _ := secret(secrets, "sip-password")
	if linuxSetup && sipPassword == "" {
		sipPassword = rand.Text()
	}
	adminPassword, _ := secret(secrets, "admin-password")
	setupCode, _ := secret(secrets, "admin-setup-code")
	if adminPassword == "" {
		adminPassword = setupCode
	}
	newLinuxSetup := linuxSetup && adminPassword == ""
	if newLinuxSetup {
		adminPassword = rand.Text()
	}
	passwords, err := loadAdminPasswordsForSetup(ctx, db, filepath.Join(config, "credentials.json"), user, adminPassword, sipPassword, newLinuxSetup)
	if err != nil {
		if errors.Is(err, errLegacyDatabase) {
			return err
		}
		return errors.New("could not load encrypted admin settings")
	}

	passwords.beginSetup(setupCode, filepath.Join(secrets, "admin-setup-code"))
	if linuxSetup {
		if setupCode != "" && !passwords.setupPending() {
			if err := os.Remove(filepath.Join(secrets, "admin-setup-code")); err != nil && !os.IsNotExist(err) {
				log.Print("Could not remove the used Dashboard setup credential.")
			}
		}
		if err := os.Remove(filepath.Join(secrets, "sip-password")); err != nil && !os.IsNotExist(err) {
			log.Print("Could not remove the initial SIP password file.")
		}
	}
	saved := passwords.snapshot()
	sipTransport := setting("SIP_MODE")
	if linuxSetup && saved.SIPTransport != "" {
		sipTransport = saved.SIPTransport
	}
	protocol, secureRTP := "tls", 1
	switch sipTransport {
	case "", "tls":
	case "udp", "udp-lab":
		protocol, secureRTP = "udp", 0
	default:
		return errors.New("invalid SIP mode")
	}
	var sipTLS *tls.Config
	peerTLS := &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12} // #nosec G402 -- SIP TLS stays on TLS 1.2 for home phones and routers (such as a FRITZ!Box); the Dashboard uses newer TLS
	if protocol == "tls" {
		sipTLS, peerTLS, err = loadSIPTLS(certificates)
		if err != nil {
			return err
		}
	}
	savedDevices := saved.SIPDevices
	peersSetting := setting("ADDITIONAL_SIP_PEERS")
	choice, err := chooseSIPBinding(ctx, savedDevices, bind, peer, peersSetting, linuxSetup, sipAddressWait, sipAddressPoll)
	if err != nil {
		return err
	}
	bind, peer, peersSetting = choice.bind, choice.peer, choice.peersSetting
	homeNetwork := choice.homeNetwork
	sipRecovery := choice.recovery
	sipAddressMissing := choice.addressMissing
	webPort, err := strconv.Atoi(adminPort)
	if err != nil {
		return errors.New("invalid RINGMEOW_WEB_PORT")
	}
	ports := servicePorts{Web: webPort, SIP: sipPort}
	savedPorts := saved.Ports
	if savedPorts != (servicePorts{}) {
		ports = savedPorts
	}
	if err := ports.validate(); err != nil {
		return err
	}
	saveLocalSIPPort := false
	if setting("SYSTEMD_RESTART") == "1" &&
		!sipRecovery && savedPorts == (servicePorts{}) && ports.SIP == 5060 && bind.IsLoopback() {
		original := ports.SIP
		ports, err = ports.chooseLocalSIPPort(bind, protocol)
		if err != nil {
			return err
		}
		saveLocalSIPPort = ports.SIP != original
	}
	sipPort, adminPort = ports.SIP, strconv.Itoa(ports.Web)
	var lanAddress netip.Addr
	if linuxSetup {
		lanAddress = defaultAdminLANAddress()
		if !lanAddress.IsValid() && bind.IsPrivate() {
			lanAddress = bind
		}
	}
	mode := setting("ADMIN_MODE")
	// Debian's legacy http setting served HTTP on localhost and HTTPS on the LAN.
	if linuxSetup && mode == "http" {
		mode = "both"
	}
	connection := dashboardConnection{sipRecovery: sipRecovery, firewallSocket: setting("SIP_FIREWALL_SOCKET"), managedHostFirewall: setting("SIP_FIREWALL_DEVICES") == "1" && setting("SIP_FIREWALL_SOCKET") != "", localAdmin: linuxSetup, mode: mode, certificates: certificates, address: bind, lanAddress: lanAddress, ports: ports, sipProtocol: protocol, savedSIPTransport: saved.SIPTransport, savedDevices: savedDevices, savedHTTPDisabled: saved.HTTPDisabled, backup: &backupManager{db: db, state: state, config: config, key: key, user: user, settings: passwords}}
	connection, adminTLS, err := connection.resolveTLS()
	if err != nil {
		return err
	}
	connection.httpConfigurable = linuxSetup && connection.mode == "both"
	if connection.httpConfigurable && saved.HTTPDisabled {
		connection.mode = "https"
	}
	if linuxSetup && saved.HTTPDisabled && adminTLS == nil {
		return errors.New("HTTP access is disabled but a Dashboard TLS certificate is unavailable. Repair the certificate before starting Ringmeow.")
	}
	if linuxSetup && adminTLS != nil {
		if err := useLANDashboardCertificate(adminTLS, certificates, lanAddress); err != nil {
			return fmt.Errorf("could not prepare the network Dashboard certificate: %w", err)
		}
	}

	store := sqlstore.NewWithDB(db, "sqlite3", nil)
	if err := store.Upgrade(ctx); err != nil {
		return errors.New("could not upgrade encrypted session database")
	}
	devices, err := store.GetAllDevices(ctx)
	if err != nil {
		return errors.New("could not load encrypted device")
	}
	linked := make(map[string]bool, len(devices))
	savedLinks := make(map[string]string, len(devices))
	for _, device := range devices {
		if device.ID != nil {
			linked[device.ID.ToNonAD().String()] = true
			savedLinks[device.ID.String()] = device.ID.ToNonAD().String()
		}
	}
	passwords.rememberSavedLinks(savedLinks)
	if err := passwords.pruneOrphanSIP(ctx, linked, time.Now()); err != nil {
		return err
	}

	ua, err := newSIPAgent(peerTLS)
	if err != nil {
		return errors.New("could not initialize SIP")
	}
	defer ua.Close()
	server, err := sipgo.NewServer(ua, sipgo.WithServerLogger(slog.Default()))
	if err != nil {
		return errors.New("could not initialize SIP server")
	}
	approvedPeers, err := parseApprovedPeers(peersSetting, peer, bind)
	if err != nil {
		return err
	}
	if connection.canConfigureSIP() {
		connection.backup.activeDevices = snapshotSIPDevices(bind, peer, approvedPeers)
		if homeNetwork.IsValid() {
			connection.backup.activeDevices = &sipDevices{Bind: bind.String(), Default: savedDevices.Default, Home: true}
		}
	}
	registry := &registrar{approvedPeers: approvedPeers, listenAddress: net.JoinHostPort(bind.String(), strconv.Itoa(sipPort)), peer: peer, user: user, protocol: protocol}
	if !sipRecovery && (homeNetwork.IsValid() || connection.canConfigureSIP()) {
		registry.access = &sipAccess{home: homeNetwork, bind: bind}
	}
	network := &sipNetworkState{ctx: ctx, connection: connection, passwords: passwords, shared: registry, access: registry.access, protocol: protocol, port: sipPort, bind: bind}
	if registry.access != nil {
		registry.access.changed = network.addPhoneChanged
		registry.access.learned = network.keep
	}
	if saved := passwords.snapshot(); saved.SIPUser != "" {
		registry.applyPassword(saved)
	}
	if err := passwords.startExtensions(ctx); err != nil {
		log.Print("Could not give the phones their extensions yet; their usernames can be dialled.")
	}
	passwords.initializeRoutes(registry)
	server.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		passwords.register(registry, req, tx)
	})
	dialogPeers := &sipDialogPeers{registrar: registry}
	soundEnd, room := soundPorts(setting("MORE_SOUND_PORTS"), ports)
	whatsappSound := make(soundShare, room.whatsapp)
	media.RTPPortStart, media.RTPPortEnd = soundFirst, soundEnd
	phone := diago.NewDiago(ua, diago.WithServer(server),
		diago.WithTransport(diago.Transport{Transport: protocol, BindHost: bind.String(), BindPort: sipPort, TLSConf: sipTLS, MediaSRTP: secureRTP, TLSURINoSIPS: true, RewriteContact: true}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw}}),
		diago.WithServerRequestMiddleware(dialogPeers.middleware),
	)
	wastore.DeviceProps.Os = proto.String("Ringmeow")
	refreshWhatsAppVersion(ctx)
	restartRequests := make(chan struct{}, 1)
	restart := func() {
		select {
		case restartRequests <- struct{}{}:
		default:
		}
	}
	if sipAddressMissing {
		// SIP was paused because the saved address was not up at startup (for
		// example a power cut rebooting the whole network at once). Restart on
		// our own once it comes back, so SIP recovers without a manual restart.
		go watchForLocalAddress(ctx, sipRecoveryPoll, func() bool { return !missingLocalBind(savedDevices.Bind) }, restart)
	}
	accounts := &whatsappAccounts{}
	titles := &lineTitles{accounts: accounts, settings: passwords.snapshot}
	voicemail := startVoicemail(ctx, passwords, filepath.Join(filepath.Dir(state), "voicemail.db"), key, state+restoredMarker)
	defer func() {
		cancel() // ends a message still being recorded, which is then saved
		voicemail.close()
	}()
	voicemail.line = titles.forAccount
	connection.voicemail = voicemail
	callSlot, err := newCallGate(setting("CALL_LOCK"))
	if err != nil {
		return err
	}
	connection.backupMailer = &backupMailer{backup: connection.backup, passwords: passwords, callers: callers, ports: connection.ports, send: sendMailWithFile, busy: callSlot.busy}
	defer callSlot.close()
	outgoing := &outgoingCalls{passwords: passwords, accounts: accounts, shared: registry, dialogs: dialogPeers, slot: callSlot, callers: callers, voicemail: voicemail,
		ringer: phoneRinger{phone: phone, dialogs: dialogPeers, sound: make(soundShare, room.between), gate: callSlot, note: sipNote}}
	outgoing.sound = whatsappSound
	dialogPeers.outgoing = outgoing
	alertRoute := func(pair *pairing) (*registrar, error) {
		account := pair.sipIdentity()
		if reason := passwords.snapshot().silenceReason(account, time.Now()); reason != "" {
			return nil, fmt.Errorf("%w: Do Not Disturb (%s)", errAlertSilenced, reason)
		}
		for _, line := range passwords.forCall().ringLines(account, registry) {
			if _, ok := line.target(); ok {
				return line, nil
			}
		}
		return nil, errors.New("no SIP phone is registered for this account")
	}
	accounts.ringReady = func(pair *pairing) error {
		_, err := alertRoute(pair)
		return err
	}
	accounts.ringAlert = func(ctx context.Context, pair *pairing) error {
		route, err := alertRoute(pair)
		if errors.Is(err, errAlertSilenced) {
			log.Print("WhatsApp disconnect alert not rung: ", err)
		}
		if err != nil {
			return err
		}
		if !whatsappSound.take(ctx) {
			return ctx.Err()
		}
		defer whatsappSound.give()
		return ringForAlert(ctx, phone, dialogPeers, route, passwords.snapshot().Alerts.ringDuration(), alertCallerName)
	}
	accounts.lineRoute = alertRoute
	accounts.testLines = func() (lines []*registrar) {
		values, now := passwords.snapshot(), time.Now()
		for line, on := range lineAccounts(passwords, accounts, registry) {
			quiet := len(on) != 0 && !slices.ContainsFunc(on, func(account string) bool { return values.silenceReason(account, now) == "" })
			if _, ok := line.target(); ok && !quiet {
				lines = append(lines, line)
			}
		}
		return lines
	}
	accounts.ringLine = func(ctx context.Context, route *registrar) error {
		if !whatsappSound.take(ctx) {
			return ctx.Err()
		}
		defer whatsappSound.give()
		return ringForAlert(ctx, phone, dialogPeers, route, phoneTestRingFor, testCallerName)
	}
	// Call webhooks are queued from the first call; the sender starts below.
	webhooks := newWebhookSender(passwords.webhookState)
	newAccount := func(device *wastore.Device) *pairing {
		client := whatsmeow.NewClient(device, nil)
		accountCtx, stop := context.WithCancel(ctx)
		pair := &pairing{id: rand.Text(), client: client, root: accountCtx, stop: stop, paired: device.ID != nil, restart: restart}
		pair.useSIPStore(passwords)
		pair.linkedElsewhere = func() bool { return accounts.linkedElsewhere(pair) }
		var resetOnce sync.Once
		pair.reset = func() {
			resetOnce.Do(func() {
				cleanup, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := pair.releaseSIP(cleanup); err != nil {
					// The WhatsApp link is already gone. Reconcile the saved
					// sessions on restart rather than retaining a stale login.
					log.Print("Could not remove unpaired account SIP settings; restarting.")
					stop()
					restart()
					return
				}
				stop()
				accounts.replace(pair)
			})
		}
		var identityMu sync.Mutex
		var identity types.JID
		if device.ID != nil {
			identity = *device.ID
			pair.name = "+" + identity.User
			pair.identity = identity.ToNonAD().String()
			pair.device = identity.String()
		}
		pair.forgetLocal = func(ctx context.Context) error {
			identityMu.Lock()
			id := identity
			identityMu.Unlock()
			if id.IsEmpty() {
				return nil
			}
			saved, err := store.GetDevice(ctx, id)
			if err != nil || saved == nil {
				return err
			}
			return saved.Delete(ctx)
		}
		client.PrePairCallback = func(jid types.JID, _, _ string) bool {
			return accounts.reserveWhatsAppIdentity(pair, jid)
		}
		client.AddEventHandler(func(event any) {
			switch event := event.(type) {
			case *events.PairSuccess:
				// The slot takes its identity before the saved login is
				// turned on: WhatsApp can report a logout (on another
				// goroutine) at any moment, and that logout must find the
				// number to park its login. The pairing time is taken under
				// the same lock the logout takes to mark the slot revoked, so
				// a later logout always parks at a later time, and turning
				// the login on then leaves that parking alone.
				account := event.ID.ToNonAD().String()
				identityMu.Lock()
				identity = event.ID
				identityMu.Unlock()
				pair.mu.Lock()
				pair.name = "+" + event.ID.User
				pair.identity, pair.device = account, event.ID.String()
				pair.pendingIdentity = ""
				revoked := pair.revoked
				if !revoked {
					pair.unlinked, pair.unlinkedID, pair.unlinkedDevice, pair.unlinkedAt = "", "", "", time.Time{}
				}
				pairedAt := time.Now()
				pair.mu.Unlock()
				if !revoked {
					if err := passwords.activatePairedSIP(ctx, account, event.ID.String(), registry, pairedAt); err != nil {
						log.Print("Could not turn the saved SIP login back on yet; trying again.")
						go passwords.keepActivating(pair.root, account, event.ID.String(), registry, 30*time.Second)
					}
				}
				titles.refresh()
			case *events.Connected:
				// WhatsApp accepted this link, so it is live: a login still
				// waiting for this number (turning it on at pairing failed,
				// or a backup was restored) is turned on now. Not if WhatsApp
				// has ended the link since: resumeLinkedSIP leaves a login
				// parked by that logout alone.
				pair.mu.Lock()
				account, device, revoked := pair.identity, pair.device, pair.revoked
				pair.mu.Unlock()
				if account != "" && !revoked {
					if err := passwords.resumeLinkedSIP(ctx, account, device, registry, time.Now()); err != nil {
						log.Print("Could not turn the saved SIP login back on yet; trying again.")
						go passwords.keepActivating(pair.root, account, device, registry, 30*time.Second)
					}
				}
				log.Printf("%s is connected to WhatsApp.", callLineTitle(accounts, passwords.snapshot(), pair.sipIdentity()))
			case *events.Disconnected:
				pair.markOffline(time.Now())
				log.Printf("%s was disconnected from WhatsApp; Ringmeow is reconnecting.", callLineTitle(accounts, passwords.snapshot(), pair.sipIdentity()))
			case *events.StreamReplaced:
				pair.mu.Lock()
				pair.status = "Another connection is using this WhatsApp link. Use Fix to pair this installation again."
				pair.mu.Unlock()
			case *events.LoggedOut:
				identityMu.Lock()
				id := identity
				identityMu.Unlock()
				pair.phoneUnpaired(func(ctx context.Context) bool {
					if id.IsEmpty() {
						return false
					}
					saved, err := store.GetDevice(ctx, id)
					return err == nil && saved == nil
				})
			}
		})
		pair.calls = (&bridge{phone: phone, dialogs: dialogPeers, gate: callSlot, sound: whatsappSound, lines: func() []*registrar {
			return passwords.forCall().ringLines(pair.sipIdentity(), registry)
		}, route: func() *registrar {
			target, _ := passwords.forCall().accountRoute(pair.sipIdentity(), registry)
			return target
		}, allow: callers, silence: func(_ caller) bool {
			account, at := pair.sipIdentity(), time.Now()
			reason := passwords.forCall().values.silenceReason(account, at)
			if reason == "" {
				return false
			}
			log.Print("SIP forwarding silenced: ", reason)
			// The call does not wait for this to be saved.
			go func() {
				historyCtx, cancel := context.WithTimeout(accountCtx, 5*time.Second)
				defer cancel()
				if err := passwords.noteDND(historyCtx, account, at, reason); err != nil {
					log.Print("Could not save Do Not Disturb call history")
				}
			}()
			return true
		}, accountPolicy: func() (accountCallerPolicy, bool) {
			settings := passwords.forCall().values
			return settings.AccountCallerPolicies[pair.sipIdentity()], settings.AllowAllCalls
		}, wa: client, voicemail: voicemail, account: pair.sipIdentity, phoneSetUp: func() bool { return passwords.phoneSetUp(registry) }, unlisted: func() bool { return passwords.forCall().values.UnlistedVoicemail }, callEvent: webhooks.callStart(passwords.webhookStateNow, func() string {
			return titles.now(pair)
		}), logCall: func(id string, who caller, outcome string, seconds int, mailed bool, ended time.Time) {
			saveCtx, cancel := context.WithTimeout(accountCtx, 2*time.Second)
			defer cancel()
			entry := callLogEntry{At: ended, Account: pair.sipIdentity(), Caller: callerLabel(who), Outcome: outcome, Number: callerNumber(who), Name: who.Username, Seconds: seconds, ID: id, Mailed: mailed}
			if err := passwords.noteCall(saveCtx, entry); err != nil {
				log.Print("Could not save the recent call list")
			}
		}}).install(accountCtx, callSlot)
		return pair
	}
	accounts.create = func() *pairing {
		return newAccount(store.NewDevice())
	}
	for _, device := range devices {
		accounts.entries = append(accounts.entries, newAccount(device))
	}
	if len(accounts.entries) == 0 {
		accounts.entries = append(accounts.entries, accounts.create())
	}
	// Publish the line names for call events, and again on every change.
	titles.refresh()
	accounts.changed = titles.refresh
	passwords.namesChanged = titles.refresh
	defer func() {
		for _, account := range accounts.list() {
			account.client.Disconnect()
		}
	}()
	admin := &http.Server{Addr: net.JoinHostPort(connection.webListenAddress(bind).String(), adminPort), TLSConfig: adminTLS, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 45 * time.Second, WriteTimeout: 60 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	listener, err := net.Listen("tcp", admin.Addr)
	if err != nil {
		return fmt.Errorf("dashboard listener failed on %s: %w", admin.Addr, err)
	}
	defer listener.Close()
	var companion net.Listener
	if port := connection.companionPort(); port != 0 {
		address := net.JoinHostPort(connection.webListenAddress(bind).String(), strconv.Itoa(port))
		if extra, listenErr := listenRetrying(ctx, address, companionListenTries, companionListenPause); listenErr == nil {
			companion = extra
			connection.secondaryWebPort = port
			defer companion.Close()
		} else {
			log.Printf("Optional Dashboard port %d is unavailable; the selected port %d remains active.", port, ports.Web)
		}
	}
	admin.Handler = accounts.entries[0].dashboardHandler(passwords, callers, registry, accounts, connection)
	if err := connection.syncDeviceFirewall(ctx, protocol, sipPort, false, bind, peer, approvedPeers, homeNetwork); err != nil {
		return err
	}
	if !sipRecovery {
		if err := phone.ServeBackground(ctx, outgoing.serve); err != nil {
			return fmt.Errorf("SIP listener failed on %s (%s): %w", net.JoinHostPort(bind.String(), strconv.Itoa(sipPort)), protocol, err)
		}
		send, err := lightSender(ua, protocol, bind, sipPort, func() string { return voicemail.settings.Load().DialNumber() })
		if err != nil {
			log.Print("Message lights on the phones are not available.")
		} else if voicemail.db != nil {
			lights := &messageLights{box: voicemail, notify: send, routes: func() map[*registrar][]string { return lineAccounts(passwords, accounts, registry) }}
			go lights.run(ctx)
		}
	}
	if saveLocalSIPPort {
		if err := passwords.saveInitialPorts(ctx, ports); err != nil {
			return err
		}
		log.Printf("Default SIP port 5060 is in use. Ringmeow will use %d.", sipPort)
	}
	if runtimeFile := setting("RUNTIME_FILE"); runtimeFile != "" {
		status := runtimeStatus{
			PID: os.Getpid(), Bind: bind.String(), AdditionalPeers: approvedPeers,
			WebPort: ports.Web, WebSecondaryPort: connection.secondaryWebPort, SIPPort: ports.SIP, SIPProtocol: protocol, AdminMode: connection.mode,
		}
		if soundEnd != soundLast {
			status.SoundLast = soundEnd
		}
		status.setDevices(peer, approvedPeers, homeNetwork)
		if lanAddress.IsValid() {
			status.AdminLAN = lanAddress.String()
		}
		if err := saveAdminFile(runtimeFile, status); err != nil {
			return fmt.Errorf("could not record service readiness: %w", err)
		}
		// The firewall helper follows later changes to this file: Add a
		// phone opening or closing, and a new phone being kept.
		network.setRuntime(func(peer netip.Addr, extra []netip.Addr, sipNetwork netip.Prefix) error {
			status.setDevices(peer, extra, sipNetwork)
			return saveAdminFile(runtimeFile, status)
		})
		defer os.Remove(runtimeFile)
		if linuxSetup && runtimeFile == "/run/ringmeow/connection.json" {
			// Expose only the local protocol and port to unprivileged desktop users.
			launch := "/run/ringmeow/dashboard"
			scheme := "http"
			if connection.mode == "https" || connection.mode == "https-mtls" {
				scheme = "https"
			}
			if err := saveAdminFile(launch, fmt.Sprintf("%s://127.0.0.1:%d/", scheme, ports.Web)); err != nil {
				return err
			}
			if err := os.Chmod(launch, 0644); err != nil { // #nosec G302 -- holds only the local Dashboard address, for the desktop launcher
				return err
			}
			defer os.Remove(launch)
		}
	}
	errc := make(chan error, 1)
	switch {
	case connection.mode == "both":
		go func() { errc <- admin.Serve(newDashboardListener(listener, adminTLS)) }()
	case adminTLS == nil:
		go func() { errc <- admin.Serve(listener) }()
	default:
		go func() { errc <- admin.ServeTLS(listener, "", "") }()
	}
	if companion != nil {
		serving := companion
		if connection.secondaryWebPort == 443 {
			serving = tls.NewListener(companion, adminTLS)
		}
		go func() {
			if serveErr := admin.Serve(serving); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
				log.Printf("Optional Dashboard port %d stopped; primary dashboard remains available.", connection.secondaryWebPort)
			}
		}()
	}
	go webhooks.run(ctx)
	callMails := newCallMailer()
	callMails.current = func() alertSettings { return passwords.snapshot().Alerts }
	go callMails.run(ctx)
	// The line's name is read without waiting (lineTitles), and only when
	// an e-mail or the webhook needs it.
	passwords.onCall = func(entry callLogEntry, saved webhookSettings, alerts alertSettings) {
		line := func() string { return titles.forAccount(entry.Account) }
		// A message that is e-mailed itself needs no missed-call e-mail too.
		if !entry.Mailed {
			callMails.callNotice(alerts, entry, line, time.Local)
		}
		if !saved.sends(webhookEnded) {
			return
		}
		webhooks.add(newWebhookEvent(entry, line(), time.Local), saved)
	}
	listTicker := time.NewTicker(time.Minute)
	defer listTicker.Stop()
	go sendCallLists(ctx, passwords, func(settings passwordValues, account string) string {
		return callLineTitle(accounts, settings, account)
	}, func() string { return ringmeowHealth(accounts, passwords, registry) }, sendAlertEmail, time.Now, listTicker.C)
	if voicemail.db != nil {
		voicemail.notMailed = func(m voicemailMessage) {
			callMails.callNotice(callMails.current(), callLogEntry{At: m.At, Account: m.Account, Caller: m.Caller, Number: m.Number, Outcome: callVoicemail, Seconds: m.Seconds}, func() string { return titles.forAccount(m.Account) }, time.Local)
		}
		go (&voicemailCount{box: voicemail, state: passwords.webhookState, send: func(event webhookEvent, saved webhookSettings) bool {
			return webhooks.addJob(event, saved, nil)
		}}).run(ctx)
		go voicemail.run(ctx, callMails.current, sendMailWithFile)
	}
	backupTicker := time.NewTicker(time.Minute)
	defer backupTicker.Stop()
	go connection.backupMailer.run(ctx, time.Now, backupTicker.C)
	go watchPhones(ctx, passwords, registry)
	go sendUpdateMail(ctx, passwords, appVersion, sendAlertEmail, updateMailSettle, []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour})
	for _, account := range accounts.list() {
		account.reconnect()
	}
	go watchWhatsAppLinks(ctx, accounts, passwords)
	log.Printf("Ringmeow %s started", appVersion)
	select {
	case <-ctx.Done():
		_ = admin.Close()
		return nil
	case <-restartRequests:
		shutdown, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		if admin.Shutdown(shutdown) != nil {
			_ = admin.Close()
		}
		cancel()
		return errRestartRequested
	case <-errc:
		return errors.New("dashboard listener failed")
	}
}
