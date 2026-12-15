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

func localIP(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.Is4() || !(addr.IsPrivate() || addr.IsLoopback()) {
		return netip.Addr{}, errors.New("IPv4 loopback or private address required")
	}
	return addr, nil
}

var errRestartRequested = errors.New("restart requested")

func main() {
	log.SetFlags(0)
	slog.SetDefault(slog.New(sipDiagnostics{enabled: os.Getenv("WHATSSIP_SIP_DIAGNOSTICS") == "1"}))
	log.SetOutput(os.Stderr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); errors.Is(err, errRestartRequested) {
		if ctx.Err() != nil {
			return
		}
		if os.Getenv("WHATSSIP_SYSTEMD_RESTART") == "1" {
			os.Exit(75)
		}
		executable, err := os.Executable()
		if err != nil {
			log.Fatal("could not locate WhatsSIP executable")
		}
		if err := restartProcess(executable, os.Args, os.Environ()); err != nil {
			log.Fatal("could not restart WhatsSIP")
		}
	} else if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	webPort := os.Getenv("WHATSSIP_WEB_PORT")
	if webPort == "" {
		webPort = "8443"
	}
	sipPort := 5060
	if raw := os.Getenv("WHATSSIP_SIP_PORT"); raw != "" {
		var err error
		sipPort, err = strconv.Atoi(raw)
		if err != nil {
			return errors.New("invalid WHATSSIP_SIP_PORT")
		}
	}
	if root := os.Getenv("WHATSSIP_DATA_DIR"); root != "" {
		return runWithPaths(ctx, filepath.Join(root, "secrets"), filepath.Join(root, "config"),
			filepath.Join(root, "tls"), filepath.Join(root, "state", "session.db"), sipPort, webPort)
	}
	return runWithPaths(ctx, "/run/secrets", "/run/config", "/run/tls", "/var/lib/whatssip/session.db", sipPort, webPort)
}

func runWithPaths(ctx context.Context, secrets, config, certificates, state string, sipPort int, adminPort string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bind, err := localIP(os.Getenv("WHATSSIP_BIND"))
	if err != nil {
		return errors.New("WHATSSIP_BIND must be a local private IPv4 address without a port; set the web and SIP ports separately")
	}
	peerAddress := os.Getenv("WHATSSIP_SIP_PEER_IP")
	if peerAddress == "" {
		peerAddress = os.Getenv("WHATSSIP_FRITZ_IP")
	}
	peer, err := localIP(peerAddress)
	if err != nil {
		return errors.New("WHATSSIP_SIP_PEER_IP must be a private IPv4 address without a port")
	}
	user := os.Getenv("WHATSSIP_SIP_USER")
	if !digits.MatchString(user) {
		return errors.New("SIP user must be a numeric extension")
	}
	key, err := secret(secrets, "session-key")
	rawKey, decodeErr := hex.DecodeString(key)
	if err != nil || decodeErr != nil || len(rawKey) != 32 {
		return errors.New("session key must be 32 bytes in hex")
	}

	restrictNewFiles()
	if err := activateRestore(state, config); err != nil {
		return errors.New("could not activate the staged RingMeow restore")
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
	if err := restoreCallerFiles(ctx, db, config); err != nil {
		return fmt.Errorf("could not finish restoring the caller lists: %w", err)
	}
	listPath := filepath.Join(config, "allowlist.json")
	identities, err := loadAllowList(listPath)
	blockPath := filepath.Join(config, "blocklist.json")
	blocked, blockErr := loadAllowList(blockPath)
	if blockErr != nil {
		log.Print("Invalid block list; forwarding disabled until corrected.")
	}
	callers := &allowedCallers{blocked: &allowedCallers{path: blockPath, entries: blocked, invalid: blockErr != nil}, path: listPath, entries: identities, invalid: err != nil}
	if err != nil {
		log.Print("Invalid allow list; forwarding disabled until corrected.")
	}

	linuxSetup := os.Getenv("WHATSSIP_DEBIAN_SETUP") == "1"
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
	sipTransport := os.Getenv("WHATSSIP_SIP_MODE")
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
	peerTLS := &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	if protocol == "tls" {
		sipTLS, peerTLS, err = loadSIPTLS(certificates)
		if err != nil {
			return err
		}
	}
	savedDevices := saved.SIPDevices
	sipRecovery := false
	peersSetting := os.Getenv("WHATSSIP_ADDITIONAL_SIP_PEERS")
	if savedDevices != nil {
		bind, err = savedDevices.bindAddress(bind)
		if err != nil && linuxSetup && missingLocalBind(savedDevices.Bind) {
			sipRecovery = true
			log.Print("Saved SIP address unavailable. SIP paused until the network settings are repaired.")
			bind = netip.MustParseAddr("127.0.0.1")
			peer, peersSetting = bind, ""
		} else if err != nil {
			return err
		} else {
			peer, _, err = savedDevices.resolve(bind)
			if err != nil {
				return err
			}
			peersSetting = savedDevices.Additional
		}
	}
	webPort, err := strconv.Atoi(adminPort)
	if err != nil {
		return errors.New("invalid WHATSSIP_WEB_PORT")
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
	if os.Getenv("WHATSSIP_SYSTEMD_RESTART") == "1" &&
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
	mode := os.Getenv("WHATSSIP_ADMIN_MODE")
	// Debian's legacy http setting served HTTP on localhost and HTTPS on the LAN.
	if linuxSetup && mode == "http" {
		mode = "both"
	}
	connection := dashboardConnection{sipRecovery: sipRecovery, firewallSocket: os.Getenv("WHATSSIP_SIP_FIREWALL_SOCKET"), managedHostFirewall: os.Getenv("WHATSSIP_SIP_FIREWALL_DEVICES") == "1" && os.Getenv("WHATSSIP_SIP_FIREWALL_SOCKET") != "", localAdmin: linuxSetup, mode: mode, certificates: certificates, address: bind, lanAddress: lanAddress, ports: ports, sipProtocol: protocol, savedSIPTransport: saved.SIPTransport, savedDevices: savedDevices, savedHTTPDisabled: saved.HTTPDisabled, backup: &backupManager{db: db, state: state, config: config, key: key, user: user, settings: passwords}}
	connection, adminTLS, err := connection.resolveTLS()
	if err != nil {
		return err
	}
	connection.httpConfigurable = linuxSetup && connection.mode == "both"
	if connection.httpConfigurable && saved.HTTPDisabled {
		connection.mode = "https"
	}
	if linuxSetup && saved.HTTPDisabled && adminTLS == nil {
		return errors.New("HTTP access is disabled but a Dashboard TLS certificate is unavailable. Repair the certificate before starting RingMeow.")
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
	for _, device := range devices {
		if device.ID != nil {
			linked[device.ID.ToNonAD().String()] = true
		}
	}
	if err := passwords.pruneOrphanSIP(ctx, linked); err != nil {
		return err
	}

	ua, err := sipgo.NewUA(sipgo.WithUserAgent("RingMeow"), sipgo.WithUserAgenTLSConfig(peerTLS))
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
	}
	registry := &registrar{approvedPeers: approvedPeers, listenAddress: net.JoinHostPort(bind.String(), strconv.Itoa(sipPort)), peer: peer, user: user, protocol: protocol}
	if saved := passwords.snapshot(); saved.SIPUser != "" {
		registry.applyPassword(saved)
	}
	passwords.initializeRoutes(registry)
	server.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		passwords.register(registry, req, tx)
	})
	dialogPeers := &sipDialogPeers{registrar: registry}
	media.RTPPortStart, media.RTPPortEnd = 17000, 17015
	phone := diago.NewDiago(ua, diago.WithServer(server),
		diago.WithTransport(diago.Transport{Transport: protocol, BindHost: bind.String(), BindPort: sipPort, TLSConf: sipTLS, MediaSRTP: secureRTP, TLSURINoSIPS: true, RewriteContact: true}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw}}),
		diago.WithServerRequestMiddleware(dialogPeers.middleware),
	)
	wastore.DeviceProps.Os = proto.String("RingMeow")
	refreshWhatsAppVersion(ctx)
	restartRequests := make(chan struct{}, 1)
	restart := func() {
		select {
		case restartRequests <- struct{}{}:
		default:
		}
	}
	accounts := &whatsappAccounts{}
	callSlot, err := newCallGate(os.Getenv("WHATSSIP_CALL_LOCK"))
	if err != nil {
		return err
	}
	defer callSlot.close()
	outgoing := &outgoingCalls{passwords: passwords, accounts: accounts, shared: registry, dialogs: dialogPeers, slot: callSlot}
	dialogPeers.outgoing = outgoing
	alertRoute := func(pair *pairing) (*registrar, error) {
		account := pair.sipIdentity()
		if reason := passwords.snapshot().silenceReason(account, time.Now()); reason != "" {
			return nil, fmt.Errorf("%w: Do Not Disturb (%s)", errAlertSilenced, reason)
		}
		route, _ := passwords.accountRoute(account, registry)
		if route == nil {
			return nil, errors.New("no SIP line is set up for this account")
		}
		if _, ok := route.target(); !ok {
			return nil, errors.New("no SIP phone is registered for this account")
		}
		return route, nil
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
		return ringForAlert(ctx, phone, dialogPeers, route, passwords.snapshot().Alerts.ringDuration(), alertCallerName)
	}
	accounts.lineRoute = alertRoute
	accounts.ringLine = func(ctx context.Context, route *registrar) error {
		return ringForAlert(ctx, phone, dialogPeers, route, phoneTestRingFor, testCallerName)
	}
	newAccount := func(device *wastore.Device) *pairing {
		client := whatsmeow.NewClient(device, nil)
		accountCtx, stop := context.WithCancel(ctx)
		pair := &pairing{id: rand.Text(), client: client, root: accountCtx, stop: stop, paired: device.ID != nil, restart: restart}
		pair.forgetSIP = func(cleanup context.Context) error {
			return passwords.removeAccountSIP(cleanup, pair.sipIdentity())
		}
		var resetOnce sync.Once
		pair.reset = func() {
			resetOnce.Do(func() {
				cleanup, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := pair.forgetSIP(cleanup); err != nil {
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
				if err := passwords.activatePairedSIP(ctx, event.ID.ToNonAD().String(), registry); err != nil {
					log.Print("Could not reactivate restored SIP account. Re-pair to retry.")
				}
				identityMu.Lock()
				identity = event.ID
				identityMu.Unlock()
				pair.mu.Lock()
				pair.name = "+" + event.ID.User
				pair.identity = event.ID.ToNonAD().String()
				pair.pendingIdentity = ""
				pair.unlinked = ""
				pair.mu.Unlock()
			case *events.Disconnected:
				pair.markOffline(time.Now())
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
		pair.calls = (&bridge{phone: phone, dialogs: dialogPeers, route: func() *registrar {
			target, _ := passwords.accountRoute(pair.sipIdentity(), registry)
			return target
		}, allow: callers, silence: func(_ caller) bool {
			account, at := pair.sipIdentity(), time.Now()
			reason := passwords.snapshot().silenceReason(account, at)
			if reason == "" {
				return false
			}
			log.Print("SIP forwarding silenced: ", reason)
			historyCtx, cancel := context.WithTimeout(accountCtx, time.Second)
			defer cancel()
			if err := passwords.noteDND(historyCtx, account, at, reason); err != nil {
				log.Print("Could not save Do Not Disturb call history")
			}
			return true
		}, accountPolicy: func() (accountCallerPolicy, bool) {
			settings := passwords.snapshot()
			return settings.AccountCallerPolicies[pair.sipIdentity()], settings.AllowAllCalls
		}, wa: client, logCall: func(who caller, outcome string) {
			saveCtx, cancel := context.WithTimeout(accountCtx, 2*time.Second)
			defer cancel()
			entry := callLogEntry{At: time.Now(), Account: pair.sipIdentity(), Caller: callerLabel(who), Outcome: outcome}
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
		if extra, listenErr := net.Listen("tcp", address); listenErr == nil {
			companion = extra
			connection.secondaryWebPort = port
			defer companion.Close()
		} else {
			log.Printf("Optional Dashboard port %d is unavailable; the selected port %d remains active.", port, ports.Web)
		}
	}
	admin.Handler = accounts.entries[0].dashboardHandler(passwords, callers, registry, accounts, connection)
	if err := connection.syncDeviceFirewall(ctx, protocol, sipPort, false, bind, peer, approvedPeers); err != nil {
		return err
	}
	if !sipRecovery {
		if err := phone.ServeBackground(ctx, outgoing.serve); err != nil {
			return fmt.Errorf("SIP listener failed on %s (%s): %w", net.JoinHostPort(bind.String(), strconv.Itoa(sipPort)), protocol, err)
		}
	}
	if saveLocalSIPPort {
		if err := passwords.saveInitialPorts(ctx, ports); err != nil {
			return err
		}
		log.Printf("Default SIP port 5060 is in use. WhatsSIP will use %d.", sipPort)
	}
	if runtimeFile := os.Getenv("WHATSSIP_RUNTIME_FILE"); runtimeFile != "" {
		status := struct {
			PID              int          `json:"pid"`
			Bind             string       `json:"bind"`
			Peer             string       `json:"peer"`
			AdditionalPeers  []netip.Addr `json:"additionalPeers,omitempty"`
			WebPort          int          `json:"webPort"`
			WebSecondaryPort int          `json:"webSecondaryPort,omitempty"`
			SIPPort          int          `json:"sipPort"`
			SIPProtocol      string       `json:"sipProtocol"`
			AdminMode        string       `json:"adminMode"`
			AdminLAN         string       `json:"adminLan,omitempty"`
		}{
			PID: os.Getpid(), Bind: bind.String(), Peer: peer.String(), AdditionalPeers: approvedPeers,
			WebPort: ports.Web, WebSecondaryPort: connection.secondaryWebPort, SIPPort: ports.SIP, SIPProtocol: protocol, AdminMode: connection.mode,
		}
		if lanAddress.IsValid() {
			status.AdminLAN = lanAddress.String()
		}
		if err := saveAdminFile(runtimeFile, status); err != nil {
			return fmt.Errorf("could not record service readiness: %w", err)
		}
		defer os.Remove(runtimeFile)
		if linuxSetup && runtimeFile == "/run/whatssip/connection.json" {
			// Expose only the local protocol and port to unprivileged desktop users.
			launch := "/run/whatssip/dashboard"
			scheme := "http"
			if connection.mode == "https" || connection.mode == "https-mtls" {
				scheme = "https"
			}
			if err := saveAdminFile(launch, fmt.Sprintf("%s://127.0.0.1:%d/", scheme, ports.Web)); err != nil {
				return err
			}
			if err := os.Chmod(launch, 0644); err != nil {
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
	for _, account := range accounts.list() {
		account.reconnect()
	}
	go watchWhatsAppLinks(ctx, accounts, passwords)
	log.Print("WhatsSIP started")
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
