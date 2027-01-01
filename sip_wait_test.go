package main

import (
	"context"
	"errors"
	"net/netip"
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

// flippingSubnet fakes sipSubnet: it errors (address not up on an interface) for
// the first failCalls calls, then reports the address present on prefix.
func flippingSubnet(failCalls int, prefix string) func(netip.Addr) (netip.Prefix, error) {
	n := 0
	return func(netip.Addr) (netip.Prefix, error) {
		n++
		if n <= failCalls {
			return netip.Prefix{}, errors.New("address not up yet")
		}
		return netip.MustParsePrefix(prefix), nil
	}
}

func withSubnet(t *testing.T, fn func(netip.Addr) (netip.Prefix, error)) {
	t.Helper()
	old := sipSubnet
	t.Cleanup(func() { sipSubnet = old })
	sipSubnet = fn
}

// A cold boot where the saved address is present straight away on a normal /24:
// SIP starts normally, no recovery, no watcher.
func TestChooseSIPBindingNormalSubnet(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/24"), nil })
	bind := netip.MustParseAddr("192.168.0.111")
	devices := &sipDevices{Home: true, Bind: bind.String(), Default: "192.168.0.86"}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if choice.recovery || choice.addressMissing {
		t.Fatalf("expected normal start, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
	if choice.bind != bind {
		t.Fatalf("expected bind %v, got %v", bind, choice.bind)
	}
	if choice.homeNetwork.Bits() != 24 {
		t.Fatalf("expected a /24 home network, got %v", choice.homeNetwork)
	}
}

// The saved address is present but on a prefix too broad to use (a /8). SIP must
// pause in recovery WITHOUT arming the watcher (addressMissing false), so it is
// never restarted into a loop. This is the case both reviewers flagged.
func TestChooseSIPBindingInvalidPrefixPausesWithoutWatcher(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("10.0.0.0/8"), nil })
	bind := netip.MustParseAddr("10.0.0.5")
	devices := &sipDevices{Home: true, Bind: bind.String()}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("invalid prefix must not be a hard error (it would loop): %v", err)
	}
	if !choice.recovery {
		t.Fatal("expected SIP paused (recovery) on an unusable prefix")
	}
	if choice.addressMissing {
		t.Fatal("must NOT arm the watcher for a prefix mismatch (would restart-loop)")
	}
	if !choice.bind.IsLoopback() {
		t.Fatalf("expected recovery to bind loopback, got %v", choice.bind)
	}
}

// Delayed return with an invalid prefix: the address is missing at first (cold
// boot), Ringmeow waits, it comes back but on an unusable /8. It must end in
// recovery without the watcher — not missing-address, and not a hard error.
func TestChooseSIPBindingDelayedReturnInvalidPrefix(t *testing.T) {
	withSubnet(t, flippingSubnet(2, "10.0.0.0/8")) // bindAddress + the missing check fail, then present on /8
	bind := netip.MustParseAddr("10.0.0.5")
	devices := &sipDevices{Home: true, Bind: bind.String()}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !choice.recovery || choice.addressMissing {
		t.Fatalf("expected prefix-mismatch recovery without the watcher, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
}

// The saved address never comes back within the window: SIP pauses AND arms the
// watcher so it recovers on its own once the address returns.
func TestChooseSIPBindingStaysMissingArmsWatcher(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.Prefix{}, errors.New("address not up") })
	bind := netip.MustParseAddr("192.168.0.111")
	devices := &sipDevices{Home: true, Bind: bind.String()}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, 20*time.Millisecond, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !choice.recovery || !choice.addressMissing {
		t.Fatalf("expected missing-address recovery with the watcher armed, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
	if !choice.bind.IsLoopback() {
		t.Fatalf("expected recovery to bind loopback, got %v", choice.bind)
	}
}
