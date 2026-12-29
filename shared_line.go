package main

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

func (p *adminPasswords) setSharedLineEnabled(ctx context.Context, shared *registrar, enabled bool) error {
	if shared == nil {
		return errors.New("Shared SIP line is unavailable.")
	}
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	if next.SharedSIPDisabled == !enabled {
		return nil
	}
	next.SharedSIPDisabled = !enabled
	next.giveExtensions()
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the shared SIP line setting.")
	}
	p.values = next
	// Only now: a ringing call reads the line's phone under this lock, and
	// must not wait for the save.
	shared.mu.Lock()
	defer shared.mu.Unlock()
	shared.disabled = !enabled
	shared.address = netip.AddrPort{}
	shared.bindingExpiry = time.Time{}
	shared.nonces = nil
	return nil
}
