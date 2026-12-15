package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

func defaultAdminLANAddress() netip.Addr {
	// Connecting a UDP socket selects the default route without sending a packet.
	route := netip.MustParseAddrPort("192.0.2.1:9")
	socket, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(route))
	if err == nil {
		address := socket.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		socket.Close()
		if address.IsPrivate() {
			return address
		}
	}
	addresses, err := net.InterfaceAddrs()
	if err == nil {
		var candidate netip.Addr
		for _, item := range addresses {
			prefix, err := netip.ParsePrefix(item.String())
			if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() {
				continue
			}
			if candidate.IsValid() && candidate != prefix.Addr() {
				return netip.Addr{}
			}
			candidate = prefix.Addr()
		}
		return candidate
	}
	return netip.Addr{}
}

func lanDashboardTLS(directory string, address netip.Addr) (*tls.Config, error) {
	configuration := func(pair tls.Certificate) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	}
	validForAddress := func(pair tls.Certificate) bool {
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		now := time.Now()
		return err == nil && !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter) && leaf.VerifyHostname(address.String()) == nil
	}
	explicit, err := tls.LoadX509KeyPair(filepath.Join(directory, "server.crt"), filepath.Join(directory, "server.key"))
	if err == nil && validForAddress(explicit) {
		return configuration(explicit), nil
	}
	path := filepath.Join(directory, "dashboard-lan.pem")
	if address.IsLoopback() {
		path = filepath.Join(directory, "dashboard-loopback.pem")
	}
	if existing, err := os.ReadFile(path); err == nil {
		pair, parseErr := tls.X509KeyPair(existing, existing)
		if parseErr != nil {
			return nil, errors.New("could not read the LAN Dashboard certificate")
		}
		if validForAddress(pair) {
			return configuration(pair), nil
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Ringmeow Dashboard"},
		NotBefore:    now.Add(-5 * time.Minute), NotAfter: now.AddDate(1, 0, 0),
		IPAddresses: []net.IP{net.IP(address.AsSlice())},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	data := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey})...)
	temporary, err := os.CreateTemp(directory, ".dashboard-lan-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.Write(data)
	closeErr := temporary.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return nil, err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil, err
	}
	return configuration(pair), nil
}

func useLANDashboardCertificate(config *tls.Config, directory string, address netip.Addr) error {
	lanTLS := config
	if address.IsValid() {
		var err error
		lanTLS, err = lanDashboardTLS(directory, address)
		if err != nil {
			return err
		}
	}
	loop, err := lanDashboardTLS(directory, netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		return err
	}
	if err := savePublicCert(directory, "loopback.crt", loop.Certificates[0].Certificate[0]); err != nil {
		return err
	}
	primary := config.Certificates[0]
	leaf, err := x509.ParseCertificate(primary.Certificate[0])
	if err != nil {
		return err
	}
	config.Certificates = nil
	config.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		local, err := netip.ParseAddrPort(hello.Conn.LocalAddr().String())
		if err == nil && local.Addr().Unmap().IsLoopback() && hello.ServerName == "" {
			return &loop.Certificates[0], nil
		}
		if hello.ServerName != "" && leaf.VerifyHostname(hello.ServerName) == nil ||
			!address.IsValid() || err == nil && local.Addr().Unmap() != address {
			return &primary, nil
		}
		return &lanTLS.Certificates[0], nil
	}
	return nil
}
