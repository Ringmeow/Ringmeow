package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A call must never wait for a settings save, however slow the disk is.
// The save is held up by keeping the database's only connection busy.
func TestACallNeverWaitsForASave(t *testing.T) {
	db, err := openSessionDB(filepath.Join(t.TempDir(), "state.db"), strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	p, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for the call wait test", "shared SIP password for wait test")
	if err != nil {
		t.Fatal(err)
	}
	callers, err := openCallerLists(t.Context(), db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := callers.change("", &caller{Phone: "+447700900111", Username: "Mum"}); err != nil {
		t.Fatal(err)
	}
	shared := &registrar{user: "6001"}
	p.initializeRoutes(shared)
	account := "447700900100@s.whatsapp.net"
	if err := p.saveDND(t.Context(), allAccountsDND, dndSchedule{Zone: "UTC", Manual: true}); err != nil {
		t.Fatal(err)
	}

	busy, err := db.Conn(t.Context()) // the disk is busy
	if err != nil {
		t.Fatal(err)
	}
	saves := make(chan error, 2)
	go func() { saves <- p.setSharedLineEnabled(context.WithoutCancel(t.Context()), shared, true) }()
	go func() { saves <- callers.change("", &caller{Phone: "+447700900222", Username: "Vet"}) }()
	for p.mu.TryRLock() { // until the save holds the settings
		p.mu.RUnlock()
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		state := p.forCall()
		if state.values.silenceReason(account, time.Now()) == "" || !state.values.SharedSIPDisabled {
			t.Error("the settings from before the save were not used")
		}
		if route, _ := state.accountRoute(account, shared); route != shared {
			t.Error("the line was not found")
		} else if _, ready := route.target(); ready {
			t.Error("no phone has logged in")
		}
		if state.outgoingRegistrar("6001", shared) != shared {
			t.Error("the phone's login was not found")
		}
		if entry, ok := callers.lookup("447700900111@s.whatsapp.net"); !ok || entry.Username != "Mum" || callers.invalidFile() || callers.blocked.invalidFile() {
			t.Error("the caller lists were not read")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("a call waited for a save")
	}
	busy.Close()
	for range 2 {
		if err := <-saves; err != nil {
			t.Fatal(err)
		}
	}
	if p.forCall().values.SharedSIPDisabled {
		t.Fatal("the saved setting does not reach the next call")
	}
	if _, ok := callers.lookup("447700900222@s.whatsapp.net"); !ok {
		t.Fatal("the saved caller does not reach the next call")
	}
}
