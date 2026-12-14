package main

import (
	"github.com/emiago/sipgo/sip"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDisableSharedLineDoesNotDisableDedicatedAccounts(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := "test admin password long enough"
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", admin, "test shared SIP password long enough")
	if err != nil {
		t.Fatal(err)
	}
	primary, extra := netip.MustParseAddr("192.168.50.20"), netip.MustParseAddr("192.168.50.21")
	shared := &registrar{peer: primary, approvedPeers: []netip.Addr{extra}, protocol: "udp"}
	shared.applyPassword(p.snapshot())
	p.initializeRoutes(shared)
	if !p.snapshot().SharedSIPDisabled || !p.snapshot().OutgoingCalls {
		t.Fatal("incorrect new installation defaults")
	}
	if err := p.setSharedLineEnabled(t.Context(), shared, true); err != nil {
		t.Fatal(err)
	}
	identity := "123456@s.whatsapp.net"
	secret := "test dedicated SIP password long enough"
	if err := p.changeAccountSIP(t.Context(), shared, identity, admin, "6002", secret, secret, extra.String(), false); err != nil {
		t.Fatal(err)
	}
	dedicated, _ := p.accountRoute(identity, shared)
	shared.bindingExpiry = time.Now().Add(time.Hour)
	dedicated.bindingExpiry = time.Now().Add(time.Hour)
	if _, ok := shared.target(); !ok {
		t.Fatal("shared line is not explicitly enabled")
	}
	if err := p.setSharedLineEnabled(t.Context(), shared, false); err != nil {
		t.Fatal(err)
	}
	if _, state := shared.registrationStatus(); state != "Disabled" {
		t.Fatalf("shared status %s", state)
	}
	if _, ready := dedicated.target(); !ready {
		t.Fatal("dedicated line was disabled with shared line")
	}
	if p.outgoingRegistrar("6001", shared) != nil || p.outgoingRegistrar("6002", shared) != dedicated {
		t.Fatal("outbound registration isolation failed")
	}
	for _, tc := range []struct {
		user string
		addr netip.Addr
		want int
	}{{"6001", primary, 403}, {"6002", extra, 401}} {
		req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "whatssip.local"})
		req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: tc.user, Host: "whatssip.local"}})
		req.SetSource(netip.AddrPortFrom(tc.addr, 5060).String())
		tx := new(registrarTestTx)
		p.register(shared, req, tx)
		if tx.last != tc.want {
			t.Fatalf("%s returned %d, want %d", tc.user, tx.last, tc.want)
		}
	}
	if rows := p.sipDeviceStatuses(shared); rows[0].State != "Disabled" || rows[1].State != "Registered" {
		t.Fatalf("unexpected device states %+v", rows)
	}
	restored, err := loadAdminPasswords(t.Context(), db, "", "6001", "", "")
	if err != nil || !restored.snapshot().SharedSIPDisabled {
		t.Fatal("disabled shared preference was not persisted")
	}
	if err := p.setSharedLineEnabled(t.Context(), shared, true); err != nil {
		t.Fatal(err)
	}
	if _, state := shared.registrationStatus(); state != "Waiting for registration" {
		t.Fatalf("reenabled line did not require fresh registration: %s", state)
	}
}
