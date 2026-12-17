package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/polymorfa/hypermeow/store/sqlstore"
)

func TestDashboardFirstRunRestore(t *testing.T) {
	ctx := t.Context()
	const previousPassword = "fixture previous admin password"
	const passphrase = "encrypted file passphrase"
	const code = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ports := servicePorts{Web: 8443, SIP: 5060}
	source := t.TempDir()
	sourceKey := strings.Repeat("a1", 32)
	sourceState := filepath.Join(source, "session.db")
	db, err := openSessionDB(sourceState, sourceKey)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := loadAdminPasswords(ctx, db, "", "6001", previousPassword, "fixture previous sip password"); err != nil {
		t.Fatal(err)
	}
	if err := sqlstore.NewWithDB(db, "sqlite3", nil).Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	addFixtureWhatsAppDevice(t, ctx, db)
	original := backupManager{db: db, state: sourceState, config: source, key: sourceKey, user: "6001"}
	blob, err := original.download(ctx, backupLists{}, ports, passphrase)
	if err != nil {
		t.Fatal(err)
	}

	target := t.TempDir()
	targetState := filepath.Join(target, "session.db")
	targetKey := strings.Repeat("b2", 32)
	freshDB, err := openSessionDB(targetState, targetKey)
	if err != nil {
		t.Fatal(err)
	}
	defer freshDB.Close()
	passwords, err := loadAdminPasswords(ctx, freshDB, "", "6001", code, "distinct first-run sip password")
	if err != nil {
		t.Fatal(err)
	}
	passwords.beginSetup(code, filepath.Join(target, "setup-code"))
	activeDevices := &sipDevices{Bind: "127.0.0.1", Default: "127.0.0.1"}
	restore := backupManager{db: freshDB, state: targetState, config: target, key: targetKey, user: "6001", activeDevices: activeDevices}
	pair := &pairing{restart: func() {}}
	connection := dashboardConnection{address: netip.MustParseAddr("127.0.0.1"), ports: ports, sipProtocol: "udp", backup: &restore}
	linuxConnection := connection
	linuxConnection.localAdmin = true
	if _, _, err := restore.prepareRestore(ctx, blob, passphrase, linuxConnection, "", false, false); err == nil || !strings.Contains(err.Error(), "No LAN SIP device is configured") {
		t.Fatalf("Linux restore of a backup without a SIP device must ask for an address or local-only confirmation: %v", err)
	}
	handler := pair.dashboardHandler(passwords, nil, nil, nil, connection)
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/login?setup=restore", nil))
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(token) != 2 || !strings.Contains(page.Body.String(), "Restore from backup") {
		t.Fatal("first-run restore form not available")
	}
	submit := func(remote, submitted, fallback, localOnly string, want int) {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"token": token[1], "setup-code": submitted, "passphrase": passphrase, "replace": "yes", "restore-sip-device": fallback, "restore-local-only": localOnly} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		part, err := form.CreateFormFile("backup", "fixture.ringmeow-backup")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(blob); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/restore?setup=restore", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		request.RemoteAddr = remote
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("restore got %d, want %d: %.500s", response.Code, want, response.Body.String())
		}
	}
	submit("192.168.0.11:1234", code, "", "", http.StatusUnauthorized)
	submit("127.0.0.1:1234", "invalid", "", "", http.StatusUnauthorized)
	submit("127.0.0.1:1234", code, "", "", http.StatusBadRequest)
	if _, err := os.Stat(targetState + ".restore"); !os.IsNotExist(err) {
		t.Fatal("a local-only restore was queued without confirmation")
	}
	submit("127.0.0.1:1234", code, "127.0.0.2", "yes", http.StatusAccepted)
	if _, err := os.Stat(targetState + ".restore"); err != nil {
		t.Fatal(err)
	}
	if err := freshDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := activateRestore(targetState, target); err != nil {
		t.Fatal(err)
	}
	restoredDB, err := openSessionDB(targetState, targetKey)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredDB.Close()
	saved, err := sqlstore.NewWithDB(restoredDB, "sqlite3", nil).GetAllDevices(ctx)
	if err != nil || len(saved) != 0 {
		t.Fatalf("foreign backup reused a linked device: %v, %v", len(saved), err)
	}
	restored, err := loadAdminPasswords(ctx, restoredDB, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if devices := restored.snapshot().SIPDevices; devices == nil || devices.Default != "127.0.0.2" || devices.Bind != "127.0.0.1" {
		t.Fatalf("an older backup ignored the supplied fallback SIP device: %+v", devices)
	}
	if !restored.snapshot().matchesAdmin(previousPassword) {
		t.Fatal("restore did not keep the admin password from the backup")
	}
}
