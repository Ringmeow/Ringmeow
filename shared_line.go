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
	defer p.mu.Unlock()
	shared.mu.Lock()
	defer shared.mu.Unlock()
	next := p.values
	if next.SharedSIPDisabled == !enabled {
		return nil
	}
	next.SharedSIPDisabled = !enabled
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the shared SIP line setting.")
	}
	p.values = next
	shared.disabled = !enabled
	shared.address = netip.AddrPort{}
	shared.bindingExpiry = time.Time{}
	shared.nonces = nil
	return nil
}
