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
	PendingPair bool `json:",omitempty"`
	// ParkedAt is set when WhatsApp ended this number's link (the phone
	// removed it, or the link expired). The login stays switched off until the
	// same number is paired again, and is dropped after parkedSIPKeep.
	ParkedAt    time.Time `json:",omitzero"`
	PeerIP      string    `json:",omitempty"`
	User        string
	SHA256      string
	MD5         string
	Fingerprint [32]byte
	Realm       string `json:",omitempty"` // realm of SHA256 and MD5
}

// How long a parked login waits for its number to be paired again.
const parkedSIPKeep = 30 * 24 * time.Hour

func (v accountSIP) parked() bool { return v.PendingPair && !v.ParkedAt.IsZero() }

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
	if saved, ok := p.values.AccountSIP[account]; ok {
		// The number has its own login, switched off for now (waiting to
		// pair, or turning it back on failed). Its calls must not ring the
		// shared line's phones: a switched-off registrar has no phone.
		return &registrar{user: saved.User, disabled: true}, ""
	}
	return shared, ""
}

func (p *adminPasswords) register(shared *registrar, req *sip.Request, tx sip.ServerTransaction) {
	route := shared
	p.mu.RLock()
	if to := req.To(); to != nil {
		for account, saved := range p.values.AccountSIP {
			if !saved.PendingPair && to.Address.User == saved.User {
				// A login whose line is switched off has no route; the shared
				// line then refuses the REGISTER (its username differs).
				if own := p.routes[account]; own != nil {
					route = own
				}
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
		if next.AccountSIP[account].PendingPair || p.unlinked[account] {
			// The link ended (or was never confirmed here) after the page
			// checked it: the login stays off until this number pairs again.
			return errors.New("Pair this WhatsApp account before changing its SIP settings.")
		}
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
				if entry.parked() {
					// The admin's new choice wins over a login parked for a
					// number that is no longer linked; it has no route.
					delete(next.AccountSIP, key)
					continue
				}
				return errors.New("Choose a username and password distinct from the other SIP accounts.")
			}
		}
		if !keepPassword {
			var credentials passwordValues
			credentials.setSIP(username, password)
			entry = accountSIP{User: username, SHA256: credentials.SIP256, MD5: credentials.SIPMD5, Fingerprint: fingerprint, Realm: credentials.SIPRealm}
		}
		entry.PendingPair, entry.ParkedAt = false, time.Time{}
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
	return p.forgetAccountSIP(ctx, account, "", time.Time{})
}

// forgetAccountSIP removes the login of a linked account and, when the admin
// removes the slot of a number WhatsApp unlinked, that number's parked login.
// A login that is no longer parked (the number was paired again elsewhere)
// is kept.
func (p *adminPasswords) forgetAccountSIP(ctx context.Context, account, unlinked string, parkedAt time.Time) error {
	if account == "" && unlinked == "" {
		return nil
	}
	if account != "" {
		p.mu.Lock()
		p.markUnlinked(account)
		p.mu.Unlock()
	}
	return p.pruneAccountSIP(ctx, func(identity string) bool {
		if identity == "" {
			return false
		}
		if identity == account {
			return true
		}
		// Only the login parked when this slot's link ended: not one parked
		// again later after the number was paired in another slot. If that
		// parking could not be saved, the login it switched off is deleted,
		// unless the number has paired since.
		if identity != unlinked || parkedAt.IsZero() {
			return false
		}
		saved := p.values.AccountSIP[identity]
		if saved.parked() {
			return saved.ParkedAt.Equal(parkedAt)
		}
		return !saved.PendingPair && p.unsavedPark[identity].Equal(parkedAt)
	})
}

// Remove stale routes from installations upgraded from older releases, and
// parked logins whose number was not paired again in time.
func (p *adminPasswords) pruneOrphanSIP(ctx context.Context, linked map[string]bool, now time.Time) error {
	return p.pruneAccountSIP(ctx, func(identity string) bool {
		saved := p.values.AccountSIP[identity]
		if saved.parked() {
			// The 30-day limit holds even if WhatsApp's revoked device is
			// still saved here.
			return now.Sub(saved.ParkedAt) > parkedSIPKeep
		}
		if linked[identity] {
			return false
		}
		return !saved.PendingPair
	})
}

// parkAccountSIP switches off the login of a number whose WhatsApp link was
// ended by WhatsApp or the phone, keeping it for when the same number is
// paired again. Its route stops working at once.
// It returns the parked time of the stored login (an earlier one if it was
// already parked), or zero if the number has no own login.
func (p *adminPasswords) parkAccountSIP(ctx context.Context, account string, now time.Time) (time.Time, error) {
	if account == "" {
		return time.Time{}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if paired, ok := p.pairedAt[account]; ok && paired.After(now) {
		// The number paired again after this link ended (in another slot,
		// before this one finished its clean-up): that pairing's login stays.
		return time.Time{}, nil
	}
	if p.values.AccountSIP[account].parked() && p.values.AccountSIP[account].ParkedAt.After(now) || p.unsavedPark[account].After(now) {
		// A later link of the number has ended and parked it (or tried to):
		// that parking belongs to the later link's slot, so this older slot
		// neither takes it over nor parks again. An earlier parking (a slot
		// rebuilt after a restart) is still adopted below.
		return time.Time{}, nil
	}
	p.markUnlinked(account)
	saved, ok := p.values.AccountSIP[account]
	if !ok || saved.PendingPair {
		return saved.ParkedAt, nil
	}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	saved.PendingPair, saved.ParkedAt = true, now
	next.AccountSIP[account] = saved
	if err := p.persist(ctx, next); err != nil {
		// Switch the line off now all the same; the saved state is left as
		// it was, so the next attempt saves the parking.
		p.disableRoute(account)
		if p.unsavedPark == nil {
			p.unsavedPark = make(map[string]time.Time)
		}
		p.unsavedPark[account] = now
		return time.Time{}, errors.New("Could not switch off the old SIP credentials. Try again.")
	}
	p.disableRoute(account)
	delete(p.unsavedPark, account)
	p.values = next
	return now, nil
}

// markUnlinked records that account's link ended; p.mu must be held.
func (p *adminPasswords) markUnlinked(account string) {
	if p.unlinked == nil {
		p.unlinked = make(map[string]bool)
	}
	p.unlinked[account] = true
	delete(p.pairedAt, account)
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
			p.disableRoute(identity)
			delete(p.unsavedPark, identity)
		}
	}
	p.values = next
	return nil
}

// disableRoute stops a dedicated line at once; p.mu must be held.
func (p *adminPasswords) disableRoute(identity string) {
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

// Restore credentials only after a successful pair for this exact identity.
func (p *adminPasswords) activatePairedSIP(ctx context.Context, identity string, shared *registrar, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.unlinked, identity)
	if p.pairedAt == nil {
		p.pairedAt = make(map[string]time.Time)
	}
	p.pairedAt[identity] = now
	return p.activateLocked(ctx, identity, shared, now)
}

// keepActivating retries turning on identity's login after a pairing or
// connection whose save failed, until it works, the link ends again
// (resumeLinkedSIP then does nothing) or ctx ends. One retry runs per number.
func (p *adminPasswords) keepActivating(ctx context.Context, identity string, shared *registrar, every time.Duration) {
	p.mu.Lock()
	if p.activating[identity] {
		p.mu.Unlock()
		return
	}
	if p.activating == nil {
		p.activating = make(map[string]bool)
	}
	p.activating[identity] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.activating, identity)
		p.mu.Unlock()
	}()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if p.resumeLinkedSIP(ctx, identity, shared, time.Now()) == nil {
				return
			}
		}
	}
}

// resumeLinkedSIP is activatePairedSIP for WhatsApp accepting an existing
// link. It does nothing if the link ended (or was unpaired) since the last
// pairing here: a connection reported just before WhatsApp's logout must not
// undo the parking that logout made. Checked under p.mu, the same lock the
// parking takes, so the two cannot interleave.
func (p *adminPasswords) resumeLinkedSIP(ctx context.Context, identity string, shared *registrar, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unlinked[identity] {
		return nil
	}
	if paired, ok := p.pairedAt[identity]; ok {
		// A retry after a pairing in this run: the 30 days are counted to
		// that pairing, not to this attempt.
		now = paired
	}
	return p.activateLocked(ctx, identity, shared, now)
}

// activateLocked turns on identity's waiting login; p.mu must be held.
func (p *adminPasswords) activateLocked(ctx context.Context, identity string, shared *registrar, now time.Time) error {
	saved, ok := p.values.AccountSIP[identity]
	if !saved.PendingPair {
		if ok && p.routes[identity] == nil {
			// Its line was switched off by a parking that could not be saved.
			p.routes[identity] = saved.registrar(shared)
		}
		delete(p.unsavedPark, identity)
		return nil
	}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	if saved.parked() && now.Sub(saved.ParkedAt) > parkedSIPKeep {
		// Parked too long: the limit applies even without a restart, so drop
		// the login rather than bring it back.
		delete(next.AccountSIP, identity)
		if err := p.persist(ctx, next); err != nil {
			return err
		}
		p.disableRoute(identity)
		p.values = next
		return nil
	}
	saved.PendingPair, saved.ParkedAt = false, time.Time{}
	next.AccountSIP[identity] = saved
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	p.routes[identity] = saved.registrar(shared)
	return nil
}
