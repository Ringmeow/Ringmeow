package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/netip"
	"strings"
	"time"
)

// errPhoneNotListed is shown when a Remove form names a phone that is not
// in the list any more, for example after another tab removed it.
var errPhoneNotListed = errors.New("Reload the Dashboard and choose a phone from the list.")

// forget clears the phone this line learned at registration, so it stops
// ringing and leaves the phone list until it logs in again. It reports
// whether addr was this line's phone.
func (r *registrar) forget(addr netip.Addr) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !addr.IsValid() || r.peer != addr {
		return false
	}
	r.peer, r.address, r.bindingExpiry = netip.Addr{}, netip.AddrPort{}, time.Time{}
	delete(r.nonces, addr)
	return true
}

// forgetHomePhone removes a phone from the list in home-network mode. Phones
// are not saved in this mode: each line only remembers the phone that last
// logged in with it, so forgetting needs no restart. A phone that still has
// the SIP account set up comes back the next time it logs in.
func (p *adminPasswords) forgetHomePhone(ctx context.Context, shared *registrar, addr netip.Addr) bool {
	p.mu.RLock()
	lines := make([]*registrar, 0, len(p.routes)+1)
	lines = append(lines, shared)
	for _, route := range p.routes {
		if route != nil && route != shared {
			lines = append(lines, route)
		}
	}
	p.mu.RUnlock()
	found := false
	for _, line := range lines {
		found = line.forget(addr) || found
	}
	if found {
		p.clearSIPDeviceName(ctx, addr.String())
	}
	return found
}

// devicesWithout returns the saved SIP devices without addr, for strict
// mode ("Only these IP addresses"). Removing the main phone makes the next
// phone in the list the main phone; the only phone cannot be removed.
func devicesWithout(shared *registrar, bind netip.Addr, addr netip.Addr) (sipDevices, error) {
	primary, extra := shared.devices()
	rest := make([]string, 0, len(extra))
	for _, a := range extra {
		if a != addr {
			rest = append(rest, a.String())
		}
	}
	devices := sipDevices{Bind: bind.String(), Default: primary.String()}
	switch {
	case addr == primary && len(rest) == 0:
		return sipDevices{}, errors.New("This is the only phone Ringmeow accepts. To replace it, enter a different IP address under Set up a SIP device, or choose Any phone on my home network.")
	case addr == primary:
		devices.Default, rest = rest[0], rest[1:]
	case len(rest) == len(extra):
		return sipDevices{}, errPhoneNotListed
	}
	devices.Additional = strings.Join(rest, ", ")
	return devices, nil
}

// clearSIPDeviceName deletes the Dashboard name of a removed phone.
func (p *adminPasswords) clearSIPDeviceName(ctx context.Context, device string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.values.SIPDeviceNames[device]; !ok {
		return
	}
	next := p.values
	next.SIPDeviceNames = maps.Clone(next.SIPDeviceNames)
	delete(next.SIPDeviceNames, device)
	if err := p.persist(ctx, next); err != nil {
		log.Print("Could not delete the name of a removed SIP phone")
		return
	}
	p.values = next
}
