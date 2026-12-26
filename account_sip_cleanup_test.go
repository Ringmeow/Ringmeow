package main

import (
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRemovedAccountReleasesDeviceAndCredentials(t *testing.T) {
	ctx := t.Context()
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "test admin password long enough"
	p, err := loadAdminPasswords(ctx, db, "", "6001", admin, "test shared SIP password long enough")
	if err != nil {
		t.Fatal(err)
	}
	bind, peer := netip.MustParseAddr("192.168.0.101"), netip.MustParseAddr("192.168.0.254")
	extra := netip.MustParseAddr("192.168.0.118")
	shared := &registrar{peer: peer, approvedPeers: []netip.Addr{extra}, protocol: "udp"}
	shared.applyPassword(p.snapshot())
	p.initializeRoutes(shared)
	gone, keep := "123456@s.whatsapp.net", "789012@s.whatsapp.net"
	a, b := "dedicated SIP password number one", "dedicated SIP password number two"
	if err := p.changeAccountSIP(ctx, shared, gone, admin, "6002", a, a, extra.String(), false); err != nil {
		t.Fatal(err)
	}
	if err := p.changeAccountSIP(ctx, shared, keep, admin, "6003", b, b, "", false); err != nil {
		t.Fatal(err)
	}
	goneRoute, _ := p.accountRoute(gone, shared)
	keepRoute, _ := p.accountRoute(keep, shared)
	goneRoute.bindingExpiry = time.Now().Add(time.Hour)
	keepRoute.bindingExpiry = time.Now().Add(time.Hour)
	connection := dashboardConnection{address: bind, ports: servicePorts{Web: 8443, SIP: 5060}, sipProtocol: "udp"}
	devices := sipDevices{Default: peer.String()}
	if err := p.saveSIPDevices(ctx, connection, devices, admin); err == nil || !strings.Contains(err.Error(), "Reassign accounts") {
		t.Fatalf("active account should protect its device: %v", err)
	}
	if err := p.removeAccountSIP(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if _, ok := goneRoute.target(); ok || p.outgoingRegistrar("6002", shared) != nil {
		t.Fatal("deleted route still works")
	}
	if _, ok := keepRoute.target(); !ok || p.outgoingRegistrar("6003", shared) != keepRoute {
		t.Fatal("unrelated route was revoked")
	}
	if err := p.saveSIPDevices(ctx, connection, devices, admin); err != nil {
		t.Fatalf("removed account still pins device: %v", err)
	}
	restored, err := loadAdminPasswords(ctx, db, "", "6001", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.snapshot().AccountSIP) != 1 || restored.snapshot().AccountSIP[keep].User != "6003" {
		t.Fatal("removed credentials remain in stored settings")
	}
	if err := restored.pruneOrphanSIP(ctx, map[string]bool{keep: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(restored.snapshot().AccountSIP) != 1 {
		t.Fatal("linked account was incorrectly pruned")
	}
	if err := restored.pruneOrphanSIP(ctx, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(restored.snapshot().AccountSIP) != 0 {
		t.Fatal("orphaned credentials were not pruned")
	}
}
