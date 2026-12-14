package main

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGeneratedCertificateOwnership(t *testing.T) {
	dir := t.TempDir()
	address := netip.MustParseAddr("192.168.88.1")
	cfg, err := lanDashboardTLS(dir, address)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile(filepath.Join(dir, "dashboard-lan.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), bundle, 0600); err != nil {
		t.Fatal(err)
	}
	if err := savePublicCert(dir, "server.crt", cfg.Certificates[0].Certificate[0]); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		v, e := os.ReadFile(filepath.Join(dir, name))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	original := read("server.crt")
	future := time.Now().AddDate(1, 0, 1)
	if err := renewGeneratedCertificate(dir, future); err != nil || string(original) != string(read("server.crt")) {
		t.Fatal("changed custom certificate")
	}
	if err := useLANDashboardCertificate(cfg, dir, address); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(read("loopback.crt")) {
		t.Fatal("no loopback certificate")
	}
	pair, err := tls.X509KeyPair(read("loopback.crt"), read("dashboard-loopback.pem"))
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = leaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: roots}); err != nil {
		t.Fatal(err)
	}
	if err := writeCertFile(dir, "generated.sha256", []byte(fmt.Sprintf("%x", sha256.Sum256(original)))); err != nil {
		t.Fatal(err)
	}
	if err := renewGeneratedCertificate(dir, future); err != nil || string(original) == string(read("server.crt")) {
		t.Fatalf("renewal failed %v", err)
	}
}
func TestLegacyDefaultsSurviveReload(t *testing.T) {
	dir := t.TempDir()
	db, err := openSessionDB(filepath.Join(dir, "test.db"), strings.Repeat("ba", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(legacy, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		p, err := loadAdminPasswords(t.Context(), db, legacy, "6001", strings.Repeat("a", 26), strings.Repeat("b", 26))
		if err != nil {
			t.Fatal(err)
		}
		if p.snapshot().SharedSIPDisabled || p.snapshot().OutgoingCalls {
			t.Fatal("legacy preferences lost")
		}
	}
}
func TestMissingSIPInterface(t *testing.T) {
	if !missingLocalBind("192.168.233.241") || missingLocalBind("garbage") || missingLocalBind("127.0.0.1") {
		t.Fatal("incorrect recovery condition")
	}
}
