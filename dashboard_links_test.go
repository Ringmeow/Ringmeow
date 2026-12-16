package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every link to a Dashboard section (#name) must lead to an element with that
// ID, whether it is written in the page, in dashboard.js or in a Go redirect.
func TestDashboardLinksLeadToExistingSections(t *testing.T) {
	rows := []accountStatus{{Number: 1, liveStatus: liveStatus{WhatsApp: "Connected"}}, {Number: 2, liveStatus: liveStatus{WhatsApp: "Disconnected"}}}
	view := dashboardView{Version: "1.0.4-1", CanScheduleUpdates: true, Accounts: rows, InitialView: "overview", DNDOverview: "Off", CanBackup: true, SIPAddress: "192.168.50.10:5060"}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	ids := map[string]bool{"overview": true} // dashboard.js shows the overview without an element ID
	for _, m := range regexp.MustCompile(`\sid="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		ids[m[1]] = true
	}
	links := map[string]string{}
	for _, m := range regexp.MustCompile(`href="#([^"]+)"`).FindAllStringSubmatch(page, -1) {
		links[m[1]] = "the rendered Dashboard"
	}
	// Complete names only: a name ending in "-" is a prefix completed at run time.
	literal := regexp.MustCompile(`"/?#([a-z][a-z0-9-]*[a-z0-9])"`)
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources = append(sources, filepath.Join("admin_assets", "dashboard.js"))
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range literal.FindAllStringSubmatch(string(data), -1) {
			links[m[1]] = name
		}
	}
	if len(links) < 10 {
		t.Fatalf("found only %d section links; the test is not reading the Dashboard", len(links))
	}
	for target, where := range links {
		if !ids[target] {
			t.Errorf("%s links to #%s, but the Dashboard has no element with that ID", where, target)
		}
	}
}
