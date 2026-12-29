package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"syscall"
)

var errWebPortBusy = errors.New("The web port is unavailable.")
var errSIPPortBusy = errors.New("The SIP port is unavailable.")

type servicePorts struct {
	Web int
	SIP int
}

// The sound of calls uses two ports for each phone that rings or talks. More
// phones need more ports, which the Debian package's firewall helper opens;
// elsewhere, and if one of them is in use here already, it stays at eight.
const (
	soundFirst    = 17000
	soundLast     = 17015
	soundLastMore = 17127
)

// soundRoom shares them out, so that none takes what another needs: phones that
// ring or talk for WhatsApp, and calls between phones. One is left for a phone
// that listens to voicemail.
type soundRoom struct{ whatsapp, between int }

// soundShare is a part of them. Each user takes one before its ports are opened
// and gives it back after they are closed. nil is without a limit.
type soundShare chan struct{}

func (s soundShare) take(ctx context.Context) bool {
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s soundShare) takeNow() bool {
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s soundShare) give() {
	if s != nil {
		<-s
	}
}

func soundPorts(more string, ports servicePorts) (last int, room soundRoom) {
	taken := func(port int) bool { return port > soundLast && port <= soundLastMore }
	if more != "1" || taken(ports.Web) || taken(ports.SIP) {
		return soundLast, soundRoom{whatsapp: 4, between: 3}
	}
	return soundLastMore, soundRoom{whatsapp: maxPhones + 10, between: maxPhones + 13}
}

func validHighPort(port int) bool {
	return port >= 1024 && port <= 65535 && (port < 17000 || port > 17015)
}

func (p servicePorts) validate() error {
	if p.Web != 80 && p.Web != 443 && !validHighPort(p.Web) {
		return errors.New("Choose Dashboard port 80, 443, or a port from 1024 to 65535 outside the audio range 17000–17015.")
	}
	if !validHighPort(p.SIP) {
		return errors.New("Choose a SIP port from 1024 to 65535 outside the audio range 17000–17015.")
	}
	if p.Web == p.SIP {
		return errors.New("Web and SIP must use different ports.")
	}
	return nil
}

func (p servicePorts) checkAvailable(current servicePorts, address netip.Addr, sipProtocol string) error {
	return p.checkAvailableAt(current, address, address, sipProtocol)
}

func (p servicePorts) checkAvailableAt(current servicePorts, webAddress, sipAddress netip.Addr, sipProtocol string) error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.Web != current.Web && p.Web == current.SIP {
		return errWebPortBusy
	}
	if p.SIP != current.SIP && p.SIP == current.Web {
		return errSIPPortBusy
	}
	if p.Web != current.Web {
		listener, err := net.Listen("tcp4", net.JoinHostPort(webAddress.String(), strconv.Itoa(p.Web)))
		if err != nil {
			return errWebPortBusy
		}
		defer listener.Close()
	}
	if p.SIP != current.SIP {
		target := net.JoinHostPort(sipAddress.String(), strconv.Itoa(p.SIP))
		listener, err := listenSIPPort(target, sipProtocol)
		if err != nil {
			return errSIPPortBusy
		}
		defer listener.Close()
	}
	return nil
}

func listenSIPPort(address, protocol string) (io.Closer, error) {
	if protocol == "udp" {
		return net.ListenPacket("udp4", address)
	}
	return net.Listen("tcp4", address)
}

func (p servicePorts) chooseLocalSIPPort(bind netip.Addr, protocol string) (servicePorts, error) {
	listener, err := listenSIPPort(net.JoinHostPort(bind.String(), strconv.Itoa(p.SIP)), protocol)
	if err == nil {
		listener.Close()
		return p, nil
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		return p, err
	}
	for port := 15061; port <= 15100; port++ {
		candidate := servicePorts{Web: p.Web, SIP: port}
		if err := candidate.checkAvailable(servicePorts{Web: p.Web}, bind, protocol); err == nil {
			return candidate, nil
		}
	}
	return p, errors.New("SIP port 5060 is in use and no alternate SIP port between 15061 and 15100 is available")
}

func (p *adminPasswords) saveInitialPorts(ctx context.Context, ports servicePorts) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	next.Ports = ports
	if err := p.persist(ctx, next); err != nil {
		return errors.New("could not save the alternate SIP port")
	}
	p.values = next
	return nil
}

func (p *adminPasswords) savePorts(ctx context.Context, connection dashboardConnection, requested servicePorts, protocol, password string, httpDisabled ...bool) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	if !next.matchesAdmin(password) {
		return errors.New("The current admin password is incorrect.")
	}
	if (next.Ports != (servicePorts{}) && next.Ports != connection.ports) || next.SIPTransport != connection.savedSIPTransport || next.SIPDevices != p.runningDevices(connection) || next.HTTPDisabled != connection.savedHTTPDisabled {
		return errors.New("A network settings change is already waiting for restart.")
	}
	next.Ports = requested
	if len(httpDisabled) != 0 {
		next.HTTPDisabled = httpDisabled[0]
	}
	if protocol != connection.sipProtocol {
		next.SIPTransport = protocol
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the port settings.")
	}
	p.values = next
	return nil
}

func dashboardSubnet(bind netip.Addr) (netip.Prefix, error) {
	if bind.IsLoopback() {
		return netip.MustParsePrefix("127.0.0.0/8"), nil
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return netip.Prefix{}, err
	}
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err == nil && prefix.Addr() == bind {
			return prefix.Masked(), nil
		}
	}
	return netip.Prefix{}, errors.New("could not determine the dashboard LAN subnet")
}

// port16 turns a port number into the 16-bit form addresses use. Ports are
// checked when saved, so a number outside 1–65535 never reaches it; if one
// did, it gives 0 instead of wrapping round to another port.
func port16(port int) uint16 {
	if port < 1 || port > 65535 {
		return 0
	}
	return uint16(port)
}
