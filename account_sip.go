package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"net/netip"
	"time"

	"github.com/emiago/sipgo/sip"
)

type accountSIP struct {
	PendingPair bool   `json:",omitempty"`
	PeerIP      string `json:",omitempty"`
	User        string
	SHA256      string
	MD5         string
	Fingerprint [32]byte
	Realm       string `json:",omitempty"` // realm of SHA256 and MD5
}

func (v accountSIP) valid() bool {
	sha, shaErr := hex.DecodeString(v.SHA256)
	md, mdErr := hex.DecodeString(v.MD5)
	if v.PeerIP != "" {
		peer, err := localIP(v.PeerIP)
		if err != nil || peer.IsLoopback() {
			return false
		}
	}
	return digits.MatchString(v.User) && shaErr == nil && len(sha) == 32 &&
		mdErr == nil && len(md) == 16 && v.Fingerprint != ([32]byte{})
}

func (v accountSIP) registrar(shared *registrar) *registrar {
	peer := shared.device()
	// In home-network mode the line learns its phone's address at login.
	if home, _ := shared.access.homeNetwork(); v.PeerIP != "" && !home.IsValid() {
		peer, _ = netip.ParseAddr(v.PeerIP)
		if !shared.permitsPeer(peer) {
			peer = netip.Addr{}
		}
	}
	return &registrar{peer: peer, access: shared.access, protocol: shared.protocol, user: v.User, sip256: v.SHA256, sipMD5: v.MD5}
}

func (p *adminPasswords) initializeRoutes(shared *registrar) {
	p.routes = make(map[string]*registrar, len(p.values.AccountSIP))
	for account, saved := range p.values.AccountSIP {
		if !saved.PendingPair {
			p.routes[account] = saved.registrar(shared)
		}
	}
}

func (p *adminPasswords) accountRoute(account string, shared *registrar) (*registrar, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if route := p.routes[account]; route != nil {
		return route, p.values.AccountSIP[account].User
	}
	return shared, ""
}

func (p *adminPasswords) register(shared *registrar, req *sip.Request, tx sip.ServerTransaction) {
	route := shared
	p.mu.RLock()
	if to := req.To(); to != nil {
		for account, saved := range p.values.AccountSIP {
			if !saved.PendingPair && to.Address.User == saved.User {
				route = p.routes[account]
				break
			}
		}
	}
	p.mu.RUnlock()
	route.register(req, tx)
}

func (p *adminPasswords) changeAccountSIP(ctx context.Context, shared *registrar, account, admin, username, password, confirmation, peerIP string, useShared bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	if account == "" {
		return errors.New("Pair this WhatsApp account before changing its SIP settings.")
	}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	if next.AccountSIP == nil {
		next.AccountSIP = make(map[string]accountSIP)
	}
	if useShared {
		delete(next.AccountSIP, account)
	} else {
		if !digits.MatchString(username) {
			return errors.New("Enter a SIP username containing 1 to 20 digits.")
		}
		if peerIP != "" {
			peer, err := localIP(peerIP)
			if err != nil || !shared.permitsPeer(peer) {
				return errors.New("Choose an approved device in the SIP settings.")
			}
			peerIP = peer.String()
			if peer == shared.device() {
				peerIP = ""
			}
		}
		if password != confirmation {
			return errors.New("The SIP passwords do not match.")
		}
		entry := next.AccountSIP[account]
		keepPassword := password == "" && entry.User == username
		fingerprint := entry.Fingerprint
		if !keepPassword {
			if !validNewPassword(password) {
				return errors.New("Use a SIP password of 24 to 128 characters without leading or trailing spaces.")
			}
			fingerprint = sha256.Sum256([]byte(password))
		}
		if username == next.SIPUser {
			return errors.New("This username is already used by the shared SIP line.")
		}
		if password == admin || fingerprint == next.SIPFingerprint {
			return errors.New("Choose a password distinct from the admin and shared SIP passwords.")
		}
		for key, entry := range next.AccountSIP {
			if key != account && (username == entry.User || fingerprint == entry.Fingerprint) {
				return errors.New("Choose a username and password distinct from the other SIP accounts.")
			}
		}
		if !keepPassword {
			var credentials passwordValues
			credentials.setSIP(username, password)
			entry = accountSIP{User: username, SHA256: credentials.SIP256, MD5: credentials.SIPMD5, Fingerprint: fingerprint, Realm: credentials.SIPRealm}
		}
		entry.PendingPair = false
		entry.PeerIP = peerIP
		next.AccountSIP[account] = entry
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the SIP credentials.")
	}
	if useShared {
		delete(p.routes, account)
	} else {
		p.routes[account] = next.AccountSIP[account].registrar(shared)
	}
	p.values = next
	return nil
}

// A removed WhatsApp session must not retain a dedicated SIP login or pin an
// approved phone address. Other account settings are retained for re-pairing.
func (p *adminPasswords) removeAccountSIP(ctx context.Context, account string) error {
	if account == "" {
		return nil
	}
	return p.pruneAccountSIP(ctx, func(identity string) bool { return identity == account })
}

// Remove stale routes from installations upgraded from older releases.
func (p *adminPasswords) pruneOrphanSIP(ctx context.Context, linked map[string]bool) error {
	return p.pruneAccountSIP(ctx, func(identity string) bool { return !linked[identity] && !p.values.AccountSIP[identity].PendingPair })
}

func (p *adminPasswords) pruneAccountSIP(ctx context.Context, remove func(string) bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	changed := false
	for identity := range next.AccountSIP {
		if remove(identity) {
			delete(next.AccountSIP, identity)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not remove the old SIP credentials. Try again.")
	}
	for identity := range p.values.AccountSIP {
		if _, exists := next.AccountSIP[identity]; !exists {
			if route := p.routes[identity]; route != nil {
				route.mu.Lock()
				route.disabled = true
				route.address = netip.AddrPort{}
				route.bindingExpiry = time.Time{}
				route.nonces = nil
				route.mu.Unlock()
			}
			delete(p.routes, identity)
		}
	}
	p.values = next
	return nil
}

// Restore credentials only after a successful pair for this exact identity.
func (p *adminPasswords) activatePairedSIP(ctx context.Context, identity string, shared *registrar) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	saved := p.values.AccountSIP[identity]
	if !saved.PendingPair {
		return nil
	}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	saved.PendingPair = false
	next.AccountSIP[identity] = saved
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	p.routes[identity] = saved.registrar(shared)
	return nil
}
