package main

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"strings"
)

// validSIPDeviceKey accepts only a device IP address in its canonical form,
// the same form the SIP device list uses.
func validSIPDeviceKey(device string) bool {
	addr, err := netip.ParseAddr(device)
	return err == nil && addr.IsValid() && addr.Zone() == "" && addr.String() == device
}

// setSIPDeviceName saves or clears the private Dashboard label of a
// configured SIP device. Names are display-only: they never change which
// addresses are approved or how calls are routed.
func (p *adminPasswords) setSIPDeviceName(ctx context.Context, configured []sipDeviceStatus, device, name string) error {
	device = strings.TrimSpace(device)
	known := false
	for _, row := range configured {
		known = known || row.IP == device
	}
	if !validSIPDeviceKey(device) || !known {
		return errors.New("Reload the Dashboard and choose a configured SIP device.")
	}
	name = strings.TrimSpace(name)
	if !validAccountName(name) {
		return errors.New("Enter a device name of up to 60 characters.")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.values
	next.SIPDeviceNames = maps.Clone(next.SIPDeviceNames)
	if name == "" {
		delete(next.SIPDeviceNames, device)
	} else {
		if next.SIPDeviceNames == nil {
			next.SIPDeviceNames = make(map[string]string)
		}
		next.SIPDeviceNames[device] = name
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the device name.")
	}
	p.values = next
	return nil
}
