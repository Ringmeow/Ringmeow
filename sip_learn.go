package main

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sipNetworkState keeps the firewall and the runtime status in step with the
// SIP devices while Ringmeow runs: after Add a phone opens or closes, and
// after it keeps a new phone.
type sipNetworkState struct {
	ctx        context.Context
	connection dashboardConnection
	passwords  *adminPasswords
	shared     *registrar
	access     *sipAccess
	protocol   string
	port       int
	bind       netip.Addr

	mu      sync.Mutex
	runtime func(peer netip.Addr, extra []netip.Addr, network netip.Prefix) error

	// closeRetrying is set while one worker keeps trying to close the home
	// network after a failure; a second failure never starts another.
	closeRetrying atomic.Bool
	// closeAgain records a failed close that arrived while that worker was
	// already running, so a worker that is just finishing checks once more.
	closeAgain atomic.Bool
	// retryWorkers counts running retry workers (never more than one).
	retryWorkers atomic.Int32
	// retryFirst is the first wait before retrying (30 seconds; shorter in tests).
	retryFirst time.Duration
}

func (s *sipNetworkState) setRuntime(update func(peer netip.Addr, extra []netip.Addr, network netip.Prefix) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime = update
}

// network is the home network in home-network mode, or the network Add a
// phone opened, or none.
func (s *sipNetworkState) network() netip.Prefix {
	if home, _ := s.access.homeNetwork(); home.IsValid() {
		return home
	}
	if learn, _, ok := s.access.learning(time.Now()); ok {
		return learn
	}
	return netip.Prefix{}
}

// refresh applies the current SIP devices to the firewall.
func (s *sipNetworkState) refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	peer, extra := s.shared.devices()
	network := s.network()
	if err := s.connection.syncDeviceFirewall(s.ctx, s.protocol, s.port, false, s.bind, peer, extra, network); err != nil {
		return err
	}
	if s.runtime != nil {
		return s.runtime(peer, extra, network)
	}
	return nil
}

// addPhoneChanged runs when Add a phone opens or closes in strict mode.
func (s *sipNetworkState) addPhoneChanged(open bool) {
	err := s.refresh()
	if err == nil {
		return
	}
	log.Printf("Could not update the SIP firewall for Add a phone: %v", err)
	if open {
		return
	}
	// The home network must not stay open: keep trying to close it until it
	// works or Ringmeow stops, waiting 30 seconds at first and at most five
	// minutes between tries.
	s.closeAgain.Store(true)
	if !s.closeRetrying.CompareAndSwap(false, true) {
		return // already retrying; that worker reads the current state each time
	}
	go s.retryClose()
}

// retryClose is the one worker that keeps trying to close the home network.
func (s *sipNetworkState) retryClose() {
	s.retryWorkers.Add(1)
	wait := 30 * time.Second
	if s.retryFirst > 0 {
		wait = s.retryFirst
	}
	for attempt := 1; ; attempt++ {
		select {
		case <-s.ctx.Done():
			s.retryWorkers.Add(-1)
			s.closeRetrying.Store(false)
			return
		case <-time.After(wait):
		}
		s.closeAgain.Store(false) // this try covers every failure so far
		done := false
		if _, _, open := s.access.learning(time.Now()); open {
			done = true // Add a phone opened again; its close retries.
		} else if err := s.refresh(); err == nil {
			log.Print("SIP firewall closed to the home network again.")
			done = true
		} else if attempt%10 == 0 {
			log.Printf("Still trying to close the SIP firewall to the home network: %v. Restarting Ringmeow also closes it.", err)
		}
		if done {
			s.retryWorkers.Add(-1)
			s.closeRetrying.Store(false)
			// A failure reported after this try, before the flag was cleared,
			// could not start a worker of its own: carry on for it.
			if !s.closeAgain.Load() || !s.closeRetrying.CompareAndSwap(false, true) {
				return
			}
			s.retryWorkers.Add(1)
			continue
		}
		wait = min(wait*2, 5*time.Minute)
	}
}

// keep saves the address of a phone that Add a phone found, so it keeps
// working after a restart, and lets it through the firewall.
func (s *sipNetworkState) keep(route *registrar, addr netip.Addr) {
	saved, err := s.passwords.keepLearnedPhone(s.ctx, s.connection, s.shared, route, addr)
	if err != nil {
		log.Printf("Add a phone could not save the new phone's address: %v", err)
		if route != s.shared {
			s.shared.approve(addr) // works until the next restart
		}
	} else if saved != nil {
		log.Printf("Add a phone saved a new SIP phone at %s.", addr)
		// Backups made from now on keep the new phone. Taken after the
		// settings lock: a running backup reads the settings.
		if backup := s.connection.backup; backup != nil {
			backup.mu.Lock()
			if backup.activeDevices != nil {
				backup.activeDevices = saved
			}
			backup.mu.Unlock()
		}
	}
	if err := s.refresh(); err != nil {
		log.Printf("Could not update the SIP firewall for the new phone: %v", err)
	}
}

// runtimeStatus is the service's runtime file. On Debian the firewall
// helper reads it to admit the SIP devices.
type runtimeStatus struct {
	PID              int          `json:"pid"`
	Bind             string       `json:"bind"`
	Peer             string       `json:"peer,omitempty"`
	AdditionalPeers  []netip.Addr `json:"additionalPeers,omitempty"`
	SIPNetwork       string       `json:"sipNetwork,omitempty"` // every phone on this network may connect
	WebPort          int          `json:"webPort"`
	WebSecondaryPort int          `json:"webSecondaryPort,omitempty"`
	SIPPort          int          `json:"sipPort"`
	SIPProtocol      string       `json:"sipProtocol"`
	AdminMode        string       `json:"adminMode"`
	AdminLAN         string       `json:"adminLan,omitempty"`
	SoundLast        int          `json:"soundLast,omitempty"` // the last port for sound, if not 17015
}

func (s *runtimeStatus) setDevices(peer netip.Addr, extra []netip.Addr, network netip.Prefix) {
	s.Peer, s.SIPNetwork = "", ""
	if peer.IsValid() {
		s.Peer = peer.String()
	}
	s.AdditionalPeers = extra
	if network.IsValid() {
		s.SIPNetwork = network.String()
	}
}

// runningDevices is the SIP devices setting the running service uses: the
// one it started with, or the one Add a phone saved since. Call with p.mu.
func (p *adminPasswords) runningDevices(connection dashboardConnection) *sipDevices {
	if p.learnedDevices != nil {
		return p.learnedDevices
	}
	return connection.savedDevices
}

func (p *adminPasswords) keepLearnedPhone(ctx context.Context, connection dashboardConnection, shared, route *registrar, addr netip.Addr) (*sipDevices, error) {
	if !addr.IsValid() {
		return nil, errors.New("no address")
	}
	p.mu.Lock()
	defer p.unlock()
	if p.values.SIPDevices != p.runningDevices(connection) {
		// A saved change waits for a restart. The phone works until then.
		return nil, errors.New("a network settings change is waiting for restart")
	}
	_, extra := shared.devices()
	bind := connection.address
	var devices sipDevices
	if p.values.SIPDevices != nil {
		devices = *p.values.SIPDevices
	} else {
		devices = *snapshotSIPDevices(bind, shared.device(), extra)
	}
	if devices.Home {
		return nil, nil
	}
	oldDefault, _ := localIP(devices.Default)
	account := ""
	if route != shared {
		for key, r := range p.routes {
			if r == route {
				account = key
				break
			}
		}
		if account == "" {
			return nil, errors.New("the SIP account is no longer set up")
		}
	}
	additional := extra
	if route == shared {
		devices.Default = addr.String()
		if oldDefault.IsValid() && !oldDefault.IsLoopback() && oldDefault != addr && !containsAddr(additional, oldDefault) {
			additional = append(additional, oldDefault)
		}
	} else if addr != oldDefault && !containsAddr(additional, addr) {
		additional = append(additional, addr)
	}
	kept := make([]string, 0, len(additional))
	for _, a := range additional {
		if a != addr || route != shared {
			kept = append(kept, a.String())
		}
	}
	devices.Additional = strings.Join(kept, ", ")
	if devices.Bind == "" {
		devices.Bind = bind.String()
	}
	resolveBind, err := devices.bindAddress(bind)
	if err != nil {
		return nil, err
	}
	if _, _, err := devices.resolve(resolveBind); err != nil {
		return nil, err
	}
	next := p.values
	next.SIPDevices = &devices
	if route == shared && oldDefault.IsValid() && !oldDefault.IsLoopback() && oldDefault != addr {
		// Dedicated logins that used the old default device stay with it.
		next.AccountSIP = cloneAccountSIP(next.AccountSIP)
		for key, entry := range next.AccountSIP {
			if entry.PeerIP == "" && !entry.Phone {
				entry.PeerIP = oldDefault.String()
				next.AccountSIP[key] = entry
			}
		}
	}
	if account != "" {
		entry := next.AccountSIP[account]
		entry.PeerIP = addr.String()
		if addr == oldDefault && !entry.Phone {
			entry.PeerIP = ""
		}
		next.AccountSIP = cloneAccountSIP(next.AccountSIP)
		next.AccountSIP[account] = entry
	}
	if err := p.persist(ctx, next); err != nil {
		return nil, errors.New("could not save SIP devices")
	}
	p.values = next
	p.learnedDevices = next.SIPDevices
	if route != shared {
		shared.approve(addr)
	} else if !oldDefault.IsLoopback() {
		shared.approve(oldDefault)
	}
	return next.SIPDevices, nil
}

func cloneAccountSIP(in map[string]accountSIP) map[string]accountSIP {
	out := make(map[string]accountSIP, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
