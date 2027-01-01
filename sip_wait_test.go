package main

import (
	"context"
	"testing"
	"time"
)

func TestWaitForLocalAddressAlreadyPresent(t *testing.T) {
	if !waitForLocalAddress(context.Background(), time.Second, time.Millisecond, func() bool { return true }) {
		t.Fatal("expected true when the address is already present")
	}
}

func TestWaitForLocalAddressBecomesPresent(t *testing.T) {
	calls := 0
	present := func() bool {
		calls++
		return calls >= 3 // missing twice, then up (the cold-boot race)
	}
	if !waitForLocalAddress(context.Background(), time.Second, time.Millisecond, present) {
		t.Fatal("expected true once the address appears within the window")
	}
}

func TestWaitForLocalAddressTimesOut(t *testing.T) {
	if waitForLocalAddress(context.Background(), 20*time.Millisecond, time.Millisecond, func() bool { return false }) {
		t.Fatal("expected false when the address never appears")
	}
}

func TestWaitForLocalAddressContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitForLocalAddress(ctx, time.Second, time.Millisecond, func() bool { return false }) {
		t.Fatal("expected false when the context is cancelled")
	}
}

func TestWatchForLocalAddressRestartsWhenPresent(t *testing.T) {
	calls := 0
	present := func() bool {
		calls++
		return calls >= 2 // missing once, then comes back
	}
	restarted := make(chan struct{}, 1)
	go watchForLocalAddress(context.Background(), time.Millisecond, present, func() { restarted <- struct{}{} })
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected a restart once the address comes back")
	}
}

func TestWatchForLocalAddressStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		watchForLocalAddress(ctx, time.Millisecond, func() bool { return false }, func() {
			t.Error("restart must not be called after the context is cancelled")
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not stop when the context was cancelled")
	}
}
