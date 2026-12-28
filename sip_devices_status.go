package main

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
)

type sipExtensionStatus struct {
	User  string
	State string
}
type sipDeviceStatus struct {
	IP         string
	Name       string // private Dashboard label, may be empty
	Primary    bool
	Extensions []sipExtensionStatus
	State      string
}

// phoneSetUp reports whether any home phone was set up, online or not. A new
// installation lists this server's own address until one is added.
func (p *adminPasswords) phoneSetUp(shared *registrar) bool {
	if shared == nil {
		return false
	}
	state := p.forCall() // never waits: calls ask this too
	names := state.values.SIPDeviceNames
	set := func(line *registrar) bool {
		if line == nil {
			return false
		}
		addresses, known := line.devicesNow()
		return !known || slices.ContainsFunc(addresses, func(address netip.Addr) bool {
			return address.IsValid() && (!address.IsLoopback() || names[address.String()] != "")
		})
	}
	if set(shared) {
		return true
	}
	for _, line := range state.routes { // a phone on an account's own line only
		if set(line) {
			return true
		}
	}
	return false
}

// devicesNow is devices for a call, which must never wait: a phone that signs
// in holds the line's lock while it is answered. Then this is what was seen
// last, or not known yet, in which case there is a phone: it is signing in.
func (r *registrar) devicesNow() (addresses []netip.Addr, known bool) {
	if r.mu.TryLock() {
		now := append([]netip.Addr{r.peer}, r.approvedPeers...)
		r.mu.Unlock()
		r.seen.Store(&now)
		return now, true
	}
	if last := r.seen.Load(); last != nil {
		return *last, true
	}
	return nil, false
}

func (p *adminPasswords) sipDeviceStatuses(shared *registrar) []sipDeviceStatus {
	if shared == nil {
		return nil
	}
	primary, extra := shared.devices()
	addresses := append([]netip.Addr{primary}, extra...)
	rows := make([]sipDeviceStatus, 0, len(addresses))
	index := make(map[netip.Addr]int, len(addresses))
	for i, addr := range addresses {
		if !addr.IsValid() {
			continue
		}
		if _, exists := index[addr]; exists {
			continue
		}
		index[addr] = len(rows)
		rows = append(rows, sipDeviceStatus{IP: addr.String(), Primary: i == 0, State: "No SIP extension assigned", Extensions: []sipExtensionStatus{}})
	}
	p.mu.RLock()
	for i := range rows {
		rows[i].Name = p.values.SIPDeviceNames[rows[i].IP]
	}
	routes := make([]*registrar, 0, len(p.routes)+1)
	routes = append(routes, shared)
	for _, route := range p.routes {
		if route != nil && route != shared {
			routes = append(routes, route)
		}
	}
	p.mu.RUnlock()
	for _, route := range routes {
		device := route.device()
		i, exists := index[device]
		if !exists {
			// In home-network mode a phone joins the list when it logs in.
			if home, _ := shared.access.homeNetwork(); !home.IsValid() || !device.IsValid() {
				continue
			}
			i = len(rows)
			index[device] = i
			rows = append(rows, sipDeviceStatus{IP: device.String(), State: "No SIP extension assigned", Extensions: []sipExtensionStatus{}})
			p.mu.RLock()
			rows[i].Name = p.values.SIPDeviceNames[rows[i].IP]
			p.mu.RUnlock()
		}
		target, state := route.registrationStatus()
		if target.User == "" {
			continue
		}
		switch {
		case state == "Registered":
			rows[i].State = state
		case state == "Waiting for registration" && rows[i].State != "Registered":
			rows[i].State = state
		case state == "Disabled" && rows[i].State == "No SIP extension assigned":
			rows[i].State = state
		}

		rows[i].Extensions = append(rows[i].Extensions, sipExtensionStatus{User: target.User, State: state})
	}
	for i := range rows {
		sort.Slice(rows[i].Extensions, func(a, b int) bool { return rows[i].Extensions[a].User < rows[i].Extensions[b].User })
	}
	return rows
}

// badgeText shortens a state for the small Dashboard badges. The full
// wording stays in the badge's data-state and title, and dashboard.js
// keeps the same mapping.
func badgeText(state string) string {
	switch state {
	case "Registered":
		return "Online"
	case "Waiting for registration":
		return "Offline"
	case "No SIP extension assigned":
		return "No number"
	}
	return state
}

// sipDeviceSummary is the line under the SIP phones card: how many
// configured devices have registered, or the registered users when no
// device list is available.
func sipDeviceSummary(devices []sipDeviceStatus, registeredUsers string) string {
	if len(devices) == 0 {
		return registeredUsers
	}
	registered := 0
	for _, device := range devices {
		if device.State == "Registered" {
			registered++
		}
	}
	noun := "phones"
	if len(devices) == 1 {
		noun = "phone"
	}
	return fmt.Sprintf("%d of %d %s online", registered, len(devices), noun)
}
