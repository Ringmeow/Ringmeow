package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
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

// A worker frees the line early and again when it returns. The second time
// must not free the line of a call that came in between.
func TestFreeingTheLineTwice(t *testing.T) {
	gate, err := newCallGate("")
	if err != nil {
		t.Fatal(err)
	}
	line := &registrar{}
	_, _, first, ok := gate.ring(t.Context(), "", line)
	if !ok {
		t.Fatal("the first call was refused")
	}
	first()
	ctx, _, second, ok := gate.ring(t.Context(), "", line)
	if !ok {
		t.Fatal("the line was not free after the first call")
	}
	first()
	if ctx.Err() != nil {
		t.Fatal("freeing the first call twice stopped the second")
	}
	if _, _, _, ok := gate.ring(t.Context(), "", &registrar{}); ok {
		t.Fatal("freeing the first call twice freed the second call's line")
	}
	second()
	if _, _, _, ok := gate.ring(t.Context(), "", line); !ok {
		t.Fatal("the line was not free after the second call")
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

// A "ringing" webhook for one line is never queued after another line has
// answered the same call: the check and the queueing happen under the gate's
// lock, which answering also takes. Raced many times, under -race in CI.
func TestRingingIsNeverQueuedAfterAnotherLineAnswers(t *testing.T) {
	for range 500 {
		gate := &callGate{slot: make(chan struct{}, 1)}
		first, second := &registrar{}, &registrar{}
		ringFirst, _, doneFirst, ok := gate.ring(t.Context(), "group-call", first)
		if !ok {
			t.Fatal("first line did not ring")
		}
		_, answerSecond, doneSecond, ok := gate.ring(t.Context(), "group-call", second)
		if !ok {
			t.Fatal("second line did not ring")
		}
		var queuedAfterAnswer, queued atomic.Bool
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			answerSecond()
		}()
		go func() {
			defer wg.Done()
			<-start
			gate.whileRinging(ringFirst, func() {
				queued.Store(true)
				if gate.answered || ringFirst.Err() != nil { // gate.mu is held here
					queuedAfterAnswer.Store(true)
				}
			})
		}()
		close(start)
		wg.Wait()
		if queuedAfterAnswer.Load() {
			t.Fatal("ringing was queued after another line answered")
		}
		// After the answer, the first line never queues ringing.
		if gate.whileRinging(ringFirst, func() { t.Fatal("queued ringing for a line that stopped") }) {
			t.Fatal("whileRinging reported ringing after another line answered")
		}
		_ = queued.Load()
		doneFirst()
		doneSecond()
	}
	// A line that is still ringing, with nobody answered, queues ringing.
	gate := &callGate{slot: make(chan struct{}, 1)}
	ring, _, done, _ := gate.ring(t.Context(), "", &registrar{})
	defer done()
	ran := false
	if !gate.whileRinging(ring, func() { ran = true }) || !ran {
		t.Fatal("a ringing line did not queue ringing")
	}
}

// The caller hanging up cancels the line's own context, not the gate's, so
// the Ringing callback must check it too (CodeRabbit, PR #18). forward needs
// a real WhatsApp call, so this checks the source.
func TestRingingIsNeverQueuedAfterTheCallerHangsUp(t *testing.T) {
	source, err := os.ReadFile("bridge.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`stillRinging\(func\(\) \{\s+if ctx\.Err\(\) == nil \{\s+b\.event\(webhookRinging, id, identity\)`).Match(source) {
		t.Fatal("bridge.go: Ringing must only be queued while the line's own context is live, inside the call gate's check")
	}
}
