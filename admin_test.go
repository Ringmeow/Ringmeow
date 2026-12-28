package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/json"
	"encoding/pem"
	"html"
	"io"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store"
)

func TestAdminAccessModes(t *testing.T) {
	for _, mode := range []string{"http", "https", "https-mtls"} {
		t.Run(mode, func(t *testing.T) {
			testAdminAccess(t, mode)
		})
	}
}

func testAdminAccess(t *testing.T, mode string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	restarted := make(chan struct{}, 1)
	pair := &pairing{client: &whatsmeow.Client{}, restart: func() { restarted <- struct{}{} }}
	password := "independent test password"
	directory := t.TempDir()
	legacy := filepath.Join(directory, "credentials.json")
	db, err := openSessionDB(filepath.Join(directory, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, legacy, "6001", password, "original sip password 8005")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, directory)
	if err != nil {
		t.Fatal(err)
	}
	registry := &registrar{user: "6001", bindingExpiry: time.Now().Add(time.Minute)}
	requireCert := mode == "https-mtls"
	var loginElapsed atomic.Int64
	loginStart := time.Now()
	loginNow := func() time.Time { return loginStart.Add(time.Duration(loginElapsed.Load())) }
	service := httptest.NewUnstartedServer(pair.dashboardHandlerWithLoginClock(passwords, callers, registry, nil, dashboardConnection{mode: mode, certificates: directory, ports: servicePorts{Web: 8443, SIP: 5060}, address: netip.MustParseAddr("127.0.0.1"), sipProtocol: "udp", backup: &backupManager{db: db, state: filepath.Join(directory, "session.db"), config: directory, key: strings.Repeat("a1", 32), user: "6001"}}, loginNow))
	switch mode {
	case "https-mtls":
		service.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
		service.StartTLS()
	case "https":
		service.StartTLS()
	default:
		service.Start()
	}
	defer service.Close()
	transport := service.Client().Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	if requireCert {
		req, err := http.NewRequestWithContext(t.Context(), "GET", service.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Client().Do(req); err == nil {
			t.Fatal("TLS accepted a browser without a client certificate")
		}
		transport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, want int) []byte {
		t.Helper()
		res, err := client.Get(service.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("GET %s: got %d, want %d: %.150s", path, res.StatusCode, want, body)
		}
		return body
	}
	get("/", 303)
	page := get("/login", 200)
	token := regexp.MustCompile(`name="token" value="([A-Za-z2-7]+)"`).FindSubmatch(page)
	if len(token) != 2 {
		t.Fatal("sign-in form has no token")
	}
	advanceLoginClock := false
	post := func(path string, fields url.Values, want int) []byte {
		t.Helper()
		if path == "/login" && advanceLoginClock {
			loginElapsed.Add(int64(12 * time.Second))
		}
		if !fields.Has("token") {
			fields.Set("token", string(token[1]))
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", service.URL+path, strings.NewReader(fields.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", service.URL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s: want %d got %d: %.150s", path, want, res.StatusCode, body)
		}
		return body
	}
	for range 5 {
		post("/login", url.Values{"password": {"incorrect"}}, http.StatusUnauthorized)
	}
	post("/login", url.Values{"password": {password}}, http.StatusTooManyRequests)
	advanceLoginClock = true
	if mode == "http" {
		post("/backup", url.Values{}, 401)
	}
	post("/login", url.Values{"password": {password}}, 303)
	// A dedicated SIP account can be registered while the shared line is idle.
	const dedicatedIdentity = "447700900100@s.whatsapp.net"
	const dedicatedUser = "7001"
	pair.mu.Lock()
	pair.identity = dedicatedIdentity
	pair.mu.Unlock()
	dedicated := &registrar{
		user: dedicatedUser, peer: netip.MustParseAddr("192.168.10.20"),
		bindingExpiry: time.Now().Add(time.Minute),
	}
	passwords.mu.Lock()
	previousAccounts, previousRoutes := passwords.values.AccountSIP, passwords.routes
	passwords.values.AccountSIP = map[string]accountSIP{dedicatedIdentity: {User: dedicatedUser}}
	passwords.routes = map[string]*registrar{dedicatedIdentity: dedicated}
	passwords.mu.Unlock()
	var registration liveStatus
	if err := json.Unmarshal(get("/status", 200), &registration); err != nil ||
		registration.SIP != "Registered" || registration.RegisteredSIPUsers != dedicatedUser {
		t.Fatalf("dedicated registration missing from overview: %+v, %v", registration, err)
	}
	if page := string(get("/", 200)); !strings.Contains(page, `id="sip-status" class="state" data-state="Registered"`) ||
		!strings.Contains(page, dedicatedUser) {
		t.Fatal("dashboard did not render the registered dedicated line")
	}
	dedicated.mu.Lock()
	dedicated.bindingExpiry = time.Now().Add(-time.Second)
	dedicated.mu.Unlock()
	if err := json.Unmarshal(get("/status", 200), &registration); err != nil ||
		registration.SIP != "Waiting for registration" || registration.RegisteredSIPUsers != "" {
		t.Fatalf("expired dedicated registration remained in overview: %+v, %v", registration, err)
	}
	// A switched-off own login (waiting to pair, or turning it back on
	// failed) reports its username as Disabled, not as the shared line: the
	// page and its live updates both show the username, and Use shared line,
	// whenever SIPUser is set.
	passwords.mu.Lock()
	passwords.routes = map[string]*registrar{}
	passwords.mu.Unlock()
	var withAccounts struct {
		liveStatus
		Accounts []struct{ SIPUser, SIP string }
	}
	if err := json.Unmarshal(get("/status", 200), &withAccounts); err != nil || len(withAccounts.Accounts) != 1 ||
		withAccounts.Accounts[0].SIPUser != dedicatedUser || withAccounts.Accounts[0].SIP != "Disabled" || withAccounts.RegisteredSIPUsers != "" {
		t.Fatalf("switched-off own login shown wrongly: %+v, %v", withAccounts, err)
	}
	passwords.mu.Lock()
	passwords.values.AccountSIP, passwords.routes = previousAccounts, previousRoutes
	passwords.mu.Unlock()
	pair.mu.Lock()
	pair.identity = ""
	pair.mu.Unlock()
	dashboard := string(get("/", 200))
	if !strings.Contains(dashboard, `action="/backup"`) {
		t.Fatal("dashboard does not show the backup form")
	}
	if mode == "http" {
		if !strings.Contains(dashboard, `action="/restore"`) {
			t.Fatal("HTTP dashboard did not show the restore form")
		}
		const passphrase = "test passphrase for encrypted backup"
		fields := url.Values{"password": {password}, "passphrase": {passphrase}, "confirm-passphrase": {passphrase}}
		fields.Set("token", "invalid")
		post("/backup", fields, 403)
		fields.Del("token")
		fields.Set("password", "invalid")
		post("/backup", fields, 400)
		fields.Set("password", password)
		blob := post("/backup", fields, 200)
		if _, err := unsealBackup(blob, passphrase); err != nil {
			t.Fatalf("HTTP download did not contain an encrypted backup: %v", err)
		}
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"token": string(token[1]), "password": password, "passphrase": passphrase, "replace": "yes"} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		file, err := form.CreateFormFile("backup", "fixture.ringmeow-backup")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(blob); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", service.URL+"/restore", &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("Origin", service.URL)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		restorePage, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusAccepted || !bytes.Contains(restorePage, []byte("http://127.0.0.1:8443/")) {
			t.Fatalf("HTTP restore returned %d: %.150s", res.StatusCode, restorePage)
		}
		select {
		case <-restarted:
		case <-time.After(2 * time.Second):
			t.Fatal("restore did not schedule a restart")
		}
	}
	get("/qr", 404)
	post("/logout", url.Values{}, 303)
	get("/status", 401)
	get("/", 303)
	post("/login", url.Values{"password": {password}}, 303)
	post("/callers", url.Values{"token": {"invalid"}, "action": {"save"}, "phone": {"+447700900100"}}, 403)
	post("/callers", url.Values{"action": {"save"}, "phone": {"+447700900100"}}, 303)
	post("/callers", url.Values{"action": {"save"}, "key": {"447700900100@s.whatsapp.net"}, "phone": {"+447700900100"}, "username": {"Zoë O’Connor-Smith"}}, 303)
	saved, err := openCallerList(t.Context(), db, "allow", callers.legacy)
	if err != nil || saved.entries["447700900100@s.whatsapp.net"].Username != "Zoë O’Connor-Smith" {
		t.Fatalf("caller update did not persist: %v", err)
	}
	page = get("/", 200)
	if !strings.Contains(string(page), "Zoë O’Connor-Smith") || !strings.Contains(string(page), "+447700900100") {
		t.Fatal("dashboard does not show the full name and phone number")
	}
	post("/callers", url.Values{"action": {"remove"}, "key": {"447700900100@s.whatsapp.net"}}, 303)
	if len(callers.list()) != 0 {
		t.Fatal("removed caller remains active")
	}
	nextAdmin := strings.Repeat("z", 24)
	nextSIP := strings.Repeat("s", 24)
	post("/password", url.Values{"account": {"sip"}, "sip-user": {"6002"}, "current": {password}, "replacement": {nextSIP}, "confirmation": {nextSIP}}, 200)
	if _, active := registry.target(); active || registry.user != "6002" || registry.sip256 == "" || registry.sipMD5 == "" {
		t.Fatal("SIP password did not invalidate binding and update digest credentials")
	}
	post("/password", url.Values{"account": {"admin"}, "current": {"incorrect"}, "replacement": {nextAdmin}, "confirmation": {nextAdmin}}, 400)
	post("/password", url.Values{"account": {"admin"}, "current": {password}, "replacement": {nextAdmin}, "confirmation": {nextAdmin}}, 200)
	get("/status", 401)
	post("/login", url.Values{"password": {password}}, 401)
	post("/login", url.Values{"password": {nextAdmin}}, 303)
	get("/", 200)

	// An invalid file blocks a restart only while no allow list is saved:
	// once one is, a file is never read (see TestCallerFileIsReadOnlyOnce).
	if _, err := db.Exec("DELETE FROM ringmeow_caller_lists WHERE name = 'allow'"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(callers.legacy, []byte("[invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	post("/restart", url.Values{}, 400)
	select {
	case <-restarted:
		t.Fatal("invalid caller list triggered restart")
	default:
	}
	if err := os.WriteFile(callers.legacy, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	qrContext, cancelQR := context.WithCancel(t.Context())
	defer cancelQR()
	pair.mu.Lock()
	pair.cancelQR = cancelQR
	pair.qr = []byte("test QR")
	pair.mu.Unlock()
	get("/qr", 200)
	post("/pair/cancel", url.Values{"token": {"invalid"}}, 403)
	get("/qr", 200)
	post("/pair/cancel", url.Values{}, 303)
	get("/qr", 404)
	if !strings.Contains(string(get("/", 200)), `data-account="1" hidden`) {
		t.Fatal("cancelled account still visible on the dashboard")
	}
	if qrContext.Err() != context.Canceled {
		t.Fatal("cancelling pairing did not stop the QR session")
	}
	post("/unpair", url.Values{"token": {"invalid"}}, 403)
	post("/unpair", url.Values{}, 409)
	select {
	case <-restarted:
		t.Fatal("unpairing a disconnected account triggered restart")
	default:
	}
	post("/restart", url.Values{"token": {"invalid"}}, 403)
	post("/restart", url.Values{}, 202)
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("restart request was not delivered")
	}
	reloaded, err := loadAdminPasswords(t.Context(), db, legacy, "6001", "", "")
	if err != nil || !reloaded.snapshot().matchesAdmin(nextAdmin) || reloaded.snapshot().SIPUser != "6002" || reloaded.snapshot().SIP256 != registry.sip256 {
		t.Fatalf("updated credentials did not survive reload: %v", err)
	}

	get("/mfa/qr", 404)
	post("/mfa", url.Values{"action": {"start"}}, 303)
	page = get("/mfa", 200)
	get("/mfa/qr", 200)
	match := regexp.MustCompile(`<code>([A-Z2-7]{32})</code>`).FindSubmatch(page)
	if len(match) != 2 {
		t.Fatal("no setup key")
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(string(match[1]))
	if err != nil {
		t.Fatal(err)
	}
	step := time.Now().Unix() / 30
	code := totp(secret, step)
	recoveryPage := post("/mfa", url.Values{"action": {"enable"}, "password": {nextAdmin}, "code": {code}}, 200)
	recovery := regexp.MustCompile(`<code>([0-9a-f]{8}(?:-[0-9a-f]{8}){3})</code>`).FindAllSubmatch(recoveryPage, -1)
	if len(recovery) != 8 {
		t.Fatal("expected eight recovery codes")
	}
	get("/status", 401)
	post("/login", url.Values{"password": {nextAdmin}}, 401)
	post("/login", url.Values{"password": {nextAdmin}, "code": {code}}, 401)
	post("/login", url.Values{"password": {nextAdmin}, "code": {string(recovery[0][1])}}, 303)
	post("/logout", url.Values{}, 303)
	post("/login", url.Values{"password": {nextAdmin}, "code": {string(recovery[0][1])}}, 401)
	post("/login", url.Values{"password": {nextAdmin}, "code": {string(recovery[1][1])}}, 303)
	post("/mfa", url.Values{"action": {"disable"}, "password": {nextAdmin}, "code": {string(recovery[2][1])}}, 303)
	get("/status", 401)
	post("/login", url.Values{"password": {nextAdmin}}, 303)

	if !strings.Contains(string(get("/", 200)), `id="block-list" open>`) {
		t.Fatal("block list should start open with the fresh-install default")
	}
	post("/call-policy", url.Values{"mode": {"allow-list"}}, 303)
	if !strings.Contains(string(get("/", 200)), `id="block-list" >`) {
		t.Fatal("block list should start collapsed in allow-list mode")
	}
	post("/call-policy", url.Values{"mode": {"all"}}, 303)
	if !strings.Contains(string(get("/", 200)), `id="block-list" open>`) {
		t.Fatal("block list should start open in allow-all mode")
	}
	post("/blocked-callers", url.Values{"action": {"save"}, "phone": {"+447700900199"}}, 303)
	post("/blocked-callers", url.Values{
		"action": {"save"}, "key": {"447700900199@s.whatsapp.net"},
		"phone": {"+447700900199"}, "username": {"Alex Smith"},
	}, 303)
	if got := get("/", 200); !strings.Contains(html.UnescapeString(string(got)), "+447700900199") || !strings.Contains(string(got), "Alex Smith") || !strings.Contains(string(got), "© Ringmeow.com") {
		t.Fatal("dashboard is missing the block entry or copyright")
	}
	post("/ports", url.Values{"web": {"5060"}, "sip": {"5060"}, "password": {nextAdmin}}, 400)
	webListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	webPort := strconv.Itoa(webListener.Addr().(*net.TCPAddr).Port)
	post("/ports", url.Values{"web": {webPort}, "sip": {"5060"}, "password": {nextAdmin}}, 400)
	_ = webListener.Close()
	// A password manager can fill in the password and submit the form by
	// itself. Without the confirmation nothing is saved and nothing restarts.
	if page = post("/ports", url.Values{"web": {webPort}, "sip": {"5060"}, "password": {nextAdmin}}, 400); !strings.Contains(string(page), "did not restart") {
		t.Fatal("unconfirmed port change did not explain that nothing changed")
	}
	select {
	case <-restarted:
		t.Fatal("unconfirmed port change requested a restart")
	case <-time.After(600 * time.Millisecond):
	}
	if strconv.Itoa(passwords.snapshot().Ports.Web) == webPort {
		t.Fatal("unconfirmed port change was saved")
	}
	page = post("/ports", url.Values{"web": {webPort}, "sip": {"5060"}, "password": {nextAdmin}, "restart-confirmed": {"yes"}}, 202)
	if !strings.Contains(string(page), "127.0.0.1:"+webPort) {
		t.Fatal("port change did not display the new address")
	}
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("port change did not request restart")
	}
	reloaded, err = loadAdminPasswords(t.Context(), db, legacy, "6001", "", "")
	if err != nil || !reloaded.snapshot().AllowAllCalls || strconv.Itoa(reloaded.snapshot().Ports.Web) != webPort {
		t.Fatalf("updated policy or ports did not survive reload: %v", err)
	}

}

func TestPrototypeStartsWithEncryptedStoreAndHTTPS(t *testing.T) {
	t.Setenv("RINGMEOW_ADMIN_MODE", "https-mtls")
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	key, err := x509.MarshalPKCS8PrivateKey(fixture.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	write("server.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw})
	write("server.crt", certificate)
	write("admin-ca.crt", certificate)
	write("session-key", []byte(strings.Repeat("a2", 32)))
	write("sip-password", []byte("sip test password 24 characters"))
	write("admin-password", []byte("admin test password 24 characters"))
	t.Setenv("RINGMEOW_BIND", "127.0.0.1")
	t.Setenv("RINGMEOW_FRITZ_IP", "127.0.0.1")
	t.Setenv("RINGMEOW_SIP_USER", "6001")
	t.Setenv("RINGMEOW_SIP_MODE", "udp-lab")
	runtimeFile := filepath.Join(dir, "runtime.json")
	t.Setenv("RINGMEOW_RUNTIME_FILE", runtimeFile)
	initial, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := initial.Addr().String()
	port := strconv.Itoa(initial.Addr().(*net.TCPAddr).Port)
	_ = initial.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	sipPort := udpPort(t)
	database := filepath.Join(dir, "session.db")
	go func() { done <- runWithPaths(ctx, dir, dir, dir, database, sipPort, port) }()
	for ctx.Err() == nil {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			data, err := os.ReadFile(runtimeFile)
			if os.IsNotExist(err) {
				time.Sleep(15 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			var status struct {
				PID         int    `json:"pid"`
				WebPort     int    `json:"webPort"`
				SIPPort     int    `json:"sipPort"`
				SIPProtocol string `json:"sipProtocol"`
			}
			if err := json.Unmarshal(data, &status); err != nil ||
				status.PID != os.Getpid() || strconv.Itoa(status.WebPort) != port ||
				status.SIPPort != sipPort || status.SIPProtocol != "udp" {
				t.Fatalf("unexpected startup status: %+v, %v", status, err)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(runtimeFile); !os.IsNotExist(err) {
				t.Fatalf("service readiness file remains after shutdown: %v", err)
			}
			if info, err := os.Stat(database); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("session database permissions: %v %v", info, err)
			}
			return
		}
		select {
		case err := <-done:
			t.Fatalf("server exited during startup: %v", err)
		case <-time.After(15 * time.Millisecond):
		}
	}
	t.Fatal("HTTPS listener did not start")
}

func TestPhoneUnpairWaitsForSessionRemoval(t *testing.T) {
	restarted := false
	pair := &pairing{client: &whatsmeow.Client{}, root: t.Context(), paired: true, restart: func() { restarted = true }}
	checks := 0
	pair.phoneUnpaired(func(context.Context) bool {
		checks++
		status := pair.statusSnapshot(nil)
		if restarted || status.WhatsApp != "Disconnected" || !status.PairingActive {
			t.Fatal("phone unpair must report disconnected and block pairing until the saved device is removed")
		}
		return checks == 2
	})
	if !restarted {
		t.Fatal("removing the saved device did not trigger restart")
	}
}

func TestWhatsAppAccountsReplaceOnlyUnpairedSlot(t *testing.T) {
	first := &pairing{id: "first", paired: true, client: &whatsmeow.Client{}}
	second := &pairing{id: "second", paired: true, client: whatsmeow.NewClient(&store.Device{}, nil)}
	fresh := &pairing{id: "fresh", client: &whatsmeow.Client{}}
	accounts := whatsappAccounts{entries: []*pairing{first, second}, create: func() *pairing { return fresh }}
	accounts.replace(second)
	accounts.replace(second)
	if accounts.find("first") != first || accounts.find("second") != nil || accounts.find("fresh") != fresh {
		t.Fatal("replacement changed a different account or accepted a stale account ID")
	}
}

func TestDedicatedSIPCredentialsSurviveRestart(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := strings.Repeat("a", 24)
	sharedPassword := strings.Repeat("s", 24)
	dedicatedPassword := strings.Repeat("d", 24)
	settings, err := loadAdminPasswords(ctx, db, "", "6001", admin, sharedPassword)
	if err != nil {
		t.Fatal(err)
	}
	shared := &registrar{user: "6001"}
	settings.initializeRoutes(shared)
	if err := settings.changeAccountSIP(ctx, shared, "second", admin, "6002", dedicatedPassword, dedicatedPassword, "", false); err != nil {
		t.Fatal(err)
	}
	if err := settings.changeAccountSIP(ctx, shared, "third", admin, "6002", strings.Repeat("3", 24), strings.Repeat("3", 24), "", false); err == nil {
		t.Fatal("accepted a duplicate SIP username")
	}
	if err := settings.change(admin, strings.Repeat("n", 24), strings.Repeat("n", 24), "6002", shared); err == nil {
		t.Fatal("let the shared line take a dedicated username")
	}
	reloaded, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	reloaded.initializeRoutes(shared)
	first, _ := reloaded.accountRoute("first", shared)
	second, user := reloaded.accountRoute("second", shared)
	if first != shared || second == shared || user != "6002" || second.sip256 == "" {
		t.Fatal("dedicated SIP route was not restored independently of the shared line")
	}
	if err := reloaded.changeAccountSIP(ctx, shared, "second", admin, "", "", "", "", true); err != nil {
		t.Fatal(err)
	}
	if route, _ := reloaded.accountRoute("second", shared); route != shared {
		t.Fatal("account did not return to the shared line")
	}
}

func TestAuthenticatorCodeRFC6238(t *testing.T) {
	if got := totp([]byte("12345678901234567890"), 59/30); got != "287082" {
		t.Fatalf("incorrect six-digit truncation: %s", got)
	}
}

func TestDashboardServesHTTPAndHTTPSOnSamePort(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			_, _ = io.WriteString(w, "https")
		} else {
			_, _ = io.WriteString(w, "http")
		}
	})}
	wrapped := newDashboardListener(listener, fixture.TLS.Clone())
	done := make(chan error, 1)
	go func() { done <- server.Serve(wrapped) }()
	defer func() {
		_ = server.Close()
		if err := <-done; err != http.ErrServerClosed {
			t.Errorf("dashboard listener: %v", err)
		}
	}()

	// An ordinary client that connects without sending its first byte must
	// not block HTTP or HTTPS requests on the shared listener.
	idle, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	client := fixture.Client()
	client.Timeout = time.Second
	for _, scheme := range []string{"http", "https", "http"} {
		response, err := client.Get(scheme + "://" + listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != scheme {
			t.Fatalf("request using %s reported %q: %v", scheme, body, err)
		}
	}
}

func TestDefaultDashboardWorksWithoutCertificates(t *testing.T) {
	connection, config, err := (dashboardConnection{certificates: t.TempDir()}).resolveTLS()
	if err != nil || config != nil || connection.mode != "http" {
		t.Fatalf("default without certificates did not fall back to HTTP: %v", err)
	}
}

func TestDisconnectedWhatsAppAccountRecovery(t *testing.T) {
	original := &pairing{id: "original", paired: true, client: whatsmeow.NewClient(&store.Device{}, nil)}
	fresh := &pairing{id: "fresh", client: whatsmeow.NewClient(&store.Device{}, nil)}
	stopped, removed, credentialsRemoved := false, false, false
	candidate := &pairing{
		id: "candidate", paired: true, client: whatsmeow.NewClient(&store.Device{}, nil),
		stop:      func() { stopped = true },
		forgetSIP: func(context.Context) error { credentialsRemoved = true; return nil },
		forgetLocal: func(context.Context) error {
			if !stopped {
				t.Fatal("local session removed before the reconnect context was stopped")
			}
			removed = true
			return nil
		},
	}
	accounts := whatsappAccounts{entries: []*pairing{original, candidate}, create: func() *pairing { return fresh }}
	state := candidate.statusSnapshot(nil)
	if !state.CanFix || !state.CanRemove {
		t.Fatal("recovery should be available for a disconnected saved link")
	}
	if err := candidate.forgetDisconnected(t.Context(), true); err != nil || !removed {
		t.Fatalf("could not reset the local link: %v", err)
	}
	if credentialsRemoved {
		t.Fatal("Fix must preserve SIP credentials during re-pairing")
	}
	if accounts.replace(candidate) != fresh || accounts.find("original") != original || accounts.find("candidate") != nil {
		t.Fatal("Fix replaced the wrong row")
	}
	fresh.forgetLocal = func(context.Context) error { return nil }
	fresh.forgetSIP = func(context.Context) error { credentialsRemoved = true; return nil }
	if err := fresh.forgetDisconnected(t.Context(), false); err != nil || !credentialsRemoved {
		t.Fatalf("Remove did not clean up SIP settings: %v", err)
	}
	accounts.remove(fresh)
	if len(accounts.list()) != 1 || accounts.find("original") != original {
		t.Fatal("Remove changed another account")
	}
}

func TestFreshCallPolicyAndSavedPreference(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	legacy := filepath.Join(dir, "credentials.json")
	db, err := openSessionDB(filepath.Join(dir, "session.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settings, err := loadAdminPasswords(ctx, db, legacy, "6001", strings.Repeat("a", 24), strings.Repeat("s", 24))
	if err != nil {
		t.Fatal(err)
	}
	if !settings.snapshot().AllowAllCalls {
		t.Fatal("fresh installation must allow non-blocked callers")
	}
	if err := settings.setCallPolicy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadAdminPasswords(ctx, db, legacy, "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.snapshot().AllowAllCalls {
		t.Fatal("saved allow-list-only preference was overwritten")
	}
}
