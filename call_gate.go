package main

import (
	"context"
	"errors"
	"os"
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
	if g.lock != nil && syscall.Flock(int(g.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		<-g.slot
		return false
	}
	return true
}

// busy reports, without waiting, whether a call is ringing or in progress.
func (g *callGate) busy() bool { return len(g.slot) > 0 }

func (g *callGate) release() {
	if g.lock != nil {
		_ = syscall.Flock(int(g.lock.Fd()), syscall.LOCK_UN)
	}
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
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ringing) == 0 {
		if !g.acquire() {
			return nil, nil, nil, false
		}
		g.group, g.answered = group, false
		g.ringing = make(map[*registrar]context.CancelFunc)
	} else if group == "" || group != g.group || g.answered || g.ringing[route] != nil {
		return nil, nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	g.ringing[route] = cancel
	answer := func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.answered || ctx.Err() != nil {
			return false
		}
		g.answered = true
		for line, stop := range g.ringing {
			if line != route {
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
		delete(g.ringing, route)
		if len(g.ringing) == 0 {
			g.release()
		}
	})
	return ctx, answer, done, true
}
