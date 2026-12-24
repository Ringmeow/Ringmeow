package main

import (
	"net"
	"testing"
	"time"
)

func TestListenRetryingWaitsForABusyPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := busy.Addr().String()
	go func() {
		time.Sleep(300 * time.Millisecond)
		busy.Close()
	}()
	listener, err := listenRetrying(t.Context(), address, 20, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("the port freed after 300 ms was not taken: %v", err)
	}
	listener.Close()
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	start := time.Now()
	if _, err := listenRetrying(t.Context(), held.Addr().String(), 3, 10*time.Millisecond); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("a port that stays busy must fail after the tries: %v", err)
	}
}
