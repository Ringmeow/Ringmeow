package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"syscall"
)

// The in-process slot permits one bridge call. Debian additionally shares an
// advisory lock with the privileged updater, so an active/ringing call cannot
// race a verified package installation.
type callGate struct {
	slot     chan struct{}
	mu       sync.Mutex
	group    string
	ringing  map[*registrar]context.CancelFunc
	answered bool
	lock     *os.File
	holdMu   sync.Mutex
	atOnce   int // the most lines that ring for WhatsApp calls; 0 is no limit
	holds    int // calls, also between phones, that keep updates waiting
}

func newCallGate(path string) (*callGate, error) {
	gate := &callGate{slot: make(chan struct{}, 1)}
	if path == "" {
		return gate, nil
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("could not open the call/update coordination lock")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("invalid call/update coordination lock")
	}
	gate.lock = file
	return gate, nil
}

func (g *callGate) acquire() bool {
	select {
	case g.slot <- struct{}{}:
	default:
		return false
	}
	if !g.hold() {
		<-g.slot
		return false
	}
	return true
}

// hold keeps the updater waiting until letGo, for a call that does not take
// the slot. It reports false while an update is being installed.
func (g *callGate) hold() bool {
	g.holdMu.Lock()
	defer g.holdMu.Unlock()
	if g.holds == 0 && g.lock != nil && syscall.Flock(int(g.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	g.holds++
	return true
}

func (g *callGate) letGo() {
	g.holdMu.Lock()
	defer g.holdMu.Unlock()
	if g.holds--; g.holds == 0 && g.lock != nil {
		_ = syscall.Flock(int(g.lock.Fd()), syscall.LOCK_UN)
	}
}

// busy reports, without waiting, whether a call is ringing or in progress.
func (g *callGate) busy() bool { return len(g.slot) > 0 }

func (g *callGate) release() {
	g.letGo()
	<-g.slot
}

func (g *callGate) close() {
	if g.lock != nil {
		_ = g.lock.Close()
	}
}

// whileRinging runs fn, which must not wait for anything, only if the leg
// whose context is ctx still rings: no line has answered the call and the
// leg has not been stopped. It holds g.mu, which answering also holds, so
// nothing fn does (such as queueing a "ringing" webhook) can come after
// another line has answered.
func (g *callGate) whileRinging(ctx context.Context, fn func()) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.answered || ctx.Err() != nil {
		return false
	}
	fn()
	return true
}

// Multiple linked accounts may receive the same group offer. Ring each eligible
// line once while retaining one update lock and one two-way audio bridge.
func (g *callGate) ring(parent context.Context, group string, route *registrar) (context.Context, func() bool, func(), bool) {
	ctx, answer, done, lines := g.ringLines(parent, group, []*registrar{route})
	return ctx, answer, done, len(lines) != 0
}

// ringLines is ring for several lines of one account. It returns those that do
// not ring for this group call already, through another account; none means the
// call cannot ring.
func (g *callGate) ringLines(parent context.Context, group string, routes []*registrar) (context.Context, func() bool, func(), []*registrar) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ringing) == 0 {
		if !g.acquire() {
			return nil, nil, nil, nil
		}
		g.group, g.answered = group, false
		g.ringing = make(map[*registrar]context.CancelFunc)
	} else if group == "" || group != g.group || g.answered {
		return nil, nil, nil, nil
	}
	var lines []*registrar
	for _, route := range routes {
		if g.atOnce > 0 && len(g.ringing)+len(lines) >= g.atOnce {
			break
		}
		if g.ringing[route] == nil && !slices.Contains(lines, route) {
			lines = append(lines, route)
		}
	}
	if len(lines) == 0 {
		if len(g.ringing) == 0 { // no line at all: give the slot back
			g.release()
		}
		return nil, nil, nil, nil
	}
	ctx, cancel := context.WithCancel(parent)
	for _, line := range lines {
		g.ringing[line] = cancel
	}
	answer := func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.answered || ctx.Err() != nil {
			return false
		}
		g.answered = true
		for line, stop := range g.ringing {
			if !slices.Contains(lines, line) {
				stop()
			}
		}
		return true
	}
	// Once only: a second release could free another call's slot.
	done := sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		cancel()
		for _, line := range lines {
			delete(g.ringing, line)
		}
		if len(g.ringing) == 0 {
			g.release()
		}
	})
	return ctx, answer, done, lines
}
