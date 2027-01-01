package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
)

type sipDevices struct {
	Bind       string
	Default    string
	Additional string
	// Home accepts any phone on the home network that logs in with a SIP
	// username and password, so phones whose address changes keep working.
	// Default is then optional and Additional is unused.
	Home bool `json:",omitempty"`
}

func selectSIPListeningAddress(device string, port int) (netip.Addr, error) {
	peer, err := localIP(device)
	if err != nil {
		return netip.Addr{}, errors.New("Enter the private IPv4 address of your SIP device or PBX.")
	}
	socket, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(peer, port16(port))))
	if err != nil {
		return netip.Addr{}, errors.New("This PC has no usable network route to the SIP device IP address.")
	}
	defer socket.Close()
	bind := socket.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	if !bind.Is4() || bind.IsLoopback() != peer.IsLoopback() || (!bind.IsPrivate() && !bind.IsLoopback()) {
		return netip.Addr{}, errors.New("This PC has no private IPv4 address for the SIP device route.")
	}
	if bind == peer && !bind.IsLoopback() {
		return netip.Addr{}, errors.New("Enter the IP address of the SIP device or PBX.")
	}
	return bind, nil
}

func snapshotSIPDevices(bind, peer netip.Addr, extra []netip.Addr) *sipDevices {
	canonical := make([]string, len(extra))
	for i, addr := range extra {
		canonical[i] = addr.String()
	}
	devices := &sipDevices{Bind: bind.String(), Additional: strings.Join(canonical, ", ")}
	if peer.IsValid() {
		devices.Default = peer.String()
	}
	return devices
}

func (v *sipDevices) bindAddress(current netip.Addr) (netip.Addr, error) {
	if v.Bind == "" {
		return current, nil
	}
	bind, err := localIP(v.Bind)
	if err != nil {
		return netip.Addr{}, errors.New("Enter a local private IPv4 or loopback listening IP address.")
	}
	if _, err := sipSubnet(bind); err != nil {
		return netip.Addr{}, errors.New("Choose an IPv4 address assigned to this PC.")
	}
	return bind, nil
}

func (v *sipDevices) resolve(bind netip.Addr) (netip.Addr, []netip.Addr, error) {
	if v.Home {
		if _, err := v.homeNetwork(bind); err != nil {
			return netip.Addr{}, nil, err
		}
		if v.Default == "" {
			return netip.Addr{}, nil, nil
		}
		peer, err := localIP(v.Default)
		if err != nil || peer.IsLoopback() || peer == bind {
			return netip.Addr{}, nil, errors.New("Choose a SIP device IP address compatible with the server's listening IP address.")
		}
		return peer, nil, nil
	}
	peer, err := localIP(v.Default)
	if err != nil || peer.IsLoopback() != bind.IsLoopback() || peer == bind && !bind.IsLoopback() {
		return netip.Addr{}, nil, errors.New("Choose a SIP device IP address compatible with the server's listening IP address.")
	}
	extra, err := parseApprovedPeers(v.Additional, peer, bind)
	return peer, extra, err
}

// homeNetwork is the network whose phones may log in in home-network mode:
// the network of this PC's SIP address.
func (v *sipDevices) homeNetwork(bind netip.Addr) (netip.Prefix, error) {
	if v == nil || !v.Home {
		return netip.Prefix{}, nil
	}
	if bind.IsLoopback() {
		return netip.Prefix{}, errors.New("Choose an IP address for SIP before allowing phones on your home network.")
	}
	network, err := sipSubnet(bind)
	if err != nil {
		return netip.Prefix{}, errors.New("Could not find this PC's home network.")
	}
	return homeSIPNetwork(network, bind)
}

// sipSubnet finds the network of bind; tests replace it.
var sipSubnet = dashboardSubnet

func (p *adminPasswords) saveSIPDevices(ctx context.Context, connection dashboardConnection, devices sipDevices, password string) error {
	bind, err := devices.bindAddress(connection.address)
	if err != nil {
		return err
	}
	peer, extra, err := devices.resolve(bind)
	if err != nil {
		return err
	}
	network, err := devices.homeNetwork(bind)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.unlock()
	if !p.values.matchesAdmin(password) {
		return errors.New("The current admin password is incorrect.")
	}
	if p.values.SIPDevices != p.runningDevices(connection) || p.values.SIPTransport != connection.savedSIPTransport || p.values.Ports != (servicePorts{}) && p.values.Ports != connection.ports {
		return errors.New("A network settings change is already waiting for restart.")
	}
	approved := registrar{peer: peer, approvedPeers: extra}
	for _, route := range p.values.AccountSIP {
		if devices.Home || route.PendingPair || route.Phone || route.PeerIP == "" {
			continue
		}
		addr, _ := netip.ParseAddr(route.PeerIP)
		if !approved.permitsPeer(addr) {
			return errors.New("Reassign accounts that use a device before removing its IP address.")
		}
	}
	if bind != connection.address {
		if err := connection.checkPorts(connection.ports, bind); err != nil {
			return err
		}
	}
	if err := connection.syncDeviceFirewall(ctx, connection.sipProtocol, connection.ports.SIP, true, bind, peer, extra, network); err != nil {
		return err
	}
	next := p.values
	next.SIPDevices = snapshotSIPDevices(bind, peer, extra)
	if devices.Home {
		next.SIPDevices = &sipDevices{Bind: bind.String(), Default: devices.Default, Home: true}
		if peer.IsValid() {
			next.SIPDevices.Default = peer.String()
		}
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save SIP devices.")
	}
	p.values = next
	return nil
}

func missingLocalBind(value string) bool {
	addr, err := localIP(value)
	if err != nil || !addr.IsPrivate() {
		return false
	}
	// sipSubnet is dashboardSubnet in production; the indirection lets startup
	// tests simulate the address being absent or present on an interface.
	_, err = sipSubnet(addr)
	return err != nil
}
