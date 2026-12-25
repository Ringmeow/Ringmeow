package main

import (
	"context"
	_ "embed"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	_ "time/tzdata"
)

const dndDateTime = "2006-01-02T15:04"
const allAccountsDND = "*"

func (v passwordValues) silenceReason(account string, now time.Time) string {
	if reason := v.DND[allAccountsDND].reason(now); reason != "" {
		return "All accounts · " + reason
	}
	return v.DND[account].reason(now)
}

type dndSchedule struct {
	Zone     string
	Manual   bool
	Until    time.Time
	Weekly   string
	Calendar string
}

type dndHistoryEntry struct {
	At     time.Time
	Reason string
}

//go:embed admin_assets/timezones.txt
var dndTimeZoneNames string

var dndTimeZones = strings.Fields(dndTimeZoneNames)

type dndTimeZoneOption struct {
	Name     string
	Selected bool
}

func (s dndSchedule) TimeZones() []dndTimeZoneOption {
	selected := s.Zone
	if selected == "" {
		selected = "Europe/London"
	}
	options := make([]dndTimeZoneOption, 0, len(dndTimeZones)+1)
	if !slices.Contains(dndTimeZones, selected) {
		// Preserve any valid zone from an existing schedule or backup.
		options = append(options, dndTimeZoneOption{Name: selected, Selected: true})
	}
	for _, zone := range dndTimeZones {
		options = append(options, dndTimeZoneOption{Name: zone, Selected: zone == selected})
	}
	return options
}

func (e dndHistoryEntry) DisplayTime(account, global dndSchedule) string {
	schedule := account
	if strings.HasPrefix(e.Reason, "All accounts · ") {
		schedule = global
	}
	zone, err := schedule.location()
	if err != nil {
		zone = time.UTC
	}
	return e.At.In(zone).Format("2006-01-02 15:04 MST")
}

func (s dndSchedule) location() (*time.Location, error) {
	if s.Zone == "" {
		return time.LoadLocation("Europe/London")
	}
	if s.Zone == "Local" {
		return nil, errors.New("Choose an explicit time zone.")
	}
	return time.LoadLocation(s.Zone)
}

func (s dndSchedule) Deadline() string {
	if s.Until.IsZero() {
		return ""
	}
	loc, err := s.location()
	if err != nil {
		return ""
	}
	return s.Until.In(loc).Format(dndDateTime)
}

var dndDays = []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}

func dndLines(input string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(input, "\n") {
		if fields := strings.Fields(line); len(fields) != 0 {
			rows = append(rows, fields)
		}
	}
	return rows
}

func dndTimeInLocation(value string, loc *time.Location) (time.Time, error) {
	at, err := time.ParseInLocation(dndDateTime, value, loc)
	if err != nil || at.Format(dndDateTime) != value {
		return time.Time{}, errors.New("Enter a valid date and time in the selected time zone.")
	}
	return at, nil
}

func (s dndSchedule) validate() error {
	loc, err := s.location()
	if err != nil {
		return errors.New("Enter a valid IANA time zone, such as Europe/London.")
	}
	if len(s.Weekly) > 2048 || len(s.Calendar) > 4096 {
		return errors.New("The schedule is too long.")
	}
	for _, fields := range dndLines(s.Weekly) {
		if len(fields) != 3 {
			return errors.New("Enter each weekly period as Mon 22:00 07:00.")
		}
		for _, day := range strings.Split(fields[0], ",") {
			if !slices.Contains(dndDays, day) {
				return errors.New("Use three-letter weekdays, separated by commas.")
			}
		}
		for _, clock := range fields[1:] {
			parsed, err := time.Parse("15:04", clock)
			if err != nil || parsed.Format("15:04") != clock {
				return errors.New("Enter weekly times in 24-hour HH:MM format.")
			}
		}
		if fields[1] == fields[2] {
			return errors.New("Weekly start and end times must differ.")
		}
	}
	for _, fields := range dndLines(s.Calendar) {
		if len(fields) != 3 || (fields[0] != "quiet" && fields[0] != "ring") {
			return errors.New("Start each calendar period with quiet or ring, followed by its start and end.")
		}
		start, startErr := dndTimeInLocation(fields[1], loc)
		end, endErr := dndTimeInLocation(fields[2], loc)
		if startErr != nil || endErr != nil || !end.After(start) {
			return errors.New("Enter valid calendar dates and put the end after the start.")
		}
	}
	return nil
}

func (s dndSchedule) reason(now time.Time) string {
	return s.plan().reason(now)
}

// dndPlan is a schedule read once, so the badge's search can check many
// moments without reading the time zone and every line again for each
// (CodeRabbit, PR #20). reason() above is plan().reason(), one rule for both.
type dndPlan struct {
	manual, empty bool
	until         time.Time
	loc           *time.Location
	calendar      []dndPeriod
	weekly        []dndWeekly
}

type dndPeriod struct {
	kind       string
	start, end time.Time
}

type dndWeekly struct {
	days       []string
	start, end string
}

func (s dndSchedule) plan() dndPlan {
	p := dndPlan{manual: s.Manual, until: s.Until, empty: s.Calendar == "" && s.Weekly == ""}
	if p.manual || p.empty {
		return p
	}
	loc, err := s.location()
	if err != nil {
		p.empty = true
		return p
	}
	p.loc = loc
	for _, fields := range dndLines(s.Calendar) {
		start, _ := dndTimeInLocation(fields[1], loc)
		end, _ := dndTimeInLocation(fields[2], loc)
		p.calendar = append(p.calendar, dndPeriod{fields[0], start, end})
	}
	for _, fields := range dndLines(s.Weekly) {
		p.weekly = append(p.weekly, dndWeekly{strings.Split(fields[0], ","), fields[1], fields[2]})
	}
	return p
}

func (p dndPlan) reason(now time.Time) string {
	if p.manual {
		return "Manual Do Not Disturb"
	}
	if now.Before(p.until) {
		return "Temporary Do Not Disturb"
	}
	if p.empty {
		return ""
	}
	// The last matching calendar entry wins and overrides the weekly schedule.
	calendar := ""
	for _, period := range p.calendar {
		if !now.Before(period.start) && now.Before(period.end) {
			calendar = period.kind
		}
	}
	switch calendar {
	case "ring":
		return ""
	case "quiet":
		return "Calendar Do Not Disturb"
	}
	local := now.In(p.loc)
	today := int(local.Weekday())
	yesterday := (today + 6) % 7
	clock := local.Format("15:04")
	for _, w := range p.weekly {
		active := slices.Contains(w.days, dndDays[today]) && clock >= w.start
		if w.start < w.end {
			active = active && clock < w.end
		} else {
			active = active || (slices.Contains(w.days, dndDays[yesterday]) && clock < w.end)
		}
		if active {
			return "Scheduled Do Not Disturb"
		}
	}
	return ""
}

// nextQuiet is when this schedule next starts silencing calls, in its own
// time zone, or zero if it never will by itself. Quiet hours can only begin
// when a weekly period starts, a calendar period starts or ends, or the
// clocks change, so only those moments are checked, each with the same rule
// as reason(), which stays the single judge. A weekly start is looked for in the two weeks after
// now and after each calendar period ends, so a long ring exception
// cannot hide the start that follows it (Codex, 1.0.25 review).
func (s dndSchedule) nextQuiet(now time.Time) time.Time {
	if s.Calendar == "" && s.Weekly == "" {
		return time.Time{}
	}
	loc, err := s.location()
	if err != nil {
		return time.Time{}
	}
	anchors := []time.Time{now}
	var moments []time.Time
	for _, fields := range dndLines(s.Calendar) {
		start, _ := dndTimeInLocation(fields[1], loc)
		end, _ := dndTimeInLocation(fields[2], loc)
		moments = append(moments, start, end)
		if end.After(now) {
			anchors = append(anchors, end)
		}
	}
	for _, fields := range dndLines(s.Weekly) {
		clock, err := time.Parse("15:04", fields[1])
		if err != nil {
			continue
		}
		for _, anchor := range anchors {
			local := anchor.In(loc)
			// Two weeks, not one: when the clocks go forward over a whole
			// period, its next start is eight days away (Codex, 1.0.25).
			for day := 0; day <= 14; day++ {
				moments = append(moments, dndWallTimes(local.Year(), local.Month(), local.Day()+day, clock.Hour(), clock.Minute(), loc)...)
			}
		}
	}
	// When the clocks go forward past a start time, quiet hours begin at the
	// change itself. Clock changes are looked for in each search window, so
	// one after a distant exception is not missed (CodeRabbit, PR #20).
	if len(dndLines(s.Weekly)) != 0 {
		for _, anchor := range anchors {
			limit := anchor.AddDate(0, 0, 16)
			for at, i := anchor, 0; i < 8; i++ {
				_, end := at.In(loc).ZoneBounds()
				if end.IsZero() || end.After(limit) {
					break
				}
				moments = append(moments, end)
				at = end
			}
		}
	}
	slices.SortFunc(moments, func(a, b time.Time) int { return a.Compare(b) })
	// The same moment can come from several lines or searches; check each
	// once, with the schedule read once (CodeRabbit, PR #20). Both moments of
	// a time the clocks show twice are different instants, so both stay.
	moments = slices.CompactFunc(moments, time.Time.Equal)
	plan := s.plan()
	for _, at := range moments {
		if at.After(now) && plan.reason(at) != "" {
			return at.In(loc)
		}
	}
	return time.Time{}
}

// dndWallTimes lists every moment the clocks in loc show this date and time:
// none when the clocks skip it, two when they go back and show it twice.
func dndWallTimes(year int, month time.Month, day, hour, minute int, loc *time.Location) []time.Time {
	wall := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	guess := time.Date(year, month, day, hour, minute, 0, 0, loc)
	var times []time.Time
	for _, around := range []time.Time{guess.Add(-24 * time.Hour), guess, guess.Add(24 * time.Hour)} {
		_, offset := around.Zone()
		at := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		if at.Format(dndDateTime) == wall.Format(dndDateTime) && !slices.ContainsFunc(times, at.Equal) {
			times = append(times, at)
		}
	}
	return times
}

func (p *adminPasswords) saveDND(ctx context.Context, account string, schedule dndSchedule) error {
	if account == "" {
		return errors.New("Pair this WhatsApp account first.")
	}
	if err := schedule.validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.values
	next.DND = maps.Clone(next.DND)
	if next.DND == nil {
		next.DND = make(map[string]dndSchedule)
	}
	next.DND[account] = schedule
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save Do Not Disturb settings.")
	}
	p.values = next
	return nil
}

func (p *adminPasswords) noteDND(ctx context.Context, account string, at time.Time, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.values
	next.DNDHistory = maps.Clone(next.DNDHistory)
	if next.DNDHistory == nil {
		next.DNDHistory = make(map[string][]dndHistoryEntry)
	}
	history := next.DNDHistory[account]
	if len(history) >= 25 {
		history = history[:24]
	}
	next.DNDHistory[account] = append([]dndHistoryEntry{{At: at.UTC(), Reason: reason}}, history...)
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	return nil
}
