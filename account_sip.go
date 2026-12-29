package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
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
	ParkedAt time.Time `json:",omitzero"`
	// ParkedBy names the WhatsApp linked device whose link end parked the
	// login. Only that device's slot owns the parking: removing the slot
	// deletes it, and that device logging out again (after a restart) adopts
	// it. Another device of the same number does neither.
	ParkedBy string `json:",omitempty"`
	// Revoked is set when the admin unpairs the number, or when its parked
	// login's 30 days ran out while the number is still linked here and when
	// it paired again is not known (after a restart): its password is replaced
	// by a random one nobody knows (so nothing can register or be restored),
	// and it stays switched off, never falling back to the shared line, until
	// the number's link is gone (then it is deleted) or the admin chooses this
	// number's line again.
	Revoked     bool   `json:",omitempty"`
	PeerIP      string `json:",omitempty"`
	Label       string `json:",omitempty"` // the name of a phone of its own (phones.go)
	Phone       bool   `json:",omitempty"` // belongs to no WhatsApp account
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
	if v.Phone {
		peer = netip.Addr{} // learned when it signs in, or its PeerIP
	}
	// In home-network mode the line learns its phone's address at login.
	if home, _ := shared.access.homeNetwork(); v.PeerIP != "" && !home.IsValid() {
		peer, _ = netip.ParseAddr(v.PeerIP)
		if !shared.permitsPeer(peer) {
			peer = netip.Addr{}
		}
	}
	line := &registrar{peer: peer, access: shared.access, protocol: shared.protocol, user: v.User, sip256: v.SHA256, sipMD5: v.MD5}
	if v.Phone {
		line.phoneOf = shared
	}
	return line
}

func (p *adminPasswords) initializeRoutes(shared *registrar) {
	p.routes = make(map[string]*registrar, len(p.values.AccountSIP))
	for account, saved := range p.values.AccountSIP {
		if !saved.PendingPair {
			p.routes[account] = saved.registrar(shared)
		}
	}
	p.publishCallState()
}

func (p *adminPasswords) accountRoute(account string, shared *registrar) (*registrar, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return callState{values: p.values, routes: p.routes}.accountRoute(account, shared)
}

// accountRoute is the line whose phones ring for an account, and its login.
func (c callState) accountRoute(account string, shared *registrar) (*registrar, string) {
	if route := c.routes[account]; route != nil {
		return route, c.values.AccountSIP[account].User
	}
	if saved, ok := c.values.AccountSIP[account]; ok {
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
	defer p.unlock()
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
		next.dropLogin(account)
	} else {
		if saved := next.AccountSIP[account]; (saved.PendingPair && !saved.Revoked) || p.unlinked[account] {
			// The link ended (or was never confirmed here) after the page
			// checked it: the login stays off until this number pairs again.
			// (A login revoked by an Unpair whose logout failed is still
			// linked: the admin may give the number a new line.)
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
		keepPassword := password == "" && entry.User == username && !entry.Revoked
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
		if err := next.usernameFree(username, account); err != nil {
			return err
		}
		if password == admin || fingerprint == next.SIPFingerprint {
			return errors.New("Choose a password distinct from the admin and shared SIP passwords.")
		}
		for key, entry := range next.AccountSIP {
			if key != account && (username == entry.User || fingerprint == entry.Fingerprint) {
				if entry.parked() && !p.heldLocked(key) {
					// The admin's new choice wins over a login parked for a
					// number that is no longer linked; it has no route. Not
					// a login revoked by an Unpair whose logout is not
					// confirmed: its number may still be linked, and its
					// calls must not fall back to the shared line. Not
					// once that number has paired again (turning the login
					// back on may still wait for a save).
					next.dropLogin(key)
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
		entry.PendingPair, entry.ParkedAt, entry.ParkedBy, entry.Revoked = false, time.Time{}, "", false
		entry.PeerIP = peerIP
		next.AccountSIP[account] = entry
		next.giveExtensions()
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
	// The admin's save replaces any earlier parking of this number's login
	// whose save failed: a retry must not expire the new login by it.
	delete(p.unsavedPark, account)
	p.values = next
	return nil
}

// A removed WhatsApp session must not retain a dedicated SIP login or pin an
// approved phone address. Other account settings are retained for re-pairing.
func (p *adminPasswords) removeAccountSIP(ctx context.Context, account string) error {
	return p.forgetAccountSIP(ctx, account, "", "")
}

// forgetAccountSIP removes the login of a linked account and, when the admin
// removes the slot of a number WhatsApp unlinked, the login that slot's
// device parked. A login the number's later pairing owns is kept.
func (p *adminPasswords) forgetAccountSIP(ctx context.Context, account, unlinked, device string) error {
	return p.forgetAccountSIPAs(ctx, account, unlinked, device, false)
}

// forgetAccountSIPAs is forgetAccountSIP; with loggedOut (the admin unpaired
// the slot and its device logged out) the slot's own number's login goes even
// if an earlier device of the number parked it: the number's link has just
// ended on purpose, and no other slot holds it (the caller checks).
func (p *adminPasswords) forgetAccountSIPAs(ctx context.Context, account, unlinked, device string, loggedOut bool) error {
	if account == "" && unlinked == "" {
		return nil
	}
	if account != "" {
		p.mu.Lock()
		p.markUnlinked(account)
		p.unlock()
	}
	return p.pruneAccountSIP(ctx, func(identity string) bool {
		if identity == "" {
			return false
		}
		if identity == account {
			// The slot's own number: its login, unless another linked device
			// of the number parked it (a slot rebuilt after a restart from an
			// old device, removed before WhatsApp ends its link again).
			return loggedOut || device == "" || p.parkOwnerLocked(identity) == "" || p.parkOwnerLocked(identity) == device
		}
		// Only the login this slot's device parked: not one the number's
		// later pairing owns, even if turning it on or parking it again could
		// not be saved.
		if identity != unlinked || device == "" {
			return false
		}
		if p.values.AccountSIP[identity].Revoked {
			// Switched off for good: deleted once no link holds the number.
			return !p.heldLocked(identity)
		}
		if p.heldLocked(identity) {
			// The number paired again since (its login may still wait to
			// be turned on), or is still linked by a device saved here:
			// that link's login.
			return false
		}
		return p.parkOwnerLocked(identity) == device
	})
}

// revokeAccountSIP switches off account's own login for good before the admin
// unpairs its number: its password becomes a random one nobody knows and it is
// marked Revoked (see accountSIP). A failed save stops the unpair instead of
// leaving a login the admin removed, and the number's calls never fall back to
// the shared line while WhatsApp's logout is still running or if it fails.
//
// device is the linked device of the slot being unpaired: if its link has
// ended in the meantime, or another linked device has claimed the number
// since, the login is that link's and is left alone. These checks share the
// write's lock, so a pairing or logout cannot slip between them.
func (p *adminPasswords) revokeAccountSIP(ctx context.Context, account, device string) error {
	if account == "" {
		return nil
	}
	p.mu.Lock()
	defer p.unlock()
	if _, ended := p.linkEnded[device]; ended && device != "" {
		return nil
	}
	for other := range p.claims[account] {
		if _, ended := p.linkEnded[other]; other != device && !ended {
			return nil
		}
	}
	return p.revokeLocked(ctx, account)
}

// revokeLocked is revokeAccountSIP; p.mu must be held.
func (p *adminPasswords) revokeLocked(ctx context.Context, account string) error {
	saved, ok := p.values.AccountSIP[account]
	if !ok {
		return nil
	}
	// Random digests and fingerprint: no password matches them, and no
	// password is made or hashed for them.
	var sum256, fingerprint [32]byte
	var sumMD5 [16]byte
	_, _ = rand.Read(sum256[:])
	_, _ = rand.Read(sumMD5[:])
	_, _ = rand.Read(fingerprint[:])
	revoked := accountSIP{User: saved.User, SHA256: hex.EncodeToString(sum256[:]), MD5: hex.EncodeToString(sumMD5[:]),
		Fingerprint: fingerprint, Realm: sipRealm, PendingPair: true, Revoked: true}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	next.AccountSIP[account] = revoked
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not remove the old SIP credentials. Try again.")
	}
	p.disableRoute(account)
	// A failed parking attempt no longer owns it (nor expires it); the
	// number's claim stays: it is still linked until the logout is confirmed.
	delete(p.unsavedPark, account)
	p.values = next
	return nil
}

// parkOwnerLocked names the linked device whose parking of identity's login
// is the latest (the saved one, or a later attempt whose save failed), or ""
// if it is not parked. p.mu must be held.
func (p *adminPasswords) parkOwnerLocked(identity string) string {
	if tried, ok := p.unsavedPark[identity]; ok {
		return tried.device
	}
	if saved := p.values.AccountSIP[identity]; saved.parked() {
		return saved.ParkedBy
	}
	return ""
}

// Remove stale routes from installations upgraded from older releases, and
// parked logins whose number was not paired again in time.
// A stale route that cannot be removed stops startup; an expired parked login
// that cannot be deleted does not (it has no route, a pairing never turns it
// back on, and the next start tries again).
func (p *adminPasswords) pruneOrphanSIP(ctx context.Context, linked map[string]bool, now time.Time) error {
	if err := p.pruneAccountSIP(ctx, func(identity string) bool {
		saved := p.values.AccountSIP[identity]
		return !linked[identity] && !saved.Phone && !saved.Revoked && !saved.parked() && !saved.PendingPair
	}); err != nil {
		return err
	}
	// A revoked login (switched off for good) of a number no longer linked:
	// it can never be turned on, so failing to delete it does not stop
	// startup; the next start tries again.
	if err := p.pruneAccountSIP(ctx, func(identity string) bool {
		return !linked[identity] && p.values.AccountSIP[identity].Revoked
	}); err != nil {
		log.Printf("Could not delete a switched-off SIP login of a WhatsApp number that is no longer linked (%v). It stays switched off; Ringmeow tries again at the next start.", err)
	}
	// The 30-day limit holds even if a device of the number is still saved
	// here, but then when the number paired again is not known: its login is
	// switched off for good (see Revoked) rather than deleted, so a number
	// that paired in time does not fall back to the shared line.
	p.mu.Lock()
	var held []string
	for identity, saved := range p.values.AccountSIP {
		if saved.parked() && now.Sub(saved.ParkedAt) > parkedSIPKeep && p.heldLocked(identity) {
			held = append(held, identity)
		}
	}
	p.unlock()
	for _, identity := range held {
		p.mu.Lock()
		err := p.revokeLocked(ctx, identity)
		p.unlock()
		if err != nil {
			log.Printf("Could not switch off a SIP login kept for more than 30 days (%v). It stays switched off; Ringmeow tries again at the next start.", err)
		}
	}
	if err := p.pruneAccountSIP(ctx, func(identity string) bool {
		saved := p.values.AccountSIP[identity]
		return saved.parked() && now.Sub(saved.ParkedAt) > parkedSIPKeep && !p.heldLocked(identity)
	}); err != nil {
		log.Printf("Could not delete a SIP login kept for more than 30 days for a WhatsApp number that was not paired again (%v). It stays switched off; Ringmeow tries again at the next start.", err)
	}
	return nil
}

// parkAccountSIP switches off the login of a number whose WhatsApp link (on
// linked device device) was ended by WhatsApp or the phone, keeping it for when
// the same number is paired again. Its route stops working at once.
// It returns the parked time of the stored login (an earlier one if this
// device had already parked it), or zero if there is nothing for this device
// to park.
func (p *adminPasswords) parkAccountSIP(ctx context.Context, account, device string, now time.Time) (time.Time, error) {
	if account == "" {
		return time.Time{}, nil
	}
	p.mu.Lock()
	defer p.unlock()
	p.endLinkLocked(device, now)
	paired, pairedHere := p.pairedAt[account]
	if pairedHere && paired.After(now) {
		// The number paired again after this link ended (in another slot,
		// before this one finished its clean-up): that pairing's login stays.
		return time.Time{}, nil
	}
	saved, ok := p.values.AccountSIP[account]
	// Who switched the login off last: the saved parking, or a later attempt
	// whose save failed.
	var by string
	var at time.Time
	if saved.parked() {
		by, at = saved.ParkedBy, saved.ParkedAt
	}
	if tried, failed := p.unsavedPark[account]; failed {
		by, at = tried.device, tried.at
	}
	if !at.IsZero() && by != device && (!pairedHere || !paired.After(at) || paired.Sub(at) > parkedSIPKeep) {
		// Another link of this number parked it, and this link has not
		// paired since within the 30 days: that parking belongs to the
		// other link's slot, so this one neither takes it over nor parks
		// again. (An older slot finishing late, one rebuilt after a restart
		// from a device WhatsApp could not delete, or a pairing that came too
		// late, whose deleting the login could not be saved: the retry
		// still deletes it.)
		return time.Time{}, nil
	}
	p.markUnlinked(account)
	if saved.Revoked {
		// Switched off for good: nothing to park. Once no link that has not
		// ended holds the number, it is deleted (its username is free again).
		if !p.heldLocked(account) {
			p.deleteLocked(ctx, account)
		}
		return time.Time{}, nil
	}
	if !ok || saved.PendingPair && !saved.parked() {
		// No own login, or one restored from a backup that still waits for
		// its first pairing here: nothing to park.
		return time.Time{}, nil
	}
	if saved.parked() && saved.ParkedBy == device && by == device {
		// This device parked it already (before a restart, or on an earlier
		// call): keep that parking.
		return saved.ParkedAt, nil
	}
	// A working login, or one this link paired back but could not turn on
	// (the save failed): it is parked now, as this link's.
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	saved.PendingPair, saved.ParkedAt, saved.ParkedBy = true, now, device
	next.AccountSIP[account] = saved
	if err := p.persist(ctx, next); err != nil {
		// Switch the line off now all the same; the saved state is left as
		// it was, so the next attempt saves the parking.
		p.disableRoute(account)
		if p.unsavedPark == nil {
			p.unsavedPark = make(map[string]parkAttempt)
		}
		p.unsavedPark[account] = parkAttempt{device: device, at: now}
		return time.Time{}, errors.New("Could not switch off the old SIP credentials. Try again.")
	}
	p.disableRoute(account)
	delete(p.unsavedPark, account)
	p.values = next
	return now, nil
}

// endLink records that linked device's WhatsApp link ended at at, whatever
// happens to the number's login: a pairing, connection or retry of that
// device still being handled must not turn the login on.
func (p *adminPasswords) endLink(device string, at time.Time) {
	p.mu.Lock()
	defer p.unlock()
	p.endLinkLocked(device, at)
}

// endLinkLocked is endLink with p.mu held.
func (p *adminPasswords) endLinkLocked(device string, at time.Time) {
	if device == "" {
		return
	}
	if p.linkEnded == nil {
		p.linkEnded = make(map[string]time.Time)
	}
	p.linkEnded[device] = at
	for identity, devices := range p.claims {
		delete(devices, device)
		if len(devices) == 0 {
			delete(p.claims, identity)
		}
	}
}

// claimLocked records that linked device (live) claims identity's login.
// p.mu must be held.
func (p *adminPasswords) claimLocked(identity, device string) {
	if _, ended := p.linkEnded[device]; ended && device != "" {
		return
	}
	if p.claims == nil {
		p.claims = make(map[string]map[string]bool)
	}
	if p.claims[identity] == nil {
		p.claims[identity] = make(map[string]bool)
	}
	p.claims[identity][device] = true
}

// liveClaimLocked reports whether linked device (whose link has not ended)
// claims identity's login. p.mu must be held.
func (p *adminPasswords) liveClaimLocked(identity, device string) bool {
	_, ended := p.linkEnded[device]
	return device != "" && !ended && p.claims[identity][device]
}

// claimedLocked reports whether a linked device of identity whose link has
// not ended claims its login (it paired in this run, or its connection is
// retrying turning the login on): the login belongs to it even while that
// waits for a save. Each device's claim ends with its own link. p.mu must be
// held.
func (p *adminPasswords) claimedLocked(identity string) bool {
	for device := range p.claims[identity] {
		if _, ended := p.linkEnded[device]; !ended || device == "" {
			return true
		}
	}
	return false
}

// rememberSavedLinks records the linked devices saved here at startup (device
// to number); see savedLinks.
func (p *adminPasswords) rememberSavedLinks(devices map[string]string) {
	p.mu.Lock()
	defer p.unlock()
	p.savedLinks = devices
}

// heldLocked reports whether identity's login belongs to a link that has not
// ended: one that claims it in this run, or one saved here at startup that has
// not ended since. Such a login never gives way to another line's username or
// password. p.mu must be held.
func (p *adminPasswords) heldLocked(identity string) bool {
	if p.claimedLocked(identity) {
		return true
	}
	for device, number := range p.savedLinks {
		if _, ended := p.linkEnded[device]; number == identity && !ended {
			return true
		}
	}
	return false
}

// parkAttempt is a parking whose save failed: which linked device's link end
// tried it, and when.
type parkAttempt struct {
	device string
	at     time.Time
}

// markUnlinked records that account's link ended; p.mu must be held.
func (p *adminPasswords) markUnlinked(account string) {
	if p.unlinked == nil {
		p.unlinked = make(map[string]bool)
	}
	p.unlinked[account] = true
	delete(p.pairedAt, account)
	delete(p.claims[account], "")
	if len(p.claims[account]) == 0 {
		delete(p.claims, account)
	}
}

func (p *adminPasswords) pruneAccountSIP(ctx context.Context, remove func(string) bool) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	changed := false
	for identity := range next.AccountSIP {
		if remove(identity) {
			next.dropLogin(identity)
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
			delete(p.claims, identity)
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

// Restore credentials only after a successful pair for this exact identity
// on linked device device.
func (p *adminPasswords) activatePairedSIP(ctx context.Context, identity, device string, shared *registrar, now time.Time) error {
	p.mu.Lock()
	defer p.unlock()
	if _, ended := p.linkEnded[device]; ended {
		// This device's link already ended (WhatsApp reports the logout on
		// its own goroutine, so it can be handled first): leave the login
		// as that logout left it.
		return nil
	}
	saved := p.values.AccountSIP[identity]
	if saved.parked() && saved.ParkedAt.After(now) || p.unsavedPark[identity].at.After(now) {
		// This pairing's link ended (and parked the login) before this
		// handler got here: leave the parking alone.
		return nil
	}
	delete(p.unlinked, identity)
	if p.pairedAt == nil {
		p.pairedAt = make(map[string]time.Time)
	}
	p.pairedAt[identity] = now
	p.claimLocked(identity, device)
	return p.activateLocked(ctx, identity, shared, now)
}

// keepActivating retries turning on identity's login after a pairing or
// connection of linked device device whose save failed, until it works, the
// link ends (resumeLinkedSIP then does nothing more) or ctx (the slot's) ends.
// One retry runs per linked device: a repeat request for the same device is
// dropped, and a newer pairing of the number (a new device) runs its own, so
// neither can stop the other's.
func (p *adminPasswords) keepActivating(ctx context.Context, identity, device string, shared *registrar, every time.Duration) {
	key := device
	if key == "" {
		key = identity
	}
	p.mu.Lock()
	if p.activating[key] || ctx.Err() != nil {
		p.unlock()
		return
	}
	if p.activating == nil {
		p.activating = make(map[string]bool)
	}
	p.activating[key] = true
	p.unlock()
	defer func() {
		p.mu.Lock()
		delete(p.activating, key)
		p.unlock()
	}()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if p.resumeLinkedSIP(ctx, identity, device, shared, time.Now()) == nil {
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
func (p *adminPasswords) resumeLinkedSIP(ctx context.Context, identity, device string, shared *registrar, now time.Time) error {
	p.mu.Lock()
	defer p.unlock()
	if p.unlinked[identity] && !p.liveClaimLocked(identity, device) {
		// The number's link ended. A device whose own link is still live and
		// that claims the login (its turning it on is waiting for a save)
		// keeps retrying: another device's logout does not end it.
		return nil
	}
	paired, known := p.pairedAt[identity]
	if known {
		// A retry after a pairing in this run: the 30 days are counted to
		// that pairing, not to this attempt.
		now = paired
	} else if p.heldLocked(identity) && p.expiredLocked(identity, now) {
		// The number is linked here, but when it paired again is not known
		// (a restart came first): it may have paired in time, so its calls
		// must not fall back to the shared line, nor may a login past the
		// 30 days come back. It is switched off for good (see Revoked).
		return p.revokeLocked(ctx, identity)
	}
	if _, ended := p.linkEnded[device]; ended {
		// This device's link has ended since (its logout may have left the
		// parking to the link that owns it, and after a restart nothing else
		// records it): never turn the login on, but a login past the 30 days
		// is still deleted.
		_, err := p.dropExpiredLocked(ctx, identity, now)
		return err
	}
	if err := p.activateLocked(ctx, identity, shared, now); err != nil {
		if _, exists := p.values.AccountSIP[identity]; exists && device != "" {
			// The link is live but turning its login on waits for a save:
			// claim the login for it meanwhile.
			p.claimLocked(identity, device)
		}
		return err
	}
	return nil
}

// deleteLocked deletes identity's login; if that cannot be saved it stays as
// it is (a revoked login stays switched off) and a later clean-up or the
// next start tries again. p.mu must be held.
func (p *adminPasswords) deleteLocked(ctx context.Context, identity string) {
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	next.dropLogin(identity)
	if err := p.persist(ctx, next); err != nil {
		log.Printf("Could not delete a switched-off SIP login (%v); Ringmeow tries again later.", err)
		return
	}
	p.disableRoute(identity)
	delete(p.unsavedPark, identity)
	delete(p.claims, identity)
	p.values = next
}

// expiredLocked reports whether identity's login has been parked for longer
// than parkedSIPKeep at now. p.mu must be held.
func (p *adminPasswords) expiredLocked(identity string, now time.Time) bool {
	saved, ok := p.values.AccountSIP[identity]
	var at time.Time
	if saved.parked() {
		at = saved.ParkedAt
	}
	if tried, failed := p.unsavedPark[identity]; failed {
		// A later parking whose save failed: the login has been switched
		// off since then.
		at = tried.at
	}
	return ok && !at.IsZero() && now.Sub(at) > parkedSIPKeep
}

// dropExpiredLocked deletes identity's login if it has been parked for longer
// than parkedSIPKeep at now (the limit applies even without a restart); it
// reports whether the login was past the limit. p.mu must be held.
func (p *adminPasswords) dropExpiredLocked(ctx context.Context, identity string, now time.Time) (bool, error) {
	if !p.expiredLocked(identity, now) {
		return false, nil
	}
	next := p.values
	next.AccountSIP = maps.Clone(next.AccountSIP)
	next.dropLogin(identity)
	if err := p.persist(ctx, next); err != nil {
		return true, err
	}
	p.disableRoute(identity)
	delete(p.unsavedPark, identity)
	p.values = next
	return true, nil
}

// activateLocked turns on identity's waiting login; p.mu must be held.
func (p *adminPasswords) activateLocked(ctx context.Context, identity string, shared *registrar, now time.Time) error {
	saved, ok := p.values.AccountSIP[identity]
	if saved.Revoked {
		// The admin unpaired this number and the logout was not confirmed:
		// its line stays off (no shared fallback) until the admin chooses.
		return nil
	}
	if dropped, err := p.dropExpiredLocked(ctx, identity, now); dropped {
		return err
	}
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
	saved.PendingPair, saved.ParkedAt, saved.ParkedBy = false, time.Time{}, ""
	next.AccountSIP[identity] = saved
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	delete(p.unsavedPark, identity)
	p.values = next
	p.routes[identity] = saved.registrar(shared)
	return nil
}
