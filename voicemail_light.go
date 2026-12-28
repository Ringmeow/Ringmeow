package main

import (
	"context"
	"fmt"
	"log"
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
	lightRepeat = 5 * time.Minute // a phone that was restarted has forgotten
)

type lightLine struct {
	phone string // where and as whom the phone is signed in
	fresh int
	saved int
	sent  time.Time
	deaf  bool // it answered that it does not know this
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

// check tells each phone what changed since the last time.
func (l *messageLights) check(ctx context.Context, now time.Time) {
	on := l.box.on() && !l.box.settings.Load().PhoneOff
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
	for route := range l.lines {
		if _, still := routes[route]; !still {
			delete(l.lines, route)
		}
	}
	for route, accounts := range routes {
		target, online := route.target()
		if !online {
			delete(l.lines, route) // told again when it is back
			continue
		}
		last, known := l.lines[route]
		if !on && last.fresh == 0 {
			delete(l.lines, route)
			continue
		}
		next := lightLine{phone: target.String(), sent: now}
		for _, message := range messages {
			if slices.Contains(accounts, message.Account) {
				if message.Heard {
					next.saved++
				} else {
					next.fresh++
				}
			}
		}
		if known && last.phone == next.phone && (last.deaf || last.fresh == next.fresh && last.saved == next.saved && now.Sub(last.sent) < lightRepeat) {
			continue
		}
		sending, cancel := context.WithTimeout(ctx, 4*time.Second)
		code, err := l.notify(sending, target, next.fresh, next.saved)
		cancel()
		if err != nil || code >= 500 {
			next.sent = now.Add(30*time.Second - lightRepeat) // try again soon, but not at once
		} else if code >= 300 {
			next.deaf = true
			log.Printf("The phone at %s does not support the message light.", target.Host)
		}
		if l.lines == nil {
			l.lines = make(map[*registrar]lightLine)
		}
		l.lines[route] = next
	}
}

// lineAccounts is which linked accounts ring on each line.
func lineAccounts(passwords *adminPasswords, accounts *whatsappAccounts, shared *registrar) map[*registrar][]string {
	state := passwords.forCall()
	routes := make(map[*registrar][]string)
	for _, account := range accounts.list() {
		if identity := account.sipIdentity(); identity != "" {
			route, _ := state.accountRoute(identity, shared)
			routes[route] = append(routes[route], identity)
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
