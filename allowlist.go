package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	_, entries, err := readAllowList(path)
	if os.IsNotExist(err) {
		return map[string]caller{}, nil
	}
	return entries, err
}

// readAllowList returns the file's bytes with the callers parsed from those
// same bytes.
func readAllowList(path string) ([]byte, map[string]caller, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil {
		return nil, nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var configured []caller
	if err = decoder.Decode(&configured); err != nil {
		return data, nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return data, nil, errors.New("unexpected allow list content")
	}
	entries, err := indexCallers(configured)
	return data, entries, err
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
	// A plain list file is still present because Ringmeow could not delete
	// it: keptFile when it has already been used, ignoredFile when it has not.
	keptFile    bool
	ignoredFile bool
	mu          sync.RWMutex
	db          *sql.DB
	name        string // "allow" or "block"
	legacy      string // plain file imported at startup
	entries     map[string]caller
}

// A plain file Ringmeow has already used but could not delete is remembered
// by its SHA-256 until it is gone, so it is never read again, even after the
// folder becomes writable. The record is cleared at any start without a file.
const callerListImportsTable = `CREATE TABLE IF NOT EXISTS ringmeow_caller_list_imports (name TEXT PRIMARY KEY CHECK(name IN ('allow', 'block')), sha256 TEXT NOT NULL)`

// Replaced in tests to simulate a folder Ringmeow cannot change.
var (
	removeLegacyFile = os.Remove
	renameLegacyFile = os.Rename
)

func openCallerLists(ctx context.Context, db *sql.DB, config string) (*allowedCallers, error) {
	// Without the imports table, this database was last used by a version
	// that read a plain file again at every start (1.0.1 to 1.0.3).
	var tracked int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'ringmeow_caller_list_imports'").Scan(&tracked); err != nil {
		return nil, err
	}
	for _, table := range []string{callerListsTable, callerListImportsTable} {
		if _, err := db.ExecContext(ctx, table); err != nil {
			return nil, err
		}
	}
	upgrade := tracked == 0
	allow, err := openCallerList(ctx, db, "allow", filepath.Join(config, "allowlist.json"), upgrade)
	if err != nil {
		return nil, err
	}
	allow.blocked, err = openCallerList(ctx, db, "block", filepath.Join(config, "blocklist.json"), upgrade)
	return allow, err
}

func openCallerList(ctx context.Context, db *sql.DB, name, legacy string, upgrade bool) (*allowedCallers, error) {
	l := &allowedCallers{db: db, name: name, legacy: legacy, entries: map[string]caller{}}
	if err := recoverInterruptedImport(legacy); err != nil {
		return nil, err
	}
	data, imported, err := readAllowList(legacy)
	if os.IsNotExist(err) {
		if _, err := db.ExecContext(ctx, "DELETE FROM ringmeow_caller_list_imports WHERE name = ?", name); err != nil {
			return nil, err
		}
	} else if err != nil {
		// Keep an invalid file for the administrator and block forwarding
		// until the list is corrected, as before.
		l.invalid = true
		return l, nil
	} else if err := l.importFile(ctx, data, imported, upgrade); err != nil {
		return nil, err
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

// importFile applies a plain list file found at startup.
func (l *allowedCallers) importFile(ctx context.Context, data []byte, imported map[string]caller, upgrade bool) error {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	base := filepath.Base(l.legacy)
	var used string
	err := l.db.QueryRowContext(ctx, "SELECT sha256 FROM ringmeow_caller_list_imports WHERE name = ?", l.name).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var stored int
	if err := l.db.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_caller_lists WHERE name = ?", l.name).Scan(&stored); err != nil {
		return err
	}
	switch {
	case used == digest:
		// Already used: never read again. Delete it once that is possible.
		if removeLegacyFile(l.legacy) == nil {
			return l.forgetFile(ctx)
		}
		l.keptFile = true
		return nil
	case stored == 0:
		// The first list: save it, then delete the file.
		if err := l.store(ctx, uniqueCallers(imported)); err != nil {
			return err
		}
		if removeLegacyFile(l.legacy) == nil {
			return l.forgetFile(ctx)
		}
		log.Printf("Imported %s into the encrypted database but could not delete it. Ringmeow will not read it again; delete the file.", base)
		l.keptFile = true
		return l.rememberFile(ctx, digest)
	}
	// A list is already stored, so the file is a replacement. Claim it by
	// renaming it first: a file that cannot be renamed cannot be deleted
	// either, and a claimed file survives a failure or crash below.
	claim := l.legacy + ".importing"
	if err := renameLegacyFile(l.legacy, claim); err != nil {
		if upgrade {
			// Left by 1.0.1 to 1.0.3, which read it at every start. The
			// database holds it with any later Dashboard changes.
			log.Printf("Ignored %s: an earlier version already used it and Ringmeow cannot delete it. Delete the file.", base)
			l.keptFile = true
			return l.rememberFile(ctx, digest)
		}
		log.Printf("Ignored %s: Ringmeow cannot delete it, so it would be read again at every start. Make the folder writable and restart to use it.", base)
		l.ignoredFile = true
		return nil
	}
	if err := l.store(ctx, uniqueCallers(imported)); err != nil {
		if restoreErr := renameLegacyFile(claim, l.legacy); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("could not put %s back: %w", base, restoreErr))
		}
		return err
	}
	if err := l.forgetFile(ctx); err != nil {
		return err
	}
	if err := removeLegacyFile(claim); err != nil {
		log.Printf("Imported %s but could not delete %s.", base, filepath.Base(claim))
	}
	return nil
}

// recoverInterruptedImport puts back a file claimed by an import that did not
// finish. A newer file placed since then takes priority.
func recoverInterruptedImport(legacy string) error {
	claim := legacy + ".importing"
	if _, err := os.Lstat(claim); os.IsNotExist(err) {
		return nil
	}
	if _, err := os.Lstat(legacy); os.IsNotExist(err) {
		return renameLegacyFile(claim, legacy)
	}
	return removeLegacyFile(claim)
}

func (l *allowedCallers) rememberFile(ctx context.Context, digest string) error {
	_, err := l.db.ExecContext(ctx, "INSERT INTO ringmeow_caller_list_imports (name, sha256) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET sha256 = excluded.sha256", l.name, digest)
	return err
}

func (l *allowedCallers) forgetFile(ctx context.Context) error {
	_, err := l.db.ExecContext(ctx, "DELETE FROM ringmeow_caller_list_imports WHERE name = ?", l.name)
	return err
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

func (l *allowedCallers) fileKept() bool {
	return l != nil && l.keptFile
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
