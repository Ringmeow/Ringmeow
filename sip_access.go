package main

import (
	"errors"
	"net/netip"
	"sync"
	"time"
)

// addPhoneWindow is how long Add a phone waits for a new phone to log in.
const addPhoneWindow = 10 * time.Minute

// sipAccess decides which addresses on the home network may use the SIP
// lines, shared by every line. In home-network mode any device in the home
// network that logs in with a line's username and password is accepted, so
// a phone whose address changes keeps working. Otherwise only the saved
// addresses are accepted, and Add a phone opens the home network for ten
// minutes, then keeps the first phone that logs in.
type sipAccess struct {
	home netip.Prefix // valid in home-network mode; fixed while running
	bind netip.Addr   // Ringmeow's own address, never a phone

	mu          sync.Mutex
	learnPrefix netip.Prefix
	learnUntil  time.Time
	found       *sipJoin
	learned     func(r *registrar, addr netip.Addr) // keeps a phone found by Add a phone
	changed     func(open bool)                     // opens or closes the firewall for Add a phone
}

type sipJoin struct {
	User    string
	Address string
	At      time.Time
}

type addPhoneStatus struct {
	Active  bool
	Until   time.Time `json:",omitzero"`
	Found   *sipJoin  `json:",omitempty"`
	Network string    `json:",omitempty"`
}

// homeSIPNetwork checks the network chosen for home-network mode: a private
// IPv4 network no larger than a /16 that contains Ringmeow's own address.
func homeSIPNetwork(prefix netip.Prefix, bind netip.Addr) (netip.Prefix, error) {
	prefix = prefix.Masked()
	switch {
	case !prefix.IsValid() || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate():
		return netip.Prefix{}, errors.New("Home-network mode needs a private IPv4 home network.")
	case prefix.Bits() < 16 || prefix.Bits() > 30:
		return netip.Prefix{}, errors.New("The home network must be between a /16 and a /30.")
	case !bind.IsValid() || !prefix.Contains(bind):
		return netip.Prefix{}, errors.New("This PC's SIP address is not on that home network.")
	}
	return prefix, nil
}

func (a *sipAccess) homeNetwork() (netip.Prefix, netip.Addr) {
	if a == nil {
		return netip.Prefix{}, netip.Addr{}
	}
	return a.home, a.bind
}

func (a *sipAccess) learning(now time.Time) (netip.Prefix, netip.Addr, bool) {
	if a == nil {
		return netip.Prefix{}, netip.Addr{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.learnPrefix, a.bind, a.learnPrefix.IsValid() && now.Before(a.learnUntil)
}

// startAddPhone opens the Add a phone window on network. In home-network
// mode every phone on the network is already accepted, so it only watches
// for the next phone to log in.
func (a *sipAccess) startAddPhone(network netip.Prefix, now time.Time) (time.Time, error) {
	if a == nil {
		return time.Time{}, errors.New("SIP is not set up yet.")
	}
	if !a.home.IsValid() {
		var err error
		if network, err = homeSIPNetwork(network, a.bind); err != nil {
			return time.Time{}, err
		}
	}
	a.mu.Lock()
	wasOpen := a.learnPrefix.IsValid() && now.Before(a.learnUntil)
	a.learnUntil = now.Add(addPhoneWindow)
	a.found = nil
	if a.home.IsValid() {
		a.learnPrefix = a.home
	} else {
		a.learnPrefix = network
	}
	until, changed := a.learnUntil, a.changed
	a.mu.Unlock()
	time.AfterFunc(addPhoneWindow+time.Second, func() { a.expire(time.Now()) })
	if changed != nil && !a.home.IsValid() && !wasOpen {
		changed(true)
	}
	return until, nil
}

// stopAddPhone closes the window early, or after it runs out.
func (a *sipAccess) stopAddPhone() {
	if a == nil {
		return
	}
	a.closeAddPhone(func() bool { return true })
}

// expire closes a window whose ten minutes have run out. The check and the
// close happen under one lock, so a window opened again in between (a new
// ten minutes) is never closed by the old window's timer.
func (a *sipAccess) expire(now time.Time) {
	if a == nil {
		return
	}
	a.closeAddPhone(func() bool { return !now.Before(a.learnUntil) })
}

// closeAddPhone closes an open window if should, called with a.mu held,
// agrees. The firewall callback runs after the lock is released; it reads
// the current state, so callbacks finishing out of order still leave the
// firewall matching the window.
func (a *sipAccess) closeAddPhone(should func() bool) {
	a.mu.Lock()
	wasOpen := a.learnPrefix.IsValid()
	if !wasOpen || !should() {
		a.mu.Unlock()
		return
	}
	a.learnPrefix, a.learnUntil = netip.Prefix{}, time.Time{}
	changed := a.changed
	a.mu.Unlock()
	if changed != nil && !a.home.IsValid() {
		changed(false)
	}
}

func (a *sipAccess) addPhoneStatus(now time.Time) addPhoneStatus {
	if a == nil {
		return addPhoneStatus{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	status := addPhoneStatus{Active: a.learnPrefix.IsValid() && now.Before(a.learnUntil)}
	if status.Active {
		status.Until = a.learnUntil
		status.Network = a.learnPrefix.String()
	}
	if a.found != nil {
		found := *a.found
		status.Found = &found
	}
	return status
}

// joined runs, outside the line's lock, after a phone logged in from an
// address the line did not have before.
func (a *sipAccess) joined(r *registrar, addr netip.Addr) {
	a.mu.Lock()
	watching := a.learnPrefix.IsValid() && time.Now().Before(a.learnUntil)
	if watching {
		a.found = &sipJoin{User: r.user, Address: addr.String(), At: time.Now()}
	}
	learned := a.learned
	a.mu.Unlock()
	if a.home.IsValid() {
		if watching {
			a.stopAddPhone()
		}
		return
	}
	if !watching && r.approvedAlready(addr) {
		return // a phone of its own, on a device that may sign in anyway
	}
	// Strict mode: the address came in through Add a phone, so keep it.
	a.stopAddPhone()
	if learned != nil {
		learned(r, addr)
	}
}

// approve adds addr to the saved addresses this line accepts.
func (r *registrar) approve(addr netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if addr.IsValid() && addr != r.peer && !containsAddr(r.approvedPeers, addr) {
		r.approvedPeers = append(append([]netip.Addr(nil), r.approvedPeers...), addr)
	}
}

// approvedAlready reports whether addr needed no Add a phone on this line.
func (r *registrar) approvedAlready(addr netip.Addr) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.anyDevice && containsAddr(r.approvedPeers, addr)
}

// devices returns the line's own device and its saved extra addresses.
func (r *registrar) devices() (netip.Addr, []netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peer, append([]netip.Addr(nil), r.approvedPeers...)
}

func containsAddr(list []netip.Addr, addr netip.Addr) bool {
	for _, a := range list {
		if a == addr {
			return true
		}
	}
	return false
}

// homeSIPBind is the address phones on the home network reach Ringmeow at
// when no device address was entered: the current SIP address, or this
// PC's network address while SIP is still local to this PC.
func homeSIPBind(connection dashboardConnection) (netip.Addr, error) {
	for _, bind := range []netip.Addr{connection.address, connection.lanAddress} {
		if bind.IsValid() && bind.Is4() && bind.IsPrivate() {
			return bind, nil
		}
	}
	return netip.Addr{}, errors.New("This PC has no home network address. Connect it to your network, or enter the phone's IP address instead.")
}

// homeNetworkFor is the home network phones would connect from.
func homeNetworkFor(connection dashboardConnection) (netip.Prefix, error) {
	bind, err := homeSIPBind(connection)
	if err != nil {
		return netip.Prefix{}, err
	}
	network, err := sipSubnet(bind)
	if err != nil {
		return netip.Prefix{}, err
	}
	return homeSIPNetwork(network, bind)
}

func addPhoneJSON(r *registrar) *addPhoneStatus {
	if r == nil || r.access == nil {
		return nil
	}
	status := r.access.addPhoneStatus(time.Now())
	return &status
}
