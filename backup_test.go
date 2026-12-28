package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polymorfa/hypermeow/proto/waAdv"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
)

func TestEncryptedBackupAndRestore(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	key := strings.Repeat("12", 32)
	state := filepath.Join(root, "session.db")
	db, err := openSessionDB(state, key)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	admin := strings.Repeat("a", 24)
	settings, err := loadAdminPasswords(ctx, db, "", "6001", admin, strings.Repeat("s", 24))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.setSharedLineEnabled(ctx, &registrar{}, true); err != nil {
		t.Fatal(err)
	}
	if err := settings.saveOutgoingCalls(ctx, false, "GB", admin); err != nil {
		t.Fatal(err)
	}
	if err := settings.setCallPolicy(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	alerts := alertSettings{Ring: true, Enabled: true, To: "owner@example.com", From: "sender@example.com", Host: "smtp.example.com", Port: 465, Security: "tls", Username: "sender@example.com", Password: "app password", Minutes: 30, RingSeconds: 45}
	if err := settings.saveAlerts(ctx, alerts, admin); err != nil {
		t.Fatal(err)
	}
	account := "123456@s.whatsapp.net"
	if err := settings.setSIPDeviceName(ctx, []sipDeviceStatus{{IP: "192.168.1.20"}}, "192.168.1.20", "Kitchen phone"); err != nil {
		t.Fatal(err)
	}
	if err := settings.setAccountName(ctx, account, "Granny"); err != nil {
		t.Fatal(err)
	}
	if err := settings.setAccountCallerMode(ctx, account, "allow-list"); err != nil {
		t.Fatal(err)
	}
	if err := settings.editAccountCaller(ctx, account, "allow", "", &caller{Phone: "+447700900120", Username: "Private allowed", Important: true}); err != nil {
		t.Fatal(err)
	}
	if err := settings.editAccountCaller(ctx, account, "block", "", &caller{LID: "991122", Username: "Private blocked"}); err != nil {
		t.Fatal(err)
	}

	schedule := dndSchedule{Zone: "Europe/London", Manual: true, Weekly: "Mon 22:00 07:00",
		Calendar: "ring 2026-12-08T04:00 2026-12-08T05:00", Until: time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)}
	if err := settings.saveDND(ctx, account, schedule); err != nil {
		t.Fatal(err)
	}
	if err := settings.noteDND(ctx, account, schedule.Until, "Manual Do Not Disturb"); err != nil {
		t.Fatal(err)
	}
	if err := sqlstore.NewWithDB(db, "sqlite3", nil).Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE fixture (value TEXT); INSERT INTO fixture VALUES ('original')"); err != nil {
		t.Fatal(err)
	}
	addFixtureWhatsAppDevice(t, ctx, db)
	shared := &registrar{peer: netip.MustParseAddr("127.0.0.1")}
	settings.initializeRoutes(shared)
	dedicated := "dedicated test password for backup"
	if err := settings.changeAccountSIP(ctx, shared, account, admin, "6222", dedicated, dedicated, "", false); err != nil {
		t.Fatal(err)
	}
	passphrase := "Fixture backup passphrase"
	ports := servicePorts{Web: 8443, SIP: 15061}
	if err := settings.savePorts(ctx, dashboardConnection{ports: ports, sipProtocol: "udp"}, ports, "udp", admin, true); err != nil {
		t.Fatal(err)
	}
	lists := backupLists{Allow: []caller{{Phone: "+447700900100", Username: "Allowed Fixture", Important: true}}, Block: []caller{{Phone: "+447700900101", Username: "Blocked Fixture"}}}
	activeDevices := &sipDevices{Bind: "127.0.0.1", Default: "127.0.0.1"}
	manager := backupManager{db: db, state: state, config: root, key: key, user: "6001", activeDevices: activeDevices}
	blob, err := manager.download(ctx, lists, ports, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "Private allowed") || strings.Contains(string(blob), "Private blocked") || strings.Contains(string(blob), "Blocked Fixture") || strings.Contains(string(blob), key) || strings.Contains(string(blob), "app password") || strings.Contains(string(blob), "smtp.example.com") {
		t.Fatal("secret data appeared outside the encrypted envelope")
	}
	if _, err := unsealBackup(blob, "Wrong fixture passphrase"); err == nil {
		t.Fatal("backup opened with the wrong passphrase")
	}
	blob[len(blob)-1] ^= 1
	if _, err := unsealBackup(blob, passphrase); err == nil {
		t.Fatal("backup opened after tampering")
	}
	blob[len(blob)-1] ^= 1
	if _, err := db.Exec("UPDATE fixture SET value = 'changed'"); err != nil {
		t.Fatal(err)
	}
	connection := dashboardConnection{ports: ports, address: netip.MustParseAddr("127.0.0.1"), sipProtocol: "udp", localAdmin: true}
	access := restoreDashboardAccess{}
	if _, _, err := manager.prepareRestore(ctx, blob, passphrase, connection, "", true, false, &access); err == nil || !strings.Contains(err.Error(), "Open the dashboard over HTTPS") {
		t.Fatal("HTTP-disabled backup could lock out an HTTP browser")
	}
	access.HTTPSRequest = true
	if got, _, err := manager.prepareRestore(ctx, blob, passphrase, connection, "", true, false, &access); err != nil || got != ports || !access.HTTPDisabled {
		t.Fatalf("stage restore: %v, %v", got, err)
	}
	other := backupManager{db: db, config: root, user: "6001", activeDevices: activeDevices}
	other.key = strings.Repeat("34", 32)
	other.state = filepath.Join(t.TempDir(), "other.db")
	if _, _, err := other.prepareRestore(ctx, blob, passphrase, connection, "", true, false, &access); err != nil {
		t.Fatal(err)
	}
	target, err := openSessionDB(other.state+".restore", other.key)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	devices, err := sqlstore.NewWithDB(target, "sqlite3", nil).GetAllDevices(ctx)
	if err != nil || len(devices) != 0 {
		t.Fatal("copied sessions")
	}
	resumed, err := loadAdminPasswords(ctx, target, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.pruneOrphanSIP(ctx, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	resumed.initializeRoutes(shared)
	if err := resumed.activatePairedSIP(ctx, "999@s.whatsapp.net", "999:1@s.whatsapp.net", shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if resumed.outgoingRegistrar("6222", shared) != nil {
		t.Fatal("mismatched identity activated")
	}
	if err := resumed.activatePairedSIP(ctx, account, "restored-device", shared, time.Now()); err != nil {
		t.Fatal(err)
	}
	if resumed.outgoingRegistrar("6222", shared) == nil {
		t.Fatal("matching identity did not activate")
	}
	if err := resumed.removeAccountSIP(ctx, account); err != nil || resumed.outgoingRegistrar("6222", shared) != nil {
		t.Fatal("explicit removal failed")
	}
	var marker string
	if err := db.QueryRow("SELECT value FROM fixture").Scan(&marker); err != nil || marker != "changed" {
		t.Fatal("staging changed the live database")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := activateRestore(state, root); err != nil {
		t.Fatal(err)
	}
	db, err = openSessionDB(state, key)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restoredCredentials, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if restoredDevices := restoredCredentials.snapshot().SIPDevices; restoredDevices == nil || *restoredDevices != *activeDevices {
		t.Fatalf("restored SIP settings: got %+v, want %+v", restoredDevices, activeDevices)
	}
	saved, err := sqlstore.NewWithDB(db, "sqlite3", nil).GetAllDevices(ctx)
	if err != nil || len(saved) != 1 {
		t.Fatalf("same-install restore did not retain its linked device: %v, %v", len(saved), err)
	}
	if err := restoreCallerFiles(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT value FROM fixture").Scan(&marker); err != nil || marker != "original" {
		t.Fatal("restored database did not contain the original value")
	}
	restoredLists, err := openCallerLists(ctx, db, root)
	if err != nil || restoredLists.blocked.entries["447700900101@s.whatsapp.net"].Username != "Blocked Fixture" {
		t.Fatal("block list was not restored")
	}
	if !restoredLists.entries["447700900100@s.whatsapp.net"].Important {
		t.Fatal("important caller flag was not restored")
	}
	for _, name := range []string{"allowlist.json", "blocklist.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("restore left a plain %s", name)
		}
	}
	restored, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	restoredValues := restored.snapshot()
	if restoredValues.AccountSIP[account].PendingPair || restoredValues.AccountSIP[account].User != "6222" {
		t.Fatal("same installation lost SIP account")
	}
	if restoredValues.SIPDeviceNames["192.168.1.20"] != "Kitchen phone" {
		t.Fatal("SIP device name was not restored")
	}
	if restoredValues.AccountNames[account] != "Granny" {
		t.Fatal("friendly account name was not restored")
	}
	if restoredValues.Alerts != alerts {
		t.Fatalf("alert settings, including the encrypted SMTP password, were not restored: %+v", restoredValues.Alerts)
	}
	if restoredValues.SharedSIPDisabled || restoredValues.OutgoingCalls {
		t.Fatal("shared SIP line preference was not restored")
	}
	if !restoredValues.HTTPDisabled {
		t.Fatal("HTTPS-only access preference was not restored")
	}
	policy := restoredValues.AccountCallerPolicies[account]
	if policy.effectiveMode() != "allow-list" || len(policy.Allow) != 1 || !policy.Allow[0].Important || policy.Allow[0].Phone != "+447700900120" || len(policy.Block) != 1 || policy.Block[0].LID != "991122" {
		t.Fatalf("per-account caller rules were not restored: %+v", policy)
	}
	if got := restoredValues.DND[account]; got != schedule {
		t.Fatalf("Do Not Disturb settings were not restored: %+v", got)
	}
	if history := restoredValues.DNDHistory[account]; len(history) != 1 || history[0].Reason != "Manual Do Not Disturb" {
		t.Fatalf("Do Not Disturb history was not restored: %+v", history)
	}
	previous, err := filepath.Glob(state + ".before-restore-*")
	if err != nil || len(previous) != 2 {
		t.Fatal("restore did not retain the old database and caller-list rollback copies")
	}
	if _, err := os.Stat(state + ".restore"); !os.IsNotExist(err) {
		t.Fatal("restore was left pending")
	}
}

func addFixtureWhatsAppDevice(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	device := sqlstore.NewWithDB(db, "sqlite3", nil).NewDevice()
	id := types.NewADJID("447700900199", 0, 1)
	device.ID = &id
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte("fixture"),
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreCanUseFreePorts(t *testing.T) {
	web, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	sip, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sip.Close()
	occupied := servicePorts{Web: web.Addr().(*net.TCPAddr).Port, SIP: sip.LocalAddr().(*net.UDPAddr).Port}
	if occupied.Web == occupied.SIP {
		t.Skip("TCP and UDP received the same ephemeral port")
	}
	address := netip.MustParseAddr("127.0.0.1")
	connection := dashboardConnection{address: address, sipProtocol: "udp"}
	if _, err := connection.restorePorts(occupied, address, false); !errors.Is(err, errWebPortBusy) {
		t.Fatalf("restore without permission returned %v", err)
	}
	selected, err := connection.restorePorts(occupied, address, true)
	if err != nil {
		t.Fatal(err)
	}
	if selected.Web < 18443 || selected.Web > 18482 || selected.SIP < 15061 || selected.SIP > 15100 {
		t.Fatalf("unexpected replacement ports: %+v", selected)
	}
	if err := connection.checkPorts(selected, address); err != nil {
		t.Fatalf("replacement ports are unavailable: %v", err)
	}
}
