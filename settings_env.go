package main

import "os"

// setting reads RINGMEOW_<name>, falling back to the name used before the
// rename (WHATSSIP_<name>) so older settings files and containers keep working.
func setting(name string) string {
	if value, ok := os.LookupEnv("RINGMEOW_" + name); ok && value != "" {
		return value
	}
	return os.Getenv("WHATSSIP_" + name)
}

// containerState is the database path when no data directory is configured
// (the container image). Containers started before the rename keep their
// volume at the old path.
func containerState() string {
	const current, previous = "/var/lib/ringmeow/session.db", "/var/lib/whatssip/session.db"
	if _, err := os.Stat(current); err != nil {
		if _, err := os.Stat(previous); err == nil {
			return previous
		}
	}
	return current
}

// readUpdateResult returns the updater's last message. The 0.1.87-1 updater
// that installs the renamed package still writes it under the old name.
func readUpdateResult() ([]byte, error) {
	data, err := os.ReadFile("/run/ringmeow-update-result")
	if os.IsNotExist(err) {
		return os.ReadFile("/run/whatssip-update-result")
	}
	return data, err
}
