package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCallGateCoordinatesWithUpdater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "call.lock")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	gate, err := newCallGate(path)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.close()
	updater, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer updater.Close()
	if !gate.acquire() {
		t.Fatal("call could not acquire free gate")
	}
	if gate.acquire() {
		t.Fatal("second call acquired slot")
	}
	if err := syscall.Flock(int(updater.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("updater interrupted active call")
	}
	gate.release()
	if err := syscall.Flock(int(updater.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal("updater could not acquire idle gate", err)
	}
	if gate.acquire() {
		t.Fatal("new call accepted during package installation")
	}
	if err := syscall.Flock(int(updater.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if !gate.acquire() {
		t.Fatal("call did not resume after installation lock released")
	}
	gate.release()
}

func TestGroupOfferRingsSharedAndDedicated(t *testing.T) {
	for _, order := range []string{"dedicated", "shared"} {
		t.Run(order, func(t *testing.T) {
			g, err := newCallGate("")
			if err != nil {
				t.Fatal(err)
			}
			shared, dedicated := &registrar{}, &registrar{}
			first, second := dedicated, shared
			if order == "shared" {
				first, second = shared, dedicated
			}
			ctx, claim, finish, ok := g.ring(t.Context(), "group-call", first)
			if !ok {
				t.Fatal("first route failed")
			}
			_, win, end, ok := g.ring(t.Context(), "group-call", second)
			if !ok {
				t.Fatal("second line did not ring")
			}
			if _, _, _, ok := g.ring(t.Context(), "group-call", shared); ok {
				t.Fatal("duplicate shared INVITE")
			}
			if _, _, _, ok := g.ring(t.Context(), "other", &registrar{}); ok {
				t.Fatal("unrelated call admitted")
			}
			if !win() || claim() || ctx.Err() == nil {
				t.Fatal("answer arbitration failed")
			}
			finish()
			if g.acquire() {
				t.Fatal("winner lost update protection")
			}
			end()
			if !g.acquire() {
				t.Fatal("slot stuck")
			}
			g.release()
		})
	}
}

func TestConcurrentGroupAnswer(t *testing.T) {
	gate, err := newCallGate("")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		win  func() bool
		done func()
		ok   bool
	}
	ready := make(chan result, 2)
	for range 2 {
		go func() {
			_, win, done, ok := gate.ring(t.Context(), "simultaneous", &registrar{})
			ready <- result{win, done, ok}
		}()
	}
	a, b := <-ready, <-ready
	if !a.ok || !b.ok {
		t.Fatal("one route missed offer")
	}
	defer a.done()
	defer b.done()
	won := make(chan bool, 2)
	go func() { won <- a.win() }()
	go func() { won <- b.win() }()
	first, second := <-won, <-won
	if first == second {
		t.Fatal("expected one winner")
	}
}
