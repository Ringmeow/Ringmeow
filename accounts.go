package main

import (
	"context"
	"slices"
	"sync"

	"github.com/polymorfa/hypermeow/types"
)

type whatsappAccounts struct {
	mu      sync.RWMutex
	entries []*pairing
	create  func() *pairing
	// ringAlert rings an account's SIP phones for a disconnect alert. It is
	// set at start-up and nil in tests that do not need it.
	ringAlert func(context.Context, *pairing) error
	// ringReady says, without ringing, why an account's phones could not be
	// rung now: Do Not Disturb (errAlertSilenced), no SIP line or no
	// registered phone. nil means ringAlert would ring.
	ringReady func(*pairing) error
	// changed, if set, runs after an account is added, replaced or removed,
	// without a.mu held. It publishes the line names (lineTitles.refresh).
	changed func()
	// lineRoute returns the SIP line an account's calls ring, or why it
	// cannot ring now; ringLine rings that line for the Dashboard's phone
	// test. Both are set at start-up.
	lineRoute func(*pairing) (*registrar, error)
	testLines func() []*registrar // every other phone that may ring for the test; may be nil
	ringLine  func(context.Context, *registrar) error
}

func (a *whatsappAccounts) notifyChanged() {
	if a.changed != nil {
		a.changed()
	}
}

func (a *whatsappAccounts) list() []*pairing {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]*pairing(nil), a.entries...)
}

func (a *whatsappAccounts) find(id string) *pairing {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, account := range a.entries {
		if account.id == id {
			return account
		}
	}
	return nil
}

func (a *whatsappAccounts) add() *pairing {
	defer a.notifyChanged()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, account := range a.entries {
		if account.begin() {
			return account
		}
		account.mu.Lock()
		pairingInProgress := account.active && !account.paired && !account.revoked
		account.mu.Unlock()
		if pairingInProgress {
			return account
		}
	}
	account := a.create()
	a.entries = append(a.entries, account)
	account.begin()
	return account
}

func (a *whatsappAccounts) replace(previous *pairing) *pairing {
	defer a.notifyChanged()
	a.mu.Lock()
	defer a.mu.Unlock()
	slot := slices.Index(a.entries, previous)
	if slot < 0 {
		return nil
	}
	previous.client.Disconnect()
	fresh := a.create()
	previous.mu.Lock()
	if previous.unlinked != "" {
		// The phone removed this link: keep warning on the fresh account
		// until it is paired again, cancelled or removed.
		fresh.unlinked, fresh.unlinkedID, fresh.unlinkedDevice, fresh.unlinkedAt = previous.unlinked, previous.unlinkedID, previous.unlinkedDevice, previous.unlinkedAt
		fresh.unlinkedSince, fresh.offlineSince = previous.unlinkedSince, previous.unlinkedSince
	}
	previous.mu.Unlock()
	a.entries[slot] = fresh
	return fresh
}

func (a *whatsappAccounts) remove(previous *pairing) {
	defer a.notifyChanged()
	a.mu.Lock()
	defer a.mu.Unlock()
	if slot := slices.Index(a.entries, previous); slot >= 0 {
		a.entries = slices.Delete(a.entries, slot, slot+1)
	}
}

// linkedElsewhere reports whether another slot whose link WhatsApp has not
// ended holds account's number: a slot kept after its link ended (the old
// device could not be deleted) must not switch that pairing's login off.
func (a *whatsappAccounts) linkedElsewhere(account *pairing) bool {
	account.mu.Lock()
	key := account.identity
	account.mu.Unlock()
	if key == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, other := range a.entries {
		if other == account {
			continue
		}
		other.mu.Lock()
		held := !other.revoked && other.identity == key
		other.mu.Unlock()
		if held {
			return true
		}
	}
	return false
}

const duplicateWhatsAppAccount = "This WhatsApp number is already linked to this installation."

func (a *whatsappAccounts) reserveWhatsAppIdentity(candidate *pairing, jid types.JID) bool {
	identity := jid.ToNonAD()
	if identity.IsEmpty() {
		return false
	}
	key := identity.String()
	a.mu.Lock()
	defer a.mu.Unlock()

	listed, duplicate := false, false
	for _, account := range a.entries {
		if account == candidate {
			listed = true
			continue
		}
		account.mu.Lock()
		duplicate = duplicate || (!account.revoked && (account.identity == key || account.pendingIdentity == key))
		account.mu.Unlock()
	}
	if !listed {
		return false
	}
	candidate.mu.Lock()
	defer candidate.mu.Unlock()
	if !candidate.active || candidate.cancelled || candidate.revoked {
		return false
	}
	if duplicate {
		candidate.duplicatePair = true
		candidate.status = duplicateWhatsAppAccount
		candidate.qr = nil
		return false
	}
	candidate.pendingIdentity = key
	return true
}
