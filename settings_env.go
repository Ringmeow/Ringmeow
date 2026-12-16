package main

import "os"

// setting reads the RINGMEOW_<name> setting.
func setting(name string) string {
	return os.Getenv("RINGMEOW_" + name)
}

// containerState is the database path when no data directory is configured
// (the container image).
func containerState() string {
	return "/var/lib/ringmeow/session.db"
}

// readUpdateResult returns the updater's last message.
func readUpdateResult() ([]byte, error) {
	return os.ReadFile("/run/ringmeow-update-result")
}
