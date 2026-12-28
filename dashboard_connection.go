package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type dashboardConnection struct {
	sipRecovery         bool
	firewallSocket      string
	managedHostFirewall bool
	mode                string
	certificates        string
	address             netip.Addr
	lanAddress          netip.Addr
	localAdmin          bool
	secondaryWebPort    int
	httpConfigurable    bool
	savedHTTPDisabled   bool
	ports               servicePorts
	sipProtocol         string
	savedSIPTransport   string
	savedDevices        *sipDevices
	backup              *backupManager
	voicemail           *voicemailBox
	backupMailer        *backupMailer
}

func (c dashboardConnection) webAddress(sipAddress netip.Addr) netip.Addr {
	if c.localAdmin {
		return netip.MustParseAddr("127.0.0.1")
	}
	return sipAddress
}

func (c dashboardConnection) webListenAddress(sipAddress netip.Addr) netip.Addr {
	if c.localAdmin {
		return netip.IPv4Unspecified()
	}
	return sipAddress
}

func (c dashboardConnection) canConfigureSIP() bool {
	return c.localAdmin || c.managedHostFirewall
}

// Standard web URLs can use the companion port without changing the primary
// listener. Non-Debian/Docker hosts retain their configured single-port access.
func (c dashboardConnection) companionPort() int {
	if !c.localAdmin {
		return 0
	}
	if c.ports.Web == 443 && c.mode == "both" {
		return 80
	}
	if c.ports.Web == 80 && (c.mode == "both" || c.mode == "https" || c.mode == "https-mtls") {
		return 443
	}
	return 0
}

func (c dashboardConnection) checkPorts(ports servicePorts, sipAddress netip.Addr) error {
	current := c.ports
	if ports.Web == c.secondaryWebPort && c.secondaryWebPort != 0 {
		current.Web = ports.Web
	}
	if sipAddress != c.address {
		current.SIP = 0
		if !c.localAdmin {
			current.Web = 0
		}
	}
	return ports.checkAvailableAt(current, c.webListenAddress(sipAddress), sipAddress, c.sipProtocol)
}

func (c dashboardConnection) restorePorts(ports servicePorts, sipAddress netip.Addr, useFreePorts bool) (servicePorts, error) {
	nextWeb, nextSIP := 18443, 15061
	for {
		err := c.checkPorts(ports, sipAddress)
		if err == nil {
			return ports, nil
		}
		if !errors.Is(err, errWebPortBusy) && !errors.Is(err, errSIPPortBusy) {
			return servicePorts{}, err
		}
		if !useFreePorts {
			return servicePorts{}, fmt.Errorf("%w Select Use a free port if a saved port is busy, then choose the backup again and retry.", err)
		}
		if errors.Is(err, errWebPortBusy) {
			if nextWeb == ports.SIP {
				nextWeb++
			}
			if nextWeb > 18482 {
				return servicePorts{}, errors.New("No alternate Dashboard port is available between 18443 and 18482.")
			}
			ports.Web, nextWeb = nextWeb, nextWeb+1
		} else {
			if nextSIP == ports.Web {
				nextSIP++
			}
			if nextSIP > 15100 {
				return servicePorts{}, errors.New("No alternate SIP port is available between 15061 and 15100.")
			}
			ports.SIP, nextSIP = nextSIP, nextSIP+1
		}
	}
}

func loadSIPTLS(certificates string) (*tls.Config, *tls.Config, error) {
	certPath := filepath.Join(certificates, "sip-server.crt")
	keyPath := filepath.Join(certificates, "sip-server.key")
	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)
	if os.IsNotExist(certErr) && os.IsNotExist(keyErr) {
		certPath = filepath.Join(certificates, "server.crt")
		keyPath = filepath.Join(certificates, "server.key")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, nil, errors.New("invalid SIP certificate or key")
	}
	server := &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}} // #nosec G402 -- SIP TLS stays on TLS 1.2 for home phones and routers (such as a FRITZ!Box); the Dashboard uses newer TLS
	peer := &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}                                          // #nosec G402 -- SIP TLS stays on TLS 1.2 for home phones and routers (such as a FRITZ!Box); the Dashboard uses newer TLS
	trusted, err := os.ReadFile(filepath.Join(certificates, "sip-peer-ca.crt"))
	if os.IsNotExist(err) {
		trusted, err = os.ReadFile(filepath.Join(certificates, "fritz-ca.crt"))
	}
	switch {
	case err == nil:
		peer.RootCAs = x509.NewCertPool()
		if !peer.RootCAs.AppendCertsFromPEM(trusted) {
			return nil, nil, errors.New("invalid SIP peer CA")
		}
	case !os.IsNotExist(err):
		return nil, nil, errors.New("could not read SIP peer CA")
	}
	return server, peer, nil
}

func (c dashboardConnection) tlsConfig() (*tls.Config, error) {
	switch c.mode {
	case "http":
		return nil, nil
	case "both", "https", "https-mtls":
	default:
		return nil, errors.New("invalid dashboard connection mode")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(c.certificates, "server.crt"), filepath.Join(c.certificates, "server.key"))
	if err != nil {
		return nil, errors.New("The dashboard certificate or private key could not be loaded.")
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	if c.mode == "https-mtls" {
		pem, err := os.ReadFile(filepath.Join(c.certificates, "admin-ca.crt"))
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid admin CA")
		}
		config.ClientAuth, config.ClientCAs = tls.RequireAndVerifyClientCert, pool
	}
	return config, nil
}

func (c dashboardConnection) resolveTLS() (dashboardConnection, *tls.Config, error) {
	if c.mode != "" {
		config, err := c.tlsConfig()
		return c, config, err
	}

	c.mode = "both"
	config, err := c.tlsConfig()
	if err == nil {
		cert, parseErr := x509.ParseCertificate(config.Certificates[0].Certificate[0])
		now := time.Now()
		if parseErr == nil && !now.Before(cert.NotBefore) && !now.After(cert.NotAfter) {
			return c, config, nil
		}
	}
	c.mode = "http"
	return c, nil, nil
}

type bufferedDashboardConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedDashboardConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// dashboardListener identifies TLS records and preserves the inspected byte
// for the HTTP server. Classification is bounded independently of HTTP reads.
type dashboardListener struct {
	net.Listener
	tls   *tls.Config
	ready chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newDashboardListener(listener net.Listener, config *tls.Config) *dashboardListener {
	l := &dashboardListener{Listener: listener, tls: config, ready: make(chan net.Conn), done: make(chan struct{})}
	go l.dispatch()
	return l
}

func (l *dashboardListener) dispatch() {
	slots := make(chan struct{}, 32)
	for {
		select {
		case slots <- struct{}{}:
		case <-l.done:
			return
		}
		conn, err := l.Listener.Accept()
		if err != nil {
			_ = l.Close()
			return
		}
		go func() {
			defer func() { <-slots }()
			l.classify(conn)
		}()
	}
}

func (l *dashboardListener) classify(conn net.Conn) {
	reader := bufio.NewReader(conn)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		_ = conn.Close()
		return
	}
	first, err := reader.Peek(1)
	if err != nil {
		_ = conn.Close()
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return
	}
	var classified net.Conn = bufferedDashboardConn{Conn: conn, reader: reader}
	if first[0] == 0x16 {
		classified = tls.Server(classified, l.tls)
	}
	select {
	case l.ready <- classified:
	case <-l.done:
		_ = classified.Close()
	}
}

func (l *dashboardListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *dashboardListener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.done)
		err = l.Listener.Close()
	})
	return err
}
