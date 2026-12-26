package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/polymorfa/hypermeow/store"
)

// TestMain keeps the test suite offline: the WhatsApp version check would
// otherwise contact WhatsApp's servers when a test starts the service.
func TestMain(m *testing.M) {
	latestWhatsAppVersion = func(context.Context, *http.Client) (*store.WAVersionContainer, error) {
		return nil, errors.New("WhatsApp is not contacted in tests")
	}
	// The admin password hash's full memory (32 MiB) is for real logins;
	// the tests make hundreds of them.
	adminArgon2Memory = 64
	os.Exit(m.Run())
}
