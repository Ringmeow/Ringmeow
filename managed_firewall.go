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
}

func selectSIPListeningAddress(device string, port int) (netip.Addr, error) {
	peer, err := localIP(device)
	if err != nil {
		return netip.Addr{}, errors.New("Enter the private IPv4 address of your SIP device or PBX.")
	}
	socket, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(peer, uint16(port))))
	if err != nil {
		return netip.Addr{}, errors.New("This PC has no usable network route to the SIP device address.")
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
	return &sipDevices{Bind: bind.String(), Default: peer.String(), Additional: strings.Join(canonical, ", ")}
}

func (v *sipDevices) bindAddress(current netip.Addr) (netip.Addr, error) {
	if v.Bind == "" {
		return current, nil
	}
	bind, err := localIP(v.Bind)
	if err != nil {
		return netip.Addr{}, errors.New("Enter a local private IPv4 or loopback listening address.")
	}
	if _, err := dashboardSubnet(bind); err != nil {
		return netip.Addr{}, errors.New("Choose an IPv4 address assigned to this PC.")
	}
	return bind, nil
}

func (v *sipDevices) resolve(bind netip.Addr) (netip.Addr, []netip.Addr, error) {
	peer, err := localIP(v.Default)
	if err != nil || peer.IsLoopback() != bind.IsLoopback() || peer == bind && !bind.IsLoopback() {
		return netip.Addr{}, nil, errors.New("Choose a SIP device address compatible with the server's listening address.")
	}
	extra, err := parseApprovedPeers(v.Additional, peer, bind)
	return peer, extra, err
}

func (p *adminPasswords) saveSIPDevices(ctx context.Context, connection dashboardConnection, devices sipDevices, password string) error {
	bind, err := devices.bindAddress(connection.address)
	if err != nil {
		return err
	}
	peer, extra, err := devices.resolve(bind)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.values.matchesAdmin(password) {
		return errors.New("The current admin password is incorrect.")
	}
	if p.values.SIPDevices != connection.savedDevices || p.values.SIPTransport != connection.savedSIPTransport || p.values.Ports != (servicePorts{}) && p.values.Ports != connection.ports {
		return errors.New("A network settings change is already waiting for restart.")
	}
	approved := registrar{peer: peer, approvedPeers: extra}
	for _, route := range p.values.AccountSIP {
		if route.PendingPair || route.PeerIP == "" {
			continue
		}
		addr, _ := netip.ParseAddr(route.PeerIP)
		if !approved.permitsPeer(addr) {
			return errors.New("Reassign accounts that use a device before removing its address.")
		}
	}
	if bind != connection.address {
		if err := connection.checkPorts(connection.ports, bind); err != nil {
			return err
		}
	}
	if err := connection.syncDeviceFirewall(ctx, connection.sipProtocol, connection.ports.SIP, true, bind, peer, extra); err != nil {
		return err
	}
	next := p.values
	next.SIPDevices = snapshotSIPDevices(bind, peer, extra)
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
	_, err = dashboardSubnet(addr)
	return err != nil
}
