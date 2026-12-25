package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// John, 25 December 2026: quiet hours every night 22:00–07:00, and at noon
// the overview said "Off", which read as Do Not Disturb being switched off.
func TestDNDOverviewSaysWhenQuietHoursStart(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, london)
	}
	nightly := dndSchedule{Zone: "Europe/London", Weekly: "Mon,Tue,Wed,Thu,Fri,Sat,Sun 22:00 07:00"}
	weekdays := dndSchedule{Zone: "Europe/London", Weekly: "Mon,Tue,Wed,Thu,Fri 22:00 07:00"}
	for _, tc := range []struct {
		name   string
		global dndSchedule
		rows   []accountStatus
		now    time.Time
		want   string
	}{
		{"nothing set", dndSchedule{}, nil, at(12, 25, 12, 0), "Off"},
		{"nightly at noon", nightly, nil, at(12, 25, 12, 0), "From 22:00"},
		{"nightly at 23:00", nightly, nil, at(12, 25, 23, 0), "On for all"},
		{"nightly at 06:59", nightly, nil, at(12, 26, 6, 59), "On for all"},
		{"nightly at 07:00", nightly, nil, at(12, 26, 7, 0), "From 22:00"},
		{"nightly at 22:00 exactly", nightly, nil, at(12, 25, 22, 0), "On for all"},
		// 26 December 2026 is a Saturday.
		{"weekdays on Saturday", weekdays, nil, at(12, 26, 12, 0), "From Mon 22:00"},
		{"ring tonight until 01:00", dndSchedule{Zone: "Europe/London", Weekly: nightly.Weekly, Calendar: "ring 2026-12-25T21:00 2026-12-26T01:00"}, nil, at(12, 25, 12, 0), "From Sat 01:00"},
		{"quiet day next year", dndSchedule{Zone: "Europe/London", Calendar: "quiet 2027-01-02T18:00 2027-01-02T20:00"}, nil, at(12, 25, 12, 0), "From 2 Jan 18:00"},
		{"calendar already over", dndSchedule{Zone: "Europe/London", Calendar: "quiet 2026-12-01T18:00 2026-12-01T20:00"}, nil, at(12, 25, 12, 0), "Off"},
		{"one account's schedule", dndSchedule{}, []accountStatus{{DND: weekdays}}, at(12, 25, 12, 0), "From 22:00"},
		{"hidden account ignored", dndSchedule{}, []accountStatus{{DND: nightly, liveStatus: liveStatus{Hidden: true}}}, at(12, 25, 12, 0), "Off"},
		{"earliest of several", weekdays, []accountStatus{{DND: dndSchedule{Zone: "Europe/London", Weekly: "Sat 18:00 19:00"}}}, at(12, 26, 12, 0), "From 18:00"},
		{"account's own time zone", dndSchedule{}, []accountStatus{{DND: dndSchedule{Zone: "America/New_York", Weekly: "Fri 22:00 23:00"}}}, at(12, 25, 12, 0), "From 22:00"},
		{"active account wins", nightly, []accountStatus{{DND: dndSchedule{Manual: true}}}, at(12, 25, 12, 0), "On for some"},
	} {
		if got := dndOverview(tc.global, tc.rows, tc.now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDashboardStylesUpcomingQuietHours(t *testing.T) {
	css, err := os.ReadFile("admin_assets/dashboard.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), `.overview-badge[data-state^="From "]`) {
		t.Fatal("the upcoming quiet hours badge has no style")
	}
}

// CodeRabbit, PR #19: input waiting for its minute must not be lost when the
// tab is hidden or closed.
func TestActivityIsReportedWhenTheTabCloses(t *testing.T) {
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"const send = async (leaving = false) => {",
		"keepalive: leaving,",
		"if (later) send(true);",
		`if (document.visibilityState === "hidden") leaving();`,
		`window.addEventListener("pagehide", leaving);`,
	} {
		if !strings.Contains(string(js), part) {
			t.Errorf("dashboard.js lacks %q", part)
		}
	}
}
