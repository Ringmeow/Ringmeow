package main

import (
	"context"
	"slices"
	"time"
)

// voicemailCount tells the webhook how many messages there are whenever that
// changes: one came in, or was played or deleted, in the Dashboard or on a
// phone. A display at home can then show the number, and clear itself.
type voicemailCount struct {
	box   *voicemailBox
	state func() webhookSettings
	send  func(webhookEvent, webhookSettings) bool // false: no room, try again

	told bool // the rest is what it was told last
	last voicemailTally
	urls []string
	// What was queued is dropped once an address was removed or the event was
	// unticked, also if that was undone at once (webhookSender.stillWanted).
	generation, kindGeneration uint64
}

// voicemailTally is compared as a whole: a message can come in while another
// is deleted.
type voicemailTally struct {
	fresh, all int
	newest     string // the ID of the newest new message
}

const voicemailCountCheck = 30 * time.Second // also for messages that have expired

func (c *voicemailCount) run(ctx context.Context) {
	tick := time.NewTicker(voicemailCountCheck)
	defer tick.Stop()
	for {
		c.check(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.box.counted:
		}
	}
}

// check also sends the number once after Ringmeow has started, and after the
// event was ticked or an address was added: whoever listens knows nothing yet.
func (c *voicemailCount) check(ctx context.Context, now time.Time) {
	saved := c.state()
	if !saved.sends(webhookVoicemail) || len(saved.URLs) == 0 {
		c.told = false
		return
	}
	messages, err := c.box.list(ctx)
	if err != nil {
		return
	}
	event := webhookEvent{Event: webhookVoicemail, Time: now.In(time.Local).Format(time.RFC3339), Direction: "incoming"}
	tally := voicemailTally{all: len(messages)}
	for _, m := range messages { // the newest first
		if m.Heard {
			continue
		}
		if tally.fresh++; tally.fresh == 1 {
			tally.newest = m.ID
			event.Caller, event.Number, event.Line, event.Duration = m.Caller, m.Number, c.box.line(m.Account), m.Seconds
			if m.Caller != m.Number && (m.Caller != unknownCaller || m.Number != "") {
				event.Name = m.Caller
			}
		}
	}
	if c.told && c.last == tally && slices.Equal(c.urls, saved.URLs) &&
		c.generation == saved.Generation && c.kindGeneration == saved.KindGenerations[webhookVoicemail] {
		return
	}
	event.NewMessages, event.Messages = &tally.fresh, &tally.all
	if c.told = c.send(event, saved); c.told {
		c.last, c.urls = tally, slices.Clone(saved.URLs)
		c.generation, c.kindGeneration = saved.Generation, saved.KindGenerations[webhookVoicemail]
	}
}
