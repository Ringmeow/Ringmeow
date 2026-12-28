package main

import (
	"context"
	"fmt"
	"log"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// The message light on a phone: when the number of new messages for its line
// changes, the phone is told with a SIP NOTIFY about "message-summary" (RFC
// 3842). A phone that signs in to Ringmeow itself shows it, such as a Yealink;
// one behind a FRITZ!Box or PBX does not hear of it.
const (
	lightCheck  = 5 * time.Second
	lightRetry  = 30 * time.Second
	lightRepeat = 5 * time.Minute // a phone that was restarted has forgotten
)

type lightLine struct {
	phone string // where and as whom the phone is signed in
	to    sip.Uri
	until time.Time // its sign-in lasts until then, also if the line is removed
	fresh int       // what it shows; -1 if that is not known
	saved int
	sent  time.Time
	retry time.Time // it could not be reached: not before this
	deaf  bool      // it answered that it does not know this
}

type messageLights struct {
	box    *voicemailBox
	routes func() map[*registrar][]string // the accounts on each line
	notify func(ctx context.Context, to sip.Uri, fresh, saved int) (int, error)
	lines  map[*registrar]lightLine
}

func (l *messageLights) run(ctx context.Context) {
	tick := time.NewTicker(lightCheck)
	defer tick.Stop()
	for {
		l.check(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-l.box.changed:
		}
	}
}

// check tells each phone what changed since the last time. A light that is
// on when its line loses its last account, or when this is turned off, is put
// out before the line is forgotten.
func (l *messageLights) check(ctx context.Context, now time.Time) {
	settings := l.box.settings.Load()
	on := l.box.db != nil && settings.On && !settings.PhoneOff
	if !on && len(l.lines) == 0 {
		return
	}
	var messages []voicemailMessage
	if on {
		var err error
		if messages, err = l.box.list(ctx); err != nil {
			return
		}
	}
	routes := l.routes()
	lines := slices.Collect(maps.Keys(routes))
	for route := range l.lines {
		if _, still := routes[route]; !still {
			lines = append(lines, route)
		}
	}
	for _, route := range lines {
		accounts := routes[route]
		last, known := l.lines[route]
		wanted := on && len(accounts) != 0
		target, reachable := route.target()
		if !wanted {
			target, reachable = route.signedIn() // also if the line was switched off
			if !reachable && known && now.Before(last.until) {
				target, reachable = last.to, true // or removed, with what it knew
			}
		}
		if !reachable || !wanted && (!known || last.fresh == 0 || last.deaf) {
			delete(l.lines, route) // told again when it is back
			continue
		}
		until := route.signedInUntil()
		if until.IsZero() {
			until = last.until
		}
		if known && last.phone == target.String() {
			last.until = until
			l.lines[route] = last
		}
		next := lightLine{phone: target.String(), to: target, until: until, sent: now}
		for _, message := range messages {
			if slices.Contains(accounts, message.Account) {
				if message.Heard {
					next.saved++
				} else {
					next.fresh++
				}
			}
		}
		if known && last.phone == next.phone && (last.deaf || now.Before(last.retry) ||
			last.fresh == next.fresh && last.saved == next.saved && now.Sub(last.sent) < lightRepeat) {
			continue
		}
		sending, cancel := context.WithTimeout(ctx, 4*time.Second)
		code, err := l.notify(sending, target, next.fresh, next.saved)
		cancel()
		if l.lines == nil {
			l.lines = make(map[*registrar]lightLine)
		}
		switch {
		case err != nil || !lightDone(code):
			// It may have heard this, and only its answer was lost.
			next.fresh, next.retry = -1, now.Add(lightRetry)
			l.lines[route] = next
		case !wanted:
			delete(l.lines, route)
		default:
			if next.deaf = code >= 300; next.deaf {
				log.Printf("The phone at %s does not support the message light.", target.Host)
			}
			l.lines[route] = next
		}
	}
}

// lightDone reports whether a phone's answer settles the matter: it did as
// asked, or it does not know this kind of request. Anything else, such as
// "temporarily unavailable", is tried again.
func lightDone(code int) bool {
	return code >= 200 && code < 300 || slices.Contains([]int{405, 481, 489, 501}, code)
}

// signedInUntil is when the phone's sign-in runs out, or zero.
func (r *registrar) signedInUntil() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bindingExpiry
}

// signedIn is where the line's phone is, even if the line was switched off
// since the phone signed in.
func (r *registrar) signedIn() (sip.Uri, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sip.Uri{User: r.user, Host: r.peer.String(), Port: int(r.address.Port())}, r.peer.IsValid() && time.Now().Before(r.bindingExpiry)
}

// lineAccounts is which linked accounts ring on each line.
func lineAccounts(passwords *adminPasswords, accounts *whatsappAccounts, shared *registrar) map[*registrar][]string {
	state := passwords.forCall()
	// Every line, so that the light goes out on a phone no account rings on
	// any more.
	routes := map[*registrar][]string{shared: nil}
	for _, line := range state.routes {
		routes[line] = nil
	}
	for _, account := range accounts.list() {
		if identity := account.sipIdentity(); identity != "" {
			for _, line := range state.ringLines(identity, shared) {
				routes[line] = append(routes[line], identity)
			}
		}
	}
	return routes
}

// lightSender sends the requests from the address the phones know.
func lightSender(ua *sipgo.UserAgent, protocol string, bind netip.Addr, port int, dial func() string) (func(context.Context, sip.Uri, int, int) (int, error), error) {
	options := []sipgo.ClientOption{sipgo.WithClientNAT()}
	if protocol == "udp" {
		options = append(options, sipgo.WithClientConnectionAddr(net.JoinHostPort(bind.String(), strconv.Itoa(port))))
	}
	client, err := sipgo.NewClient(ua, options...)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, to sip.Uri, fresh, saved int) (int, error) {
		waiting := "no"
		if fresh != 0 {
			waiting = "yes"
		}
		mailbox := sip.Uri{User: dial(), Host: bind.String(), Port: port}
		req := sip.NewRequest(sip.NOTIFY, to)
		req.SetTransport(strings.ToUpper(protocol))
		req.SetDestination(net.JoinHostPort(to.Host, strconv.Itoa(to.Port)))
		from := &sip.FromHeader{Address: mailbox, Params: sip.NewParams()}
		from.Params.Add("tag", sip.GenerateTagN(16))
		req.AppendHeader(from)
		req.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: to.User, Host: to.Host}})
		req.AppendHeader(&sip.ContactHeader{Address: mailbox})
		req.AppendHeader(sip.NewHeader("Event", "message-summary"))
		req.AppendHeader(sip.NewHeader("Subscription-State", "terminated"))
		req.AppendHeader(sip.NewHeader("Content-Type", "application/simple-message-summary"))
		req.SetBody(fmt.Appendf(nil, "Messages-Waiting: %s\r\nMessage-Account: %s\r\nVoice-Message: %d/%d (0/0)\r\n", waiting, mailbox.String(), fresh, saved))
		res, err := client.Do(ctx, req)
		if err != nil {
			return 0, err
		}
		return res.StatusCode, nil
	}, nil
}
