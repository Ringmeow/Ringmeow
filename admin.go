package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store"
	"github.com/purpshell/meowcaller"
	"github.com/skip2/go-qrcode"
)

type pairing struct {
	stop        context.CancelFunc
	forgetLocal func(context.Context) error
	forgetSIP   func(context.Context) error
	unpairSIP   func(context.Context) error
	revokeSIP   func(context.Context) error
	parkSIP     func(context.Context) error
	// endDevice records that the slot's linked device was deleted here.
	endDevice func()
	// endLink records, in memory only, that the given device's link ended
	// at at; phoneUnpaired calls it with p.mu held (the login store never
	// calls back into a pairing while it holds its own lock).
	endLink func(device string, at time.Time)
	// linkedElsewhere reports whether another slot holds this number with a
	// link WhatsApp has not ended; parking then leaves its login alone.
	linkedElsewhere func() bool
	id              string
	name            string
	identity        string
	device          string // the WhatsApp linked device (identity with its device number)
	pendingIdentity string
	duplicatePair   bool
	client          *whatsmeow.Client
	calls           *meowcaller.Client
	root            context.Context
	mu              sync.Mutex
	active          bool
	cancelQR        context.CancelFunc
	cancelled       bool
	status          string
	paired          bool
	revoked         bool
	qr              []byte
	qrVersion       uint64
	offlineSince    time.Time
	// unlinked and unlinkedSince keep the number and time of a link the phone
	// or WhatsApp removed, so the replacement account can still warn about it.
	// unlinkedID names that number's parked SIP login, so removing the slot
	// can delete it; no SIP setting is carried over or made usable.
	unlinked       string
	unlinkedID     string
	unlinkedDevice string    // the linked device whose link ended: owns the parking
	unlinkedAt     time.Time // when the link ended; the parked login's ParkedAt
	unlinkedSince  time.Time
	restart        func()
	reset          func()
}

func (p *pairing) sipIdentity() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.identity
}

func (p *pairing) reconnect() {
	p.markOffline(time.Now())
	p.client.EnableAutoReconnect = true
	p.client.InitialAutoReconnect = p.paired
	if p.paired {
		go func() { _ = p.client.ConnectContext(p.root) }()
	}
}

// markOffline records when the WhatsApp connection was lost, unless an
// earlier time is already recorded for the same outage.
func (p *pairing) markOffline(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.offlineSince.IsZero() {
		p.offlineSince = now
	}
}

func (p *pairing) begin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active || p.paired || p.client.IsConnected() {
		return false
	}
	p.active = true
	p.status = "Requesting a pairing QR code from WhatsApp."
	ctx, cancel := context.WithTimeout(p.root, 3*time.Minute)
	p.cancelQR = cancel
	p.cancelled = false
	p.duplicatePair = false
	p.pendingIdentity = ""
	go p.pair(ctx, cancel)
	return true
}

func (p *pairing) cancelPairing() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancelQR == nil || p.paired || p.name != "" {
		return
	}
	p.cancelled = true
	p.cancelQR()
	p.cancelQR = nil
	p.qr = nil
	p.status = "Pairing cancelled."
}

func (p *pairing) unpair(ctx context.Context) error {
	p.mu.Lock()
	if p.active || !p.client.IsLoggedIn() {
		p.mu.Unlock()
		return errors.New("Unpairing requires an active WhatsApp connection.")
	}
	p.active = true
	p.status = "Unpairing WhatsApp."
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	// The number's own SIP login goes first: if deleting it cannot be saved,
	// the number stays paired and the admin can try again, so a login the
	// admin removed can never be kept (or restored by a later pairing) after
	// WhatsApp has been unpaired.
	if p.revokeSIP != nil {
		if err := p.revokeSIP(ctx); err != nil {
			p.mu.Lock()
			p.active = false
			p.status = "WhatsApp was not unpaired: its SIP login could not be removed."
			p.mu.Unlock()
			return errors.New("Could not remove this number's own SIP login, so WhatsApp was not unpaired. Try again.")
		}
	}
	err := p.client.Logout(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.revoked {
		return errors.New("WhatsApp was already unpaired from your phone.")
	}
	if err != nil {
		p.active = false
		p.status = "WhatsApp unpairing could not be confirmed."
		return errors.New("WhatsApp unpairing could not be confirmed. Check Linked devices on your phone before trying again.")
	}
	p.paired = false
	p.status = "WhatsApp unpaired."
	// Keep pairing blocked until restart creates a fresh device store.
	return nil
}

func (p *pairing) forgetDisconnected(ctx context.Context, fix bool) error {
	p.mu.Lock()
	if p.active || p.client.IsLoggedIn() || p.forgetLocal == nil || (fix && !p.paired && p.name == "") {
		p.mu.Unlock()
		return errors.New("This WhatsApp connection cannot be changed while it is connected or pairing.")
	}
	p.active = true
	p.mu.Unlock()
	if p.stop != nil {
		p.stop()
	}
	p.client.Disconnect()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if err := p.forgetLocal(ctx); err != nil {
		p.mu.Lock()
		p.active = false
		p.status = "The saved link could not be removed from this installation."
		p.mu.Unlock()
		return errors.New("Could not remove the saved link. Try again.")
	}
	if p.endDevice != nil {
		p.endDevice()
	}
	if !fix && p.forgetSIP != nil {
		if err := p.forgetSIP(ctx); err != nil {
			p.mu.Lock()
			p.active = false
			p.status = err.Error()
			p.mu.Unlock()
			return err
		}
	}
	return nil
}

// useSIPStore connects this account to the saved SIP logins: forgetSIP deletes
// its login (and, for a slot whose link ended, the login parked then);
// parkSIP switches its login off until the same number pairs again.
func (p *pairing) useSIPStore(passwords *adminPasswords) {
	p.endLink = passwords.endLink
	p.endDevice = func() {
		p.mu.Lock()
		removed := p.device
		p.mu.Unlock()
		// The slot's linked device is deleted (Remove or Fix): its link is
		// over, and with it any claim it held on the number's login.
		passwords.endLink(removed, time.Now())
	}
	// forget deletes the slot's login; loggedOut is an Unpair whose logout
	// succeeded (see forgetAccountSIPAs).
	forget := func(ctx context.Context, loggedOut bool) error {
		if p.linkedElsewhere != nil && p.linkedElsewhere() {
			// Another slot whose link has not ended holds this number (this
			// one is an old device rebuilt after a restart, not yet told its
			// link ended): the number's login, and whether it may be turned
			// on, are that slot's. It is deleted with the number's last slot.
			return nil
		}
		p.mu.Lock()
		account, unlinked, device := p.identity, p.unlinkedID, p.unlinkedDevice
		if p.revoked {
			// A slot whose link WhatsApp ended (still listed because the old
			// device could not be deleted) deletes only the login parked
			// then: the same number may already be paired in another slot.
			account = ""
		}
		if account != "" {
			device = p.device
		}
		p.mu.Unlock()
		return passwords.forgetAccountSIPAs(ctx, account, unlinked, device, loggedOut)
	}
	p.forgetSIP = func(ctx context.Context) error { return forget(ctx, false) }
	p.unpairSIP = func(ctx context.Context) error { return forget(ctx, true) }
	p.revokeSIP = func(ctx context.Context) error {
		if p.linkedElsewhere != nil && p.linkedElsewhere() {
			// Another slot whose link has not ended holds this number: the
			// login is that slot's.
			return nil
		}
		p.mu.Lock()
		account, device, revoked := p.identity, p.device, p.revoked
		p.mu.Unlock()
		if revoked {
			return nil
		}
		// The store checks again, under its own lock, that this device's
		// link has not ended and no other link has claimed the number since.
		return passwords.revokeAccountSIP(ctx, account, device)
	}
	p.parkSIP = func(ctx context.Context) error {
		p.mu.Lock()
		account, device, parkedAt := p.identity, p.unlinkedDevice, p.unlinkedAt
		p.mu.Unlock()
		// This device's link is over even if the number's login is left
		// alone below.
		passwords.endLink(device, parkedAt)
		if p.linkedElsewhere != nil && p.linkedElsewhere() {
			return nil
		}
		stored, err := passwords.parkAccountSIP(ctx, account, device, parkedAt)
		if !stored.IsZero() {
			// Already parked earlier by this device (before a restart).
			p.mu.Lock()
			p.unlinkedAt = stored
			p.mu.Unlock()
		}
		return err
	}
}

// releaseSIP runs when this account's link is gone. If WhatsApp or the phone
// ended it, the number's own login is parked (switched off) for when the same
// number is paired again; if the admin unpaired it, the login is deleted.
func (p *pairing) releaseSIP(ctx context.Context) error {
	p.mu.Lock()
	revoked := p.revoked
	p.mu.Unlock()
	if revoked && p.parkSIP != nil {
		return p.parkSIP(ctx)
	}
	// The admin unpaired it: the device is logged out (the client reports no
	// LoggedOut for its own logout), so its link, and any claim it held on
	// the number's login, is over.
	if p.endDevice != nil {
		p.endDevice()
	}
	if p.unpairSIP != nil {
		return p.unpairSIP(ctx)
	}
	if p.forgetSIP != nil {
		return p.forgetSIP(ctx)
	}
	return nil
}

func (p *pairing) resetAfterUnpair() {
	if p.reset != nil {
		p.reset()
	} else {
		p.restart()
	}
}

func (p *pairing) phoneUnpaired(sessionRemoved func(context.Context) bool) {
	p.mu.Lock()
	if p.revoked {
		p.mu.Unlock()
		return
	}
	p.revoked = true
	p.active = true
	p.paired = false
	p.qr = nil
	p.status = "WhatsApp was unpaired from your phone."
	p.unlinked, p.unlinkedID, p.unlinkedDevice, p.unlinkedAt, p.unlinkedSince = p.name, p.identity, p.device, time.Now(), p.offlineSince
	if p.unlinkedSince.IsZero() {
		p.unlinkedSince = p.unlinkedAt
	}
	// The login store learns the link ended in the same step as revoked is
	// set: an Unpair that read revoked as false just before cannot then
	// switch the number's login off (the store refuses for an ended link).
	if p.endLink != nil {
		p.endLink(p.unlinkedDevice, p.unlinkedAt)
	}
	p.mu.Unlock()

	// Park the number's own SIP login before WhatsApp's saved device is
	// deleted, so a stop in between cannot leave a login that startup would
	// treat as orphaned. releaseSIP parks again (a no-op) after deletion.
	if p.parkSIP != nil {
		parkCtx, parkCancel := context.WithTimeout(p.root, 5*time.Second)
		if err := p.parkSIP(parkCtx); err != nil {
			log.Print("Could not switch off the SIP login of an unlinked WhatsApp account yet; trying again.")
		}
		parkCancel()
	}

	// Whatsmeow emits LoggedOut before deleting the saved device.
	// Wait for deletion so restart can create a fresh pairing session.
	ctx, cancel := context.WithTimeout(p.root, 8*time.Second)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if sessionRemoved(ctx) {
			p.resetAfterUnpair()
			return
		}
		select {
		case <-ctx.Done():
			p.mu.Lock()
			p.active = false
			p.status = "WhatsApp was unpaired, but removal of the saved session could not be confirmed."
			p.mu.Unlock()
			return
		case <-ticker.C:
		}
	}
}

func (p *pairing) pair(qrContext context.Context, cancel context.CancelFunc) {
	status := "Pairing ended before WhatsApp confirmed the link."
	paired := false
	defer func() {
		cancel()
		p.mu.Lock()
		paired = paired || p.name != ""
		p.mu.Unlock()
		if !paired {
			p.client.Disconnect()
		}
		p.mu.Lock()
		p.cancelQR = nil
		if !paired || p.revoked {
			p.pendingIdentity = ""
		}
		if p.revoked {
			p.mu.Unlock()
			return
		}
		p.paired = paired || p.name != ""
		if p.paired {
			status = "WhatsApp confirmed the link."
		} else if p.duplicatePair {
			status = duplicateWhatsAppAccount
		} else if p.cancelled {
			status = "Pairing cancelled."
		}
		p.duplicatePair = false
		p.active = false
		p.qr = nil
		p.status = status
		p.mu.Unlock()
		log.Print(status)
	}()

	if qrContext.Err() != nil {
		return
	}
	events, err := p.client.GetQRChannel(qrContext)
	if err != nil {
		status = "Could not open the WhatsApp pairing session."
		return
	}

	// The live connection uses the service context so that it can outlast QR
	// pairing once the account is linked.
	if qrContext.Err() != nil {
		return
	}
	if p.client.ConnectContext(p.root) != nil {
		status = "Ringmeow could not open a connection to WhatsApp."
		return
	}
	for {
		select {
		case <-qrContext.Done():
			status = "Pairing timed out. Start a fresh attempt."
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			switch event.Event {
			case whatsmeow.QRChannelEventCode:
				image, err := qrcode.Encode(event.Code, qrcode.Medium, 320)
				if err != nil {
					status = "WhatsApp provided a QR code that could not be displayed."
					return
				}
				p.mu.Lock()
				if p.revoked || p.cancelled {
					p.mu.Unlock()
					return
				}
				p.qr = image
				p.qrVersion++
				p.status = "Pairing QR code ready."
				p.mu.Unlock()
			case whatsmeow.QRChannelSuccess.Event:
				paired = true
				status = "WhatsApp confirmed the link."
				return
			case whatsmeow.QRChannelClientOutdated.Event:
				status = "WhatsApp rejected the linked-device client version."
				return
			case whatsmeow.QRChannelTimeout.Event:
				status = "WhatsApp closed the pairing connection or the QR expired."
				return
			case whatsmeow.QRChannelErrUnexpectedEvent.Event:
				status = "WhatsApp ended pairing before issuing or confirming a QR code."
				return
			case whatsmeow.QRChannelEventError:
				status = "WhatsApp reported a pairing error."
				return
			}
		}
	}
}

// latestWhatsAppVersion asks WhatsApp for the current linked-device version.
// Tests replace it so they never reach WhatsApp's servers.
var latestWhatsAppVersion = whatsmeow.GetLatestVersion

func refreshWhatsAppVersion(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	current, err := latestWhatsAppVersion(ctx, nil)
	if err != nil || current == nil || current.IsZero() {
		log.Print("Could not refresh the WhatsApp linked-device version.")
		return
	}
	if store.GetWAVersion().LessThan(*current) {
		store.SetWAVersion(*current)
		log.Print("Refreshed the WhatsApp linked-device version.")
	}
}
