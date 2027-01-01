package main

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"
)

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

func TestAwaitBindAddressAlreadyUp(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/24"), nil })
	bind := netip.MustParseAddr("192.168.0.111")
	got, err := awaitBindAddress(context.Background(), &sipDevices{Bind: bind.String()}, bind, time.Second, time.Millisecond)
	if err != nil || got != bind {
		t.Fatalf("expected %v with no error, got %v / %v", bind, got, err)
	}
}

func TestAwaitBindAddressBecomesUp(t *testing.T) {
	withSubnet(t, flippingSubnet(2, "192.168.0.0/24")) // down twice, then up
	bind := netip.MustParseAddr("192.168.0.111")
	got, err := awaitBindAddress(context.Background(), &sipDevices{Bind: bind.String()}, bind, time.Second, time.Millisecond)
	if err != nil || got != bind {
		t.Fatalf("expected the address to come up, got %v / %v", got, err)
	}
}

func TestAwaitBindAddressTimesOut(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.Prefix{}, errors.New("not up") })
	bind := netip.MustParseAddr("192.168.0.111")
	if _, err := awaitBindAddress(context.Background(), &sipDevices{Bind: bind.String()}, bind, 20*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("expected an error when the address never comes up")
	}
}

func TestAwaitBindAddressContextCancelled(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.Prefix{}, errors.New("not up") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bind := netip.MustParseAddr("192.168.0.111")
	if _, err := awaitBindAddress(ctx, &sipDevices{Bind: bind.String()}, bind, time.Second, time.Millisecond); err == nil {
		t.Fatal("expected an error when the context is cancelled")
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

// Address present straight away on a normal /24: SIP starts normally.
func TestChooseSIPBindingNormalSubnet(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("192.168.0.0/24"), nil })
	bind := netip.MustParseAddr("192.168.0.111")
	devices := &sipDevices{Home: true, Bind: bind.String(), Default: "192.168.0.86"}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if choice.recovery || choice.addressMissing {
		t.Fatalf("expected a normal start, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
	if choice.bind != bind || choice.homeNetwork.Bits() != 24 {
		t.Fatalf("expected bind %v on a /24, got %v / %v", bind, choice.bind, choice.homeNetwork)
	}
}

// Codex regression: the bind fails once, then the address comes up on a normal
// /24. The one-failure race must still end in a normal start, not a stale error.
func TestChooseSIPBindingOneFailureThenNormal(t *testing.T) {
	withSubnet(t, flippingSubnet(1, "192.168.0.0/24"))
	bind := netip.MustParseAddr("192.168.0.111")
	devices := &sipDevices{Home: true, Bind: bind.String(), Default: "192.168.0.86"}
	choice, err := chooseSIPBinding(context.Background(), devices, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("a one-failure race must not be a hard error: %v", err)
	}
	if choice.recovery || choice.addressMissing {
		t.Fatalf("expected a normal start after the address came up, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
	if choice.bind != bind {
		t.Fatalf("expected bind %v, got %v", bind, choice.bind)
	}
}

// Address present but on a prefix too broad to use (/8): pause SIP in recovery
// WITHOUT arming the watcher, so it is never restarted into a loop.
func TestChooseSIPBindingInvalidPrefixPausesWithoutWatcher(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.MustParsePrefix("10.0.0.0/8"), nil })
	bind := netip.MustParseAddr("10.0.0.5")
	choice, err := chooseSIPBinding(context.Background(), &sipDevices{Home: true, Bind: bind.String()}, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("an unusable prefix must not be a hard error (it would loop): %v", err)
	}
	if !choice.recovery || choice.addressMissing {
		t.Fatalf("expected prefix-mismatch recovery without the watcher, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
	if !choice.bind.IsLoopback() {
		t.Fatalf("expected recovery to bind loopback, got %v", choice.bind)
	}
}

// Codex regression: the bind fails once, then the address returns but on an
// unusable /8. Must end in recovery without the watcher — not a stale error.
func TestChooseSIPBindingOneFailureThenInvalidPrefix(t *testing.T) {
	withSubnet(t, flippingSubnet(1, "10.0.0.0/8"))
	bind := netip.MustParseAddr("10.0.0.5")
	choice, err := chooseSIPBinding(context.Background(), &sipDevices{Home: true, Bind: bind.String()}, bind, netip.Addr{}, "", true, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !choice.recovery || choice.addressMissing {
		t.Fatalf("expected prefix-mismatch recovery without the watcher, got recovery=%v addressMissing=%v", choice.recovery, choice.addressMissing)
	}
}

// Address never comes back within the window: pause SIP AND arm the watcher so
// it recovers on its own once the address returns.
func TestChooseSIPBindingStaysMissingArmsWatcher(t *testing.T) {
	withSubnet(t, func(netip.Addr) (netip.Prefix, error) { return netip.Prefix{}, errors.New("address not up") })
	bind := netip.MustParseAddr("192.168.0.111")
	choice, err := chooseSIPBinding(context.Background(), &sipDevices{Home: true, Bind: bind.String()}, bind, netip.Addr{}, "", true, 20*time.Millisecond, time.Millisecond)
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
