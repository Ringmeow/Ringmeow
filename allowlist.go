package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// maxInvalidListCopy is the largest invalid caller list file Ringmeow keeps a
// copy of before replacing it.
const maxInvalidListCopy = 1 << 20

type caller struct {
	Important bool   `json:"important,omitempty"`
	LID       string `json:"lid"`
	Phone     string `json:"phone"`
	Username  string `json:"username"`
}

var callerName = regexp.MustCompile(`^[\p{L}\p{M}\p{N} ._'’‐-]{1,40}$`)
var phoneNumber = regexp.MustCompile(`^[1-9][0-9]{2,14}$`)

func loadAllowList(path string) (map[string]caller, error) {
	// O_NONBLOCK: opening a pipe or device left in place of the list must not
	// hang Ringmeow. Only an ordinary file is read.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return map[string]caller{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, errors.New("not an ordinary file")
	}
	decoder := json.NewDecoder(io.LimitReader(file, 65537))
	decoder.DisallowUnknownFields()
	var configured []caller
	if err = decoder.Decode(&configured); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("unexpected allow list content")
	}
	return indexCallers(configured)
}

func indexCallers(configured []caller) (map[string]caller, error) {
	entries := map[string]caller{}
	if len(configured) > 250 {
		return nil, errors.New("Each list supports up to 250 callers.")
	}
	for _, entry := range configured {
		if (entry.LID == "" && entry.Phone == "") || (entry.LID != "" && !digits.MatchString(entry.LID)) ||
			(entry.Phone != "" && (!strings.HasPrefix(entry.Phone, "+") || !phoneNumber.MatchString(entry.Phone[1:]))) {
			return nil, errors.New("Enter an international phone number or numeric WhatsApp LID.")
		}
		if entry.Username != "" && !callerName.MatchString(entry.Username) {
			return nil, errors.New("Use up to 40 characters for the caller name. Spaces, letters, numbers, apostrophes, hyphens, dots, and underscores are allowed.")
		}
		for _, id := range []string{entry.LID + "@lid", strings.TrimPrefix(entry.Phone, "+") + "@s.whatsapp.net"} {
			if strings.HasPrefix(id, "@") {
				continue
			}
			if _, exists := entries[id]; exists {
				return nil, errors.New("A caller with this number or LID already exists.")
			}
			entries[id] = entry
		}
	}
	return entries, nil
}

// The allow and block lists live in the encrypted session database. Older
// versions kept them in plain allowlist.json and blocklist.json files; a file
// found at startup (left by an older version, or placed by a Docker
// administrator) is imported and then deleted.
const callerListsTable = `CREATE TABLE IF NOT EXISTS ringmeow_caller_lists (name TEXT PRIMARY KEY CHECK(name IN ('allow', 'block')), value BLOB NOT NULL)`

type allowedCallers struct {
	blocked *allowedCallers
	invalid bool
	// ignoredFile: a plain list file is in the settings folder but will not
	// be read, because the list is already in the encrypted database.
	ignoredFile bool
	mu          sync.RWMutex // held only for a moment: calls read the lists
	changing    sync.Mutex   // held while a change is saved
	db          *sql.DB
	name        string // "allow" or "block"
	legacy      string // plain file imported at startup
	entries     map[string]caller
}

func openCallerLists(ctx context.Context, db *sql.DB, config string) (*allowedCallers, error) {
	if _, err := db.ExecContext(ctx, callerListsTable); err != nil {
		return nil, err
	}
	allow, err := openCallerList(ctx, db, "allow", filepath.Join(config, "allowlist.json"))
	if err != nil {
		return nil, err
	}
	allow.blocked, err = openCallerList(ctx, db, "block", filepath.Join(config, "blocklist.json"))
	return allow, err
}

// removeLegacyFile is replaced in tests to simulate a read-only folder.
var removeLegacyFile = os.Remove

func openCallerList(ctx context.Context, db *sql.DB, name, legacy string) (*allowedCallers, error) {
	l := &allowedCallers{db: db, name: name, legacy: legacy, entries: map[string]caller{}}
	if _, statErr := os.Lstat(legacy); !os.IsNotExist(statErr) {
		// A plain file is read only once: to start a list when none is
		// saved yet. After that it is never read, so an old or stale copy
		// can never undo changes made in the Dashboard.
		var stored int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_caller_lists WHERE name = ?", name).Scan(&stored); err != nil {
			return nil, err
		}
		if stored > 0 {
			log.Printf("Ignored %s: the %s list is already in the encrypted database. Make changes in the Dashboard and delete the file.", filepath.Base(legacy), name)
			l.ignoredFile = true
		} else if imported, err := loadCallerFile(legacy); err != nil {
			// Keep an invalid file for the administrator and block
			// forwarding until the list is corrected, as before.
			l.invalid = true
			return l, nil
		} else {
			if err := l.store(ctx, uniqueCallers(imported)); err != nil {
				return nil, err
			}
			if err := removeLegacyFile(legacy); err != nil {
				log.Printf("Imported %s into the encrypted database but could not delete it. It will not be read again; delete the file.", filepath.Base(legacy))
				l.ignoredFile = true
			}
		}
	}
	var blob []byte
	err := db.QueryRowContext(ctx, "SELECT value FROM ringmeow_caller_lists WHERE name = ?", name).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []caller
	if err := json.Unmarshal(blob, &rows); err != nil {
		l.invalid = true
		return l, nil
	}
	if l.entries, err = indexCallers(rows); err != nil {
		l.entries, l.invalid = map[string]caller{}, true
	}
	return l, nil
}

func (l *allowedCallers) store(ctx context.Context, rows []caller) error {
	if rows == nil {
		rows = []caller{}
	}
	blob, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = l.db.ExecContext(ctx, "INSERT INTO ringmeow_caller_lists (name, value) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET value = excluded.value", l.name, blob)
	return err
}

// pendingFileError reports an invalid plain file waiting to be imported at
// the next start. Once a list is saved, a file is never read.
func (l *allowedCallers) pendingFileError() error {
	if l == nil || l.legacy == "" {
		return nil
	}
	if _, err := os.Lstat(l.legacy); os.IsNotExist(err) {
		return nil
	}
	var stored int
	if err := l.db.QueryRow("SELECT count(*) FROM ringmeow_caller_lists WHERE name = ?", l.name).Scan(&stored); err != nil {
		return err
	}
	if stored > 0 {
		return nil
	}
	_, err := loadCallerFile(l.legacy)
	return err
}

// loadCallerFile reads a list file that is known to be present. Unlike
// loadAllowList, a path that cannot be opened, such as a broken link, is an
// error rather than an empty list.
func loadCallerFile(path string) (map[string]caller, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return loadAllowList(path)
}

func (l *allowedCallers) fileIgnored() bool {
	return l != nil && l.ignoredFile
}

func (l *allowedCallers) invalidFile() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.invalid
}

func (l *allowedCallers) lookup(id string) (caller, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry, ok := l.entries[id]
	return entry, ok
}

func callerKey(entry caller) string {
	if entry.LID != "" {
		return entry.LID + "@lid"
	}
	return strings.TrimPrefix(entry.Phone, "+") + "@s.whatsapp.net"
}

func uniqueCallers(entries map[string]caller) []caller {
	result := make([]caller, 0, len(entries))
	for id, entry := range entries {
		if id == callerKey(entry) {
			result = append(result, entry)
		}
	}
	sort.Slice(result, func(i, j int) bool { return callerKey(result[i]) < callerKey(result[j]) })
	return result
}

func (l *allowedCallers) list() []caller {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return uniqueCallers(l.entries)
}

func (l *allowedCallers) change(key string, replacement *caller) error {
	// changing keeps changes one after another; mu is taken only to swap in
	// the saved list, so a call never waits for the save.
	l.changing.Lock()
	defer l.changing.Unlock()
	rows := uniqueCallers(l.entries)
	if key != "" {
		entry, ok := l.entries[key]
		if !ok || callerKey(entry) != key {
			return errors.New("Caller no longer exists. Reload the page.")
		}
		for i, row := range rows {
			if callerKey(row) == key {
				rows = append(rows[:i], rows[i+1:]...)
				break
			}
		}
	}
	if replacement != nil {
		rows = append(rows, *replacement)
	}
	index, err := indexCallers(rows)
	if err != nil {
		return err
	}
	info, statErr := os.Lstat(l.legacy)
	invalidFile := l.invalid && l.legacy != "" && statErr == nil
	backupName := ""
	if invalidFile {
		// Only an ordinary file is copied: a pipe or device could block or
		// never end.
		if !info.Mode().IsRegular() {
			return errors.New("The old caller list is not an ordinary file. Remove it from Ringmeow's data folder and save again.")
		}
		old, readErr := os.Open(l.legacy)
		if readErr != nil {
			return errors.New("Cannot preserve the old caller list. Check storage permissions.")
		}
		defer old.Close()
		backup, createErr := os.CreateTemp(filepath.Dir(l.legacy), filepath.Base(l.legacy)+"-invalid-*")
		if createErr != nil {
			return errors.New("Could not back up the old caller list.")
		}
		// A caller list is small; a copy is never more than 1 MiB, so an
		// oversized file cannot fill the storage.
		copied, copyErr := io.Copy(backup, io.LimitReader(old, maxInvalidListCopy+1))
		closeErr := backup.Close()
		if copyErr == nil && copied > maxInvalidListCopy {
			_ = os.Remove(backup.Name())
			return errors.New("The old caller list file is too large to keep a copy of. Remove it from Ringmeow's data folder and save again.")
		}
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(backup.Name())
			return errors.New("Could not back up the old caller list.")
		}
		backupName = backup.Name()
	}
	if err = l.store(context.Background(), uniqueCallers(index)); err != nil {
		// The old file stays in place, so its copy isn't needed; removing
		// it stops repeated tries from leaving a copy each time.
		if backupName != "" {
			_ = os.Remove(backupName)
		}
		return errors.New("Could not save the caller list.")
	}
	if invalidFile {
		// The invalid file was copied aside above; the database now holds the list.
		_ = os.Remove(l.legacy)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = index
	l.invalid = false
	return nil
}
