package main

import (
	"context"
	"os"
	"os/exec"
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
		"if (later && (gone || !retrying)) send(true);",
		`if (document.visibilityState === "hidden") leaving(false);`,
		`window.addEventListener("pagehide", event => leaving(!event.persisted));`,
	} {
		if !strings.Contains(string(js), part) {
			t.Errorf("dashboard.js lacks %q", part)
		}
	}
}

// Codex, 1.0.25 review: a ring exception can push the next start more than
// a week away, and on the nights the clocks change a start time can be
// skipped or shown twice.
func TestDNDOverviewEdgeCasesFromReview(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")
	noon := time.Date(2026, 12, 25, 12, 0, 0, 0, london)
	for _, tc := range []struct {
		name   string
		global dndSchedule
		rows   []accountStatus
		now    time.Time
		want   string
	}{
		{"ring exception over next Monday", dndSchedule{Zone: "Europe/London", Weekly: "Mon 22:00 07:00", Calendar: "ring 2026-12-28T21:00 2026-12-29T08:00"}, nil, noon, "From 4 Jan 22:00"},
		{"long ring exception ending in the morning", dndSchedule{Zone: "Europe/London", Weekly: "Mon,Tue,Wed,Thu,Fri,Sat,Sun 22:00 07:00", Calendar: "ring 2026-12-25T10:00 2027-01-10T08:00"}, nil, noon, "From 10 Jan 22:00"},
		{"long ring exception ending at night", dndSchedule{Zone: "Europe/London", Weekly: "Mon,Tue,Wed,Thu,Fri,Sat,Sun 22:00 07:00", Calendar: "ring 2026-12-25T10:00 2027-01-10T23:00"}, nil, noon, "From 10 Jan 23:00"},
		// 28 March 2027: London's clocks go from 01:00 GMT to 02:00 BST, so
		// 01:30 never happens and quiet hours start at 02:00.
		{"clocks go forward past the start", dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:30 04:00"}, nil, time.Date(2027, 3, 28, 0, 0, 0, 0, london), "From 02:00"},
		// 31 October 2027: London shows 01:30 twice; the first (00:30 UTC)
		// starts quiet hours, before another schedule's 00:45 UTC.
		{"whole period skipped by the clocks", dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:10 01:40"}, nil, time.Date(2027, 3, 27, 23, 0, 0, 0, london), "From 4 Apr 01:10"},
		{"period ending as the clocks skip", dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:30 02:00"}, nil, time.Date(2027, 3, 27, 23, 0, 0, 0, london), "From 4 Apr 01:30"},
		// CodeRabbit, PR #20: a clock change long after now, at the end of a
		// distant ring exception, is still found.
		{"clock change after a distant exception", dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:30 04:00", Calendar: "ring 2026-12-25T00:00 2300-03-24T00:00"}, nil, noon, "From 25 Mar 2300 02:00"},
		{"over a year away shows the year", dndSchedule{Zone: "Europe/London", Calendar: "quiet 2028-01-02T18:00 2028-01-02T20:00"}, nil, noon, "From 2 Jan 2028 18:00"},
		{"clocks go back: first 01:30", dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:30 04:00"}, []accountStatus{{DND: dndSchedule{Zone: "UTC", Weekly: "Sun 00:45 02:00"}}}, time.Date(2027, 10, 31, 0, 0, 0, 0, time.UTC), "From 01:30"},
	} {
		if got := dndOverview(tc.global, tc.rows, tc.now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// The first 01:30 is meant, not the second.
	s := dndSchedule{Zone: "Europe/London", Weekly: "Sun 01:30 04:00"}
	if got := s.nextQuiet(time.Date(2027, 10, 31, 0, 0, 0, 0, time.UTC)); !got.Equal(time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC)) {
		t.Errorf("clocks go back: next start %v, want 00:30 UTC", got.UTC())
	}
}

// nextQuiet must agree with reason() itself: stepping minute by minute, the
// first quiet minute after now is the one predicted, across both clock
// changes, ring and quiet exceptions and several time zones.
func TestNextQuietAgreesWithReasonMinuteByMinute(t *testing.T) {
	schedules := []dndSchedule{
		{Zone: "Europe/London", Weekly: "Mon,Tue,Wed,Thu,Fri,Sat,Sun 22:00 07:00"},
		{Zone: "Europe/London", Weekly: "Sun 01:30 04:00"},
		{Zone: "Europe/London", Weekly: "Sun 00:30 01:15"},
		{Zone: "Europe/London", Weekly: "Sat 23:30 01:30"},
		// Skipped whole when the clocks go forward on 28 March 2027 (Codex).
		{Zone: "Europe/London", Weekly: "Sun 01:10 01:40"},
		{Zone: "Europe/London", Weekly: "Sun 01:30 02:00"},
		{Zone: "Europe/London", Weekly: "Mon 22:00 07:00", Calendar: "ring 2027-03-29T21:00 2027-03-30T08:00"},
		{Zone: "Europe/London", Weekly: "Mon,Wed 09:00 10:00", Calendar: "ring 2027-03-20T00:00 2027-04-10T09:30\\nquiet 2027-04-02T12:00 2027-04-02T13:00"},
		{Zone: "America/New_York", Weekly: "Sun 02:30 03:30"},
		{Zone: "America/New_York", Weekly: "Sun 01:30 02:00"},
		{Zone: "Australia/Lord_Howe", Weekly: "Sun 01:45 03:00"},
		{Zone: "UTC", Calendar: "quiet 2027-04-01T10:00 2027-04-01T11:00"},
	}
	for i := range schedules {
		schedules[i].Calendar = strings.ReplaceAll(schedules[i].Calendar, "\\n", "\n")
	}
	starts := []time.Time{
		time.Date(2027, 3, 13, 12, 0, 0, 0, time.UTC), time.Date(2027, 3, 27, 23, 0, 0, 0, time.UTC),
		time.Date(2027, 3, 28, 0, 59, 0, 0, time.UTC), time.Date(2027, 4, 3, 10, 0, 0, 0, time.UTC),
		time.Date(2027, 10, 30, 22, 0, 0, 0, time.UTC), time.Date(2027, 10, 31, 0, 40, 0, 0, time.UTC),
		time.Date(2027, 11, 6, 12, 0, 0, 0, time.UTC), time.Date(2027, 10, 2, 13, 0, 0, 0, time.UTC),
	}
	for _, s := range schedules {
		if err := s.validate(); err != nil {
			t.Fatalf("%+v: %v", s, err)
		}
		for _, now := range starts {
			if s.reason(now) != "" {
				continue
			}
			want := time.Time{}
			for m := now.Add(time.Minute); m.Before(now.Add(30 * 24 * time.Hour)); m = m.Add(time.Minute) {
				if s.reason(m) != "" {
					want = m
					break
				}
			}
			got := s.nextQuiet(now)
			if want.IsZero() {
				if !got.IsZero() && got.Before(now.Add(30*24*time.Hour)) {
					t.Errorf("%+v from %v: predicted %v, but nothing starts within 30 days", s, now, got)
				}
				continue
			}
			if !got.Equal(want) {
				t.Errorf("%+v from %v: predicted %v, reason() starts at %v", s, now, got.UTC(), want.UTC())
			}
		}
	}
}

// The badge's prediction after a distant exception matches reason() itself,
// minute by minute, around the exception's end (CodeRabbit, PR #20).
func TestNextQuietAfterDistantExceptionAgreesWithReason(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")
	for _, s := range []dndSchedule{
		{Zone: "Europe/London", Weekly: "Sun 01:30 04:00", Calendar: "ring 2026-12-25T00:00 2300-03-24T00:00"},
		{Zone: "Europe/London", Weekly: "Sun 01:10 01:40", Calendar: "ring 2026-12-25T00:00 2300-03-20T00:00"},
		{Zone: "America/New_York", Weekly: "Sun 02:15 02:45", Calendar: "ring 2026-12-25T00:00 2290-03-05T00:00"},
	} {
		if err := s.validate(); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, london)
		got := s.nextQuiet(now)
		loc, _ := s.location()
		lines := dndLines(s.Calendar)
		end, _ := dndTimeInLocation(lines[0][2], loc)
		want := time.Time{}
		for m := end; m.Before(end.AddDate(0, 0, 30)); m = m.Add(time.Minute) {
			if s.reason(m) != "" {
				want = m
				break
			}
		}
		if want.IsZero() || !got.Equal(want) {
			t.Errorf("%+v: predicted %v, reason() starts at %v", s, got, want)
		}
	}
}

// CodeRabbit, PR #20: a report that fails as the tab is hidden is tried
// again, so the waiting input is not lost.
func TestFailedActivityReportIsRetried(t *testing.T) {
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"else if (response.status >= 500) retry(reported);",
		"      retry(reported);\n    }",
		"const retry = reported => {",
		"} else if (!later || retrying) {",
		"if (Date.now() - input < 1800000) send();",
		"if (Date.now() - input >= 1800000) return;",
	} {
		if !strings.Contains(string(js), part) {
			t.Errorf("dashboard.js lacks %q", part)
		}
	}
}

// CodeRabbit, PR #21: run the Dashboard's activity reporting itself, with a
// controlled clock, timers and network (testdata/activity_sim.js), rather than
// only checking that its code is present.
func TestActivityReportingBehaviour(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		// The release build installs Debian's nodejs so this always runs there.
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("node is not installed in the release build")
		}
		t.Skip("node is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, "testdata/activity_sim.js", "admin_assets/dashboard.js").CombinedOutput() // #nosec G204 -- fixed test paths
	if err != nil || strings.Contains(string(out), "FAIL") || strings.Count(string(out), "PASS") != 19 {
		t.Fatalf("activity simulation: %v\n%s", err, out)
	}
}
