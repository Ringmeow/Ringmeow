package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
)

type caller struct {
	Important bool   `json:"important,omitempty"`
	LID       string `json:"lid"`
	Phone     string `json:"phone"`
	Username  string `json:"username"`
}

var callerName = regexp.MustCompile(`^[\p{L}\p{M}\p{N} ._'’‐-]{1,40}$`)
var phoneNumber = regexp.MustCompile(`^[1-9][0-9]{2,14}$`)

func loadAllowList(path string) (map[string]caller, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return map[string]caller{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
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

// A plain file that cannot be deleted (a read-only folder) is remembered by
// its SHA-256, so it is imported only when its content changes and does not
// undo Dashboard changes at every start.
const callerListImportsTable = `CREATE TABLE IF NOT EXISTS ringmeow_caller_list_imports (name TEXT PRIMARY KEY CHECK(name IN ('allow', 'block')), sha256 TEXT NOT NULL)`

type allowedCallers struct {
	blocked *allowedCallers
	invalid bool
	mu      sync.RWMutex
	db      *sql.DB
	name    string // "allow" or "block"
	legacy  string // plain file imported at startup
	entries map[string]caller
}

func openCallerLists(ctx context.Context, db *sql.DB, config string) (*allowedCallers, error) {
	for _, table := range []string{callerListsTable, callerListImportsTable} {
		if _, err := db.ExecContext(ctx, table); err != nil {
			return nil, err
		}
	}
	allow, err := openCallerList(ctx, db, "allow", filepath.Join(config, "allowlist.json"))
	if err != nil {
		return nil, err
	}
	allow.blocked, err = openCallerList(ctx, db, "block", filepath.Join(config, "blocklist.json"))
	return allow, err
}

func openCallerList(ctx context.Context, db *sql.DB, name, legacy string) (*allowedCallers, error) {
	l := &allowedCallers{db: db, name: name, legacy: legacy, entries: map[string]caller{}}
	imported, err := loadAllowList(legacy)
	if _, statErr := os.Lstat(legacy); os.IsNotExist(statErr) {
		// Nothing to import.
	} else if err != nil {
		// Keep an invalid file for the administrator and block forwarding
		// until the list is corrected, as before.
		l.invalid = true
		return l, nil
	} else {
		digest, digestErr := fileDigest(legacy)
		var seen string
		if digestErr == nil {
			err = db.QueryRowContext(ctx, "SELECT sha256 FROM ringmeow_caller_list_imports WHERE name = ?", name).Scan(&seen)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if digestErr == nil && seen == digest {
			// Already imported; the Dashboard holds any later changes.
			log.Printf("Ignored %s: it was imported before and has not changed.", filepath.Base(legacy))
		} else {
			if err := l.store(ctx, uniqueCallers(imported)); err != nil {
				return nil, err
			}
			if err := removeLegacyFile(legacy); err == nil {
				_, _ = db.ExecContext(ctx, "DELETE FROM ringmeow_caller_list_imports WHERE name = ?", name)
			} else {
				log.Printf("Imported %s into the encrypted database but could not delete it. It is read again only if it changes.", filepath.Base(legacy))
				if digestErr == nil {
					if _, err := db.ExecContext(ctx, "INSERT INTO ringmeow_caller_list_imports (name, sha256) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET sha256 = excluded.sha256", name, digest); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	var blob []byte
	err = db.QueryRowContext(ctx, "SELECT value FROM ringmeow_caller_lists WHERE name = ?", name).Scan(&blob)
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

// removeLegacyFile is replaced in tests to simulate a read-only folder.
var removeLegacyFile = os.Remove

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, 65537)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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
// the next start.
func (l *allowedCallers) pendingFileError() error {
	if l == nil || l.legacy == "" {
		return nil
	}
	if _, err := os.Lstat(l.legacy); os.IsNotExist(err) {
		return nil
	}
	_, err := loadAllowList(l.legacy)
	return err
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
	l.mu.Lock()
	defer l.mu.Unlock()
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
	_, statErr := os.Lstat(l.legacy)
	invalidFile := l.invalid && l.legacy != "" && statErr == nil
	if invalidFile {
		old, readErr := os.Open(l.legacy)
		if readErr != nil {
			return errors.New("Cannot preserve the old caller list. Check storage permissions.")
		}
		defer old.Close()
		backup, createErr := os.CreateTemp(filepath.Dir(l.legacy), filepath.Base(l.legacy)+"-invalid-*")
		if createErr != nil {
			return errors.New("Could not back up the old caller list.")
		}
		_, copyErr := io.Copy(backup, old)
		closeErr := backup.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(backup.Name())
			return errors.New("Could not back up the old caller list.")
		}
	}
	if err = l.store(context.Background(), uniqueCallers(index)); err != nil {
		return errors.New("Could not save the caller list.")
	}
	if invalidFile {
		// The invalid file was copied aside above; the database now holds the list.
		_ = os.Remove(l.legacy)
	}
	l.entries = index
	l.invalid = false
	return nil
}
