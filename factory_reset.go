package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A factory reset puts a Debian installation back to the welcome screen. The
// Dashboard only leaves a marker and restarts: nothing is open any more when
// the files go. The marker goes last, so a power cut only makes the next
// start do it again.
const resetMarker = ".reset"

func activateReset(secrets, config, state string) error {
	if _, err := os.Lstat(state + resetMarker); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, step := range resetSteps(secrets, config, state) {
		if err := step(); err != nil {
			return err
		}
	}
	log.Print("Ringmeow was reset. Open the Dashboard to set it up again.")
	return nil
}

// resetSteps empties the folders for data, settings and passwords, which on
// Debian hold nothing but Ringmeow's own files, so that no copy from an
// earlier restore or unfinished backup is missed. The certificate, the
// update schedule and Debian itself stay as they are.
func resetSteps(secrets, config, state string) []func() error {
	return []func() error{
		func() error { return emptyFolder(filepath.Dir(state), filepath.Base(state)+resetMarker) },
		func() error { return emptyFolder(config, "") },
		// The start-up needs a key, so the old one is replaced, not removed.
		func() error { return emptyFolder(secrets, "session-key") },
		func() error { return newSessionKey(secrets) },
		func() error { return os.Remove(state + resetMarker) },
		func() error { return syncFolder(filepath.Dir(state)) },
	}
}

func emptyFolder(folder, keep string) error {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == keep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(folder, entry.Name())); err != nil {
			return err
		}
	}
	return syncFolder(folder)
}

func newSessionKey(secrets string) error {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	file, err := os.CreateTemp(secrets, ".session-key.") // readable by Ringmeow only
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(hex.EncodeToString(raw) + "\n")
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(file.Name(), filepath.Join(secrets, "session-key")) // #nosec G703 -- Ringmeow's own data folder, set by the service
	}
	if err != nil {
		return err
	}
	return syncFolder(secrets)
}

func syncFolder(folder string) error {
	f, err := os.Open(folder) // #nosec G304 G703 -- one of Ringmeow's own folders, set by the service
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// syncResetFolder is replaced by tests.
var syncResetFolder = syncFolder

// startReset leaves the marker. If it is not certain to be on the disk it is
// taken back, and pending says that this is not certain either.
func startReset(state string, sync func(string) error) (started, pending bool) {
	if saveAdminFile(state+resetMarker, time.Now().UTC()) == nil && sync(filepath.Dir(state)) == nil {
		return true, false
	}
	switch err := os.Remove(state + resetMarker); {
	case errors.Is(err, fs.ErrNotExist): // it never got there
		return false, false
	case err != nil:
		return false, true
	}
	return false, sync(filepath.Dir(state)) != nil
}

// registerReset adds the reset to the Dashboard. logout unlinks the WhatsApp
// accounts, as far as WhatsApp can be reached.
func registerReset(mux *http.ServeMux, connection dashboardConnection, passwords *adminPasswords, logout func(context.Context), restart func(), render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	mux.HandleFunc("POST /factory-reset", func(w http.ResponseWriter, r *http.Request) {
		backup := connection.backup
		if !connection.localAdmin || backup == nil || restart == nil {
			render(w, r, http.StatusServiceUnavailable, "A factory reset is not available here.", false)
			return
		}
		if !passwords.snapshot().matchesAdmin(r.PostForm.Get("password")) {
			render(w, r, http.StatusBadRequest, "The current admin password is incorrect. Nothing was changed.", false)
			return
		}
		if r.PostForm.Get("confirmation") != "RESET" {
			render(w, r, http.StatusBadRequest, "Cancelled. Type RESET exactly to confirm.", false)
			return
		}
		if !backup.mu.TryLock() {
			render(w, r, http.StatusConflict, "A backup or restore is in progress. Try again when it has finished.", false)
			return
		}
		// On the disk before anything is logged out, also if the power fails.
		started, pending := startReset(backup.state, syncResetFolder)
		if pending {
			// backup.mu stays locked, so nothing is backed up or restored on a
			// disk in this state, and the page does not offer a backup either.
			backup.resetUncertain.Store(true)
			// The whole path: the command is typed in another folder than the one
			// Ringmeow was started in.
			state := backup.state
			if whole, err := filepath.Abs(state); err == nil {
				state = whole
			}
			marker := shellQuoted(state + resetMarker)
			log.Print("The disk has a problem: it is not certain whether the factory reset is cancelled. The next start of Ringmeow may delete everything. To cancel it: sudo rm -f " + marker + " && sync")
			render(w, r, http.StatusInternalServerError, "The disk has a problem, so it is not certain whether the reset is cancelled. Do not restart Ringmeow or the server yet: that could delete everything. On the server, first copy the folder "+filepath.Dir(filepath.Dir(state))+" to another disk. Then cancel the reset with: sudo rm -f "+marker+" && sync. If that shows no error, restart Ringmeow. If it does, the disk needs attention first.", false)
			return
		}
		if !started {
			backup.mu.Unlock()
			log.Print("Could not start the factory reset")
			render(w, r, http.StatusInternalServerError, "The reset could not be started. Nothing was changed.", false)
			return
		}
		// backup.mu stays locked: Ringmeow restarts, and nothing may be backed
		// up or restored before that.
		log.Print("Ringmeow is being reset from the Dashboard.")
		// The marker is saved, so this goes on if the browser goes away.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 8*time.Second)
		logout(ctx)
		cancel()
		render(w, r, http.StatusAccepted, "Ringmeow is being reset. In about a minute, open the address below and choose a new admin password. Until you do, anyone on your home network could choose it. On each mobile, also look in WhatsApp under Linked devices, and log Ringmeow out if it is still listed.", false, resetAddress(r, connection))
		time.AfterFunc(400*time.Millisecond, restart)
	})
}

// resetAddress is where the Dashboard will be: the ports go back to those
// the installation started with.
func resetAddress(r *http.Request, connection dashboardConnection) string {
	port := setting("WEB_PORT")
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		port = "8443"
	}
	host := (&url.URL{Host: r.Host}).Hostname()
	if connection.lanAddress.IsValid() && net.ParseIP(host) == nil && host != "localhost" {
		host = connection.lanAddress.String() // a name may lead to the old port
	}
	address := url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/"}
	if r.TLS != nil {
		address.Scheme = "https"
	}
	return address.String()
}

// logoutEverywhere unlinks every account from WhatsApp at the same time.
func (a *whatsappAccounts) logoutEverywhere(ctx context.Context) {
	if a == nil {
		return
	}
	var wait sync.WaitGroup
	for _, account := range a.list() {
		if account.client == nil || !account.client.IsLoggedIn() {
			continue
		}
		wait.Go(func() {
			if err := account.client.Logout(ctx); err != nil {
				log.Print("A WhatsApp account could not be logged out for the reset.")
			}
		})
	}
	wait.Wait()
}

// shellQuoted writes a path so that it can be pasted into a command as it is.
// The usual folders need no quotes; one chosen by the owner may.
func shellQuoted(path string) string {
	for _, c := range path {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-", c)) {
			return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
		}
	}
	return path
}
