package main

import (
	"net/netip"
	"strconv"
)

// healthItem is one line of the overview's "needs attention" list. Static
// items come from settings and stay until the page reloads; the others are
// rebuilt by dashboard.js from /status with the same wording.
type healthItem struct {
	Text   string
	Link   string
	Static bool
}

// healthItems lists what stops calls from reaching the phones, in the order
// a new user would fix it. Empty means everything is working.
func healthItems(view dashboardView) []healthItem {
	var items []healthItem
	if view.MissingBind != "" && !view.VoicemailOnly {
		items = append(items, healthItem{"Phones cannot connect: the saved IP address " + view.MissingBind + " is unavailable.", "#sip-setup", true})
	}
	if view.AllowListWarning || view.BlockWarning {
		items = append(items, healthItem{"Your caller list needs attention, so calls are not being forwarded.", "#callers", true})
	}
	if linkedAccountCount(view.Accounts) == 0 {
		items = append(items, healthItem{"Link your WhatsApp account.", "#pairing", false})
	}
	for _, account := range view.Accounts {
		if account.LinkWarning && !account.Hidden {
			items = append(items, healthItem{accountTitle(account) + " is disconnected from WhatsApp.", "#pairing", false})
		}
	}
	if view.VoicemailOnly {
		return items
	}
	if view.SIPAddress != "" && len(view.SIPDeviceStatuses) == 0 {
		items = append(items, healthItem{"Set up a phone.", "#sip-setup", false})
	}
	for _, device := range view.SIPDeviceStatuses {
		if text, link := deviceHealth(device); text != "" {
			items = append(items, healthItem{text, link, false})
		}
	}
	return items
}

func accountTitle(account accountStatus) string {
	if account.FriendlyName != "" {
		return account.FriendlyName
	}
	return "WhatsApp account " + strconv.Itoa(account.Number)
}

// deviceHealth says what is wrong with one phone, if anything. A new
// installation lists this server's own address (such as 127.0.0.1) as a
// placeholder phone until a real one is added, so that says no phone is set
// up yet instead of naming an address the admin never entered.
func deviceHealth(device sipDeviceStatus) (text, link string) {
	name := device.Name
	if name == "" {
		name = device.IP
	}
	switch device.State {
	case "Registered":
		return "", ""
	case "No SIP extension assigned":
		return name + " has no number assigned.", "#pairing"
	}
	if address, err := netip.ParseAddr(device.IP); device.Name == "" && err == nil && address.IsLoopback() {
		return "No phone is set up yet. Add one under Phones.", "#sip-setup"
	}
	if device.State == "Disabled" {
		return name + " can't ring: its line is turned off. Turn it on under Phones.", "#sip-setup"
	}
	return name + " is offline. Check the phone's settings.", "#sip-setup"
}

func anyRegistered(devices []sipDeviceStatus) bool {
	for _, device := range devices {
		if device.State == "Registered" {
			return true
		}
	}
	return false
}
