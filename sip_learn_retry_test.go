package main

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ChatGPT, 1.0.17 review: overlapping close failures must not start more
// than one retry worker, and the worker stops once the firewall closes.
func TestAddPhoneCloseRetriesWithOneWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls, failing atomic.Int32
	failing.Store(1)
	var mu sync.Mutex
	inFlight, most := 0, 0
	state := &sipNetworkState{ctx: ctx, shared: &registrar{}, access: &sipAccess{}, retryFirst: time.Millisecond}
	state.setRuntime(func(netip.Addr, []netip.Addr, netip.Prefix) error {
		calls.Add(1)
		mu.Lock()
		inFlight++
		most = max(most, inFlight)
		mu.Unlock()
		defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		if failing.Load() == 1 {
			return errors.New("firewall busy")
		}
		return nil
	})
	for range 5 {
		state.addPhoneChanged(false) // five overlapping close failures
	}
	if !state.closeRetrying.Load() {
		t.Fatal("no retry worker after a failed close")
	}
	time.Sleep(50 * time.Millisecond)
	failing.Store(0)
	deadline := time.Now().Add(5 * time.Second)
	for state.closeRetrying.Load() {
		if time.Now().After(deadline) {
			t.Fatal("retry worker did not stop after the firewall closed")
		}
		time.Sleep(time.Millisecond)
	}
	before := calls.Load()
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != before {
		t.Fatal("still retrying after success")
	}
	if most != 1 {
		t.Fatalf("%d firewall updates ran at once", most)
	}
	// A later failure starts a new worker, which stops when Ringmeow stops.
	failing.Store(1)
	state.addPhoneChanged(false)
	if !state.closeRetrying.Load() {
		t.Fatal("no worker for a later failure")
	}
	cancel()
	for deadline = time.Now().Add(5 * time.Second); state.closeRetrying.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("retry worker did not stop when Ringmeow stopped")
		}
	}
}

// Codex, 1.0.17 re-review: a close that fails just as the worker finishes
// (after its last try, before it clears its flag) can't start a worker of its
// own, so the finishing worker must try once more. Many failures at once
// still start only one worker.
func TestAddPhoneCloseRetryHandoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	var state *sipNetworkState
	state = &sipNetworkState{ctx: ctx, shared: &registrar{}, access: &sipAccess{}, retryFirst: time.Millisecond}
	state.setRuntime(func(netip.Addr, []netip.Addr, netip.Prefix) error {
		switch calls.Add(1) {
		case 1:
			return errors.New("firewall busy") // the first close fails
		case 2:
			// The worker's try succeeds, but another close failed meanwhile and
			// found the worker still running, as addPhoneChanged records it.
			state.closeAgain.Store(true)
			return nil
		}
		return nil
	})
	state.addPhoneChanged(false)
	deadline := time.Now().Add(5 * time.Second)
	for state.closeRetrying.Load() || calls.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("finishing worker did not try again for the late failure (%d tries)", calls.Load())
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if n := calls.Load(); n != 3 {
		t.Fatalf("%d firewall updates, want 3", n)
	}

	// Twenty failures at the same moment: one worker, counted while it runs.
	var most atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	var busy *sipNetworkState
	busy = &sipNetworkState{ctx: ctx, shared: &registrar{}, access: &sipAccess{}, retryFirst: time.Millisecond}
	busy.setRuntime(func(netip.Addr, []netip.Addr, netip.Prefix) error {
		if n := busy.retryWorkers.Load(); n > most.Load() {
			most.Store(n)
		}
		if failing.Load() {
			return errors.New("firewall busy")
		}
		return nil
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { busy.addPhoneChanged(false) })
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	failing.Store(false)
	for deadline = time.Now().Add(5 * time.Second); busy.closeRetrying.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("worker did not stop")
		}
	}
	if busy.retryWorkers.Load() != 0 {
		t.Fatal("worker still counted after stopping")
	}
	if most.Load() != 1 {
		t.Fatalf("%d retry workers ran at once, want 1", most.Load())
	}
}
