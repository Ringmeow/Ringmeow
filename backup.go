package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"golang.org/x/crypto/argon2"
)

const backupLimit = 64 << 20
const backupMagic = "Ringmeow backup v1\n" // file format marker

type backupManager struct {
	db            *sql.DB
	state         string
	config        string
	key           string
	user          string
	settings      *adminPasswords
	activeDevices *sipDevices
	mu            sync.Mutex
	// resetUncertain: a failed disk left it open whether a factory reset is
	// cancelled. A restart could delete everything, so the Dashboard offers none.
	resetUncertain atomic.Bool
}

type backupLists struct {
	Allow []caller
	Block []caller
}

type backupPayload struct {
	Installation string
	Database     []byte
	Key          string
	Lists        backupLists
}

func (b *backupManager) backupInstallationID() string {
	mac := hmac.New(sha256.New, []byte(b.key))
	mac.Write([]byte("Ringmeow backup installation identity v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// backupKey makes the encryption key from a backup passphrase.
func backupKey(passphrase string, salt []byte) ([]byte, error) {
	if len(passphrase) < 16 || len(passphrase) > 256 {
		return nil, errors.New("Use a backup passphrase of 16 to 256 characters.")
	}
	return argon2.IDKey([]byte(passphrase), salt, 3, 64*1024, 1, 32), nil
}

func backupCipher(passphrase string, salt []byte) (cipher.AEAD, error) {
	key, err := backupKey(passphrase, salt)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return backupKeyCipher(key)
}

func backupKeyCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealBackup(data backupPayload, passphrase string) ([]byte, error) {
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return nil, err
	}
	key, err := backupKey(passphrase, salt[:])
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return sealBackupWithKey(data, key, salt[:])
}

// sealBackupWithKey encrypts a backup with the key made from a passphrase
// and salt. Every backup gets its own random nonce, so using a key for more
// than one is safe.
func sealBackupWithKey(data backupPayload, key, salt []byte) ([]byte, error) {
	aead, err := backupKeyCipher(key)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	if len(plain)+128 > backupLimit {
		return nil, errors.New("The backup is too large.")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	prefix := append([]byte(backupMagic), salt...)
	prefix = append(prefix, nonce...)
	return aead.Seal(append([]byte(nil), prefix...), nonce, plain, prefix), nil
}

func unsealBackup(blob []byte, passphrase string) (backupPayload, error) {
	var data backupPayload
	const offset = len(backupMagic)
	if !bytes.HasPrefix(blob, []byte(backupMagic)) || len(blob) < offset+16+12+16 {
		return data, errors.New("Choose a Ringmeow backup file.")
	}
	aead, err := backupCipher(passphrase, blob[offset:offset+16])
	if err != nil {
		return data, err
	}
	end := offset + 16 + aead.NonceSize()
	plain, err := aead.Open(nil, blob[offset+16:end], blob[end:], blob[:end])
	if err != nil {
		return data, errors.New("The backup passphrase is incorrect or the file is damaged.")
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &data); err != nil || len(data.Database) == 0 {
		return data, errors.New("The backup contents are invalid.")
	}
	if _, err := indexCallers(data.Lists.Allow); err != nil {
		return data, errors.New("The backup allow list is invalid.")
	}
	if _, err := indexCallers(data.Lists.Block); err != nil {
		return data, errors.New("The backup block list is invalid.")
	}
	return data, nil
}

// Export into a new encrypted database using SQLCipher's export function.
func exportSessionDB(ctx context.Context, db *sql.DB, path, key string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS backup KEY ?", path, "x'"+key+"'"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "DETACH DATABASE backup")
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA main.user_version").Scan(&version); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "SELECT sqlcipher_export('backup')"); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA backup.user_version = %d", version))
	return err
}

func (b *backupManager) download(ctx context.Context, lists backupLists, ports servicePorts, passphrase string) ([]byte, error) {
	data, err := b.payload(ctx, lists, ports)
	if err != nil {
		return nil, err
	}
	return sealBackup(data, passphrase)
}

const (
	// copyPages is how much of the database is copied at a time (4 KB each).
	copyPages = 64
	copyPause = 5 * time.Millisecond
)

// copyLive copies the database to path, encrypted with the same key, while
// Ringmeow goes on using it. It has a connection of its own and copies a
// little at a time, letting go of the file in between, so a call that comes
// in never waits for the copy. SQLite starts the copy again by itself if the
// database changes meanwhile. between, for tests, runs after each step.
func (b *backupManager) copyLive(ctx context.Context, path string, between func()) error {
	var sequence int
	var name, live string
	if err := b.db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&sequence, &name, &live); err != nil {
		return err
	}
	open := func(path string) (*sql.DB, *sql.Conn, error) {
		db, err := openSessionDB(path, b.key)
		if err != nil {
			return nil, nil, err
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			db.Close()
			return nil, nil, err
		}
		return db, conn, nil
	}
	sourceDB, source, err := open(live)
	if err != nil {
		return err
	}
	defer sourceDB.Close()
	defer source.Close()
	targetDB, target, err := open(path)
	if err != nil {
		return err
	}
	defer targetDB.Close()
	defer target.Close()
	return target.Raw(func(to any) error {
		return source.Raw(func(from any) error {
			copying, err := to.(*sqlite3.SQLiteConn).Backup("main", from.(*sqlite3.SQLiteConn), "main")
			if err != nil {
				return err
			}
			for done := false; !done; {
				if done, err = copying.Step(copyPages); err != nil {
					_ = copying.Finish()
					return err
				}
				if between != nil {
					between()
				}
				select {
				case <-ctx.Done():
					_ = copying.Finish()
					return ctx.Err()
				case <-time.After(copyPause):
				}
			}
			return copying.Finish()
		})
	})
}

// liveCopy makes a private copy of the database and opens it. close deletes it.
func (b *backupManager) liveCopy(ctx context.Context) (copied *sql.DB, dir string, close func(), err error) {
	if dir, err = os.MkdirTemp(filepath.Dir(b.state), ".backup-"); err != nil {
		return nil, "", nil, err
	}
	path := filepath.Join(dir, "copy.db")
	limited, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err = b.copyLive(limited, path, nil); err == nil {
		copied, err = openSessionDB(path, b.key)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, "", nil, err
	}
	return copied, dir, func() { copied.Close(); _ = os.RemoveAll(dir) }, nil
}

// payload copies everything a backup holds.
func (b *backupManager) payload(ctx context.Context, lists backupLists, ports servicePorts) (backupPayload, error) {
	copied, dir, close, err := b.liveCopy(ctx)
	if err != nil {
		return backupPayload{}, err
	}
	defer close()
	return b.payloadFrom(ctx, copied, dir, lists, ports)
}

// payloadFrom makes a backup from a copy of the database.
func (b *backupManager) payloadFrom(ctx context.Context, copied *sql.DB, dir string, lists backupLists, ports servicePorts) (backupPayload, error) {
	var none backupPayload
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return none, err
	}
	key := hex.EncodeToString(raw[:])
	path := filepath.Join(dir, "snapshot.db")
	if err := exportSessionDB(ctx, copied, path, key); err != nil {
		return none, err
	}
	snapshot, err := openSessionDB(path, key)
	if err != nil {
		return none, err
	}
	settings, err := loadAdminPasswords(ctx, snapshot, "", b.user, "", "")
	if err == nil {
		values := settings.snapshot()
		values.Ports = ports
		if b.activeDevices != nil {
			values.SIPDevices = b.activeDevices
		}
		err = settings.persist(ctx, values)
	}
	if err == nil {
		err = dropLogFromBackup(ctx, snapshot)
	}
	closeErr := snapshot.Close()
	if err != nil {
		return none, err
	}
	if closeErr != nil {
		return none, closeErr
	}
	file, err := os.Open(path)
	if err != nil {
		return none, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, backupLimit+1))
	if err != nil {
		return none, err
	}
	if len(data) > backupLimit {
		return none, errors.New("The backup is too large.")
	}
	return backupPayload{Database: data, Key: key, Lists: lists, Installation: b.backupInstallationID()}, nil
}

type restoreDashboardAccess struct {
	HTTPSRequest bool
	HTTPDisabled bool
}

func (b *backupManager) prepareRestore(ctx context.Context, blob []byte, passphrase string, connection dashboardConnection, fallbackDevice string, keepLocalOnly, useFreePorts bool, access ...*restoreDashboardAccess) (servicePorts, netip.Addr, error) {
	data, err := unsealBackup(blob, passphrase)
	if err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(b.state), ".restore-")
	if err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	defer os.RemoveAll(dir)

	sourcePath := filepath.Join(dir, "source.db")
	if err := os.WriteFile(sourcePath, data.Database, 0600); err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	source, err := openSessionDB(sourcePath, data.Key)
	if err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	defer source.Close()
	var check string
	if err := source.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		return servicePorts{}, netip.Addr{}, errors.New("The stored database did not pass validation.")
	}
	var count int
	if err := source.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_credentials WHERE id = 1").Scan(&count); err != nil || count != 1 {
		return servicePorts{}, netip.Addr{}, errors.New("The backup has no Ringmeow credentials.")
	}
	restored, err := loadAdminPasswords(ctx, source, "", b.user, "", "")
	if err != nil {
		return servicePorts{}, netip.Addr{}, errors.New("The backup contains invalid sign-in or SIP settings.")
	}
	store := sqlstore.NewWithDB(source, "sqlite3", nil)
	if err := store.Upgrade(ctx); err != nil {
		return servicePorts{}, netip.Addr{}, errors.New("The backup uses an incompatible WhatsApp session database.")
	}
	if _, err := store.GetAllDevices(ctx); err != nil {
		return servicePorts{}, netip.Addr{}, errors.New("The saved WhatsApp sessions could not be read.")
	}
	probe, err := os.CreateTemp(b.config, ".restore-check-")
	if err != nil {
		return servicePorts{}, netip.Addr{}, errors.New("The caller-list directory is not writable.")
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	values := restored.snapshot()
	// Do not leave a browser on HTTP after restoring a backup that disables it.
	if len(access) != 0 && connection.localAdmin && values.HTTPDisabled {
		if !access[0].HTTPSRequest {
			return servicePorts{}, netip.Addr{}, errors.New("This backup disables HTTP. Open the dashboard over HTTPS before restoring it.")
		}
		access[0].HTTPDisabled = true
	}
	if b.settings != nil {
		current := b.settings.snapshot().MFA
		if len(current.Secret) != 0 && bytes.Equal(current.Secret, values.MFA.Secret) {
			values.MFA.LastStep = max(values.MFA.LastStep, current.LastStep)
			unused := make(map[[32]byte]bool, len(current.Recovery))
			for _, hash := range current.Recovery {
				unused[hash] = true
			}
			var surviving [][32]byte
			for _, hash := range values.MFA.Recovery {
				if unused[hash] {
					surviving = append(surviving, hash)
				}
			}
			values.MFA.Recovery = surviving
		}
	}
	ports := values.Ports

	savedDevicesInBackup := values.SIPDevices != nil
	targetBind := connection.address
	if b.activeDevices != nil {
		if values.SIPDevices != nil && fallbackDevice != "" {
			savedPeer, err := localIP(values.SIPDevices.Default)
			if err == nil && savedPeer.IsLoopback() {
				values.SIPDevices = nil
			}
		}
		if values.SIPDevices == nil && fallbackDevice == "" {
			values.SIPDevices = b.activeDevices
		} else {
			if values.SIPDevices == nil {
				values.SIPDevices = &sipDevices{Default: fallbackDevice}
			}
			sipPort := ports.SIP
			if sipPort == 0 {
				sipPort = connection.ports.SIP
			}
			peer, err := localIP(values.SIPDevices.Default)
			bind := netip.MustParseAddr("127.0.0.1")
			switch {
			case err == nil && !peer.IsLoopback():
				bind, err = selectSIPListeningAddress(values.SIPDevices.Default, sipPort)
			case values.SIPDevices.Home && values.SIPDevices.Default == "":
				bind, err = homeRestoreBind(values.SIPDevices, connection, fallbackDevice, sipPort)
			case connection.address.IsLoopback():
				bind = connection.address
			}
			if err != nil {
				return servicePorts{}, netip.Addr{}, err
			}
			devices := *values.SIPDevices
			devices.Bind = bind.String()
			values.SIPDevices = &devices
		}
	}
	if values.SIPDevices != nil {
		if connection.managedHostFirewall {
			devices := *values.SIPDevices
			devices.Bind = connection.address.String()
			values.SIPDevices = &devices
		}
		targetBind, err = values.SIPDevices.bindAddress(connection.address)
		if err != nil {
			return servicePorts{}, netip.Addr{}, err
		}
		peer, _, err := values.SIPDevices.resolve(targetBind)
		if err != nil {
			return servicePorts{}, netip.Addr{}, err
		}
		if b.activeDevices != nil && peer.IsLoopback() && !keepLocalOnly && !(connection.localAdmin && savedDevicesInBackup && connection.address.IsLoopback()) {
			return servicePorts{}, netip.Addr{}, errors.New("No LAN SIP device is configured for this restore. Enter the phone or PBX IP address or select Keep SIP local to this PC.")
		}
	}
	targetPorts := ports
	if targetPorts == (servicePorts{}) {
		targetPorts = connection.ports
	}
	if connection.canConfigureSIP() {
		if values.SIPTransport == "" {
			values.SIPTransport = connection.savedSIPTransport
		}
		switch values.SIPTransport {
		case "", "udp", "tls":
		default:
			return servicePorts{}, netip.Addr{}, errors.New("The backup contains an invalid SIP transport.")
		}
		if values.SIPTransport != "" && values.SIPTransport != connection.sipProtocol {
			connection.sipProtocol = values.SIPTransport
			connection.ports.SIP = 0
			if values.SIPTransport == "tls" {
				if _, _, err := loadSIPTLS(connection.certificates); err != nil {
					return servicePorts{}, netip.Addr{}, err
				}
			}
		}
	}
	if targetPorts != (servicePorts{}) {
		selected, err := connection.restorePorts(targetPorts, targetBind, useFreePorts)
		if err != nil {
			return servicePorts{}, netip.Addr{}, err
		}
		if connection.managedHostFirewall {
			if values.SIPDevices == nil {
				return servicePorts{}, netip.Addr{}, errors.New("Missing SIP devices in backup")
			}
			peer, extra, err := values.SIPDevices.resolve(targetBind)
			if err != nil {
				return servicePorts{}, netip.Addr{}, err
			}
			network, err := values.SIPDevices.homeNetwork(targetBind)
			if err != nil {
				return servicePorts{}, netip.Addr{}, err
			}
			if err := connection.syncDeviceFirewall(ctx, connection.sipProtocol, selected.SIP, true, targetBind, peer, extra, network); err != nil {
				return servicePorts{}, netip.Addr{}, err
			}
		} else if err := syncSIPFirewall(ctx, connection.firewallSocket, connection.sipProtocol, selected.SIP, true); err != nil {
			return servicePorts{}, netip.Addr{}, err
		}
		if selected != targetPorts || ports != (servicePorts{}) {
			ports, values.Ports = selected, selected
		}
	}
	staged := filepath.Join(dir, "staged.db")
	if err := exportSessionDB(ctx, source, staged, b.key); err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	target, err := openSessionDB(staged, b.key)
	if err != nil {
		return servicePorts{}, netip.Addr{}, err
	}
	if !hmac.Equal([]byte(data.Installation), []byte(b.backupInstallationID())) {
		// Keep each dedicated login dormant until a matching PairSuccess.
		for id, route := range values.AccountSIP {
			if route.Phone {
				continue // needs no WhatsApp link
			}
			route.PendingPair = true
			values.AccountSIP[id] = route
		}
		// Do not reconnect copied linked-device sessions on a different installation.
		devices, err := sqlstore.NewWithDB(target, "sqlite3", nil).GetAllDevices(ctx)
		if err != nil {
			target.Close()
			return servicePorts{}, netip.Addr{}, errors.New("Could not validate the staged WhatsApp sessions.")
		}
		for _, device := range devices {
			if err := device.Delete(ctx); err != nil {
				target.Close()
				return servicePorts{}, netip.Addr{}, errors.New("Could not clear copied WhatsApp links from the staged restore.")
			}
		}
	}
	lists, err := json.Marshal(data.Lists)
	if err == nil {
		err = (&adminPasswords{db: target}).persist(ctx, values)
	}
	if err == nil {
		_, err = target.ExecContext(ctx, "CREATE TABLE ringmeow_restore_lists (value BLOB NOT NULL)")
	}
	if err == nil {
		_, err = target.ExecContext(ctx, "INSERT INTO ringmeow_restore_lists VALUES (?)", lists)
	}
	closeErr := target.Close()
	if err != nil || closeErr != nil {
		return servicePorts{}, netip.Addr{}, errors.New("Could not stage the backup.")
	}
	if err := os.Link(staged, b.state+".restore"); err != nil {
		return servicePorts{}, netip.Addr{}, errors.New("Could not queue the restore. A restore may already be waiting.")
	}
	return ports, targetBind, nil
}

func activateRestore(state, config string) error {
	pending := state + ".restore"
	if _, err := os.Stat(pending); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(state + suffix); !os.IsNotExist(err) {
			return errors.New("The prior database still has a pending journal. Recover it before restoring.")
		}
	}
	previous := state + ".before-restore-" + time.Now().UTC().Format("20060102T150405.000000000")
	callerFiles := make(map[string][]byte, 2)
	for _, name := range []string{"allowlist.json", "blocklist.json"} {
		data, err := os.ReadFile(filepath.Join(config, name))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		callerFiles[name] = data
	}
	if err := saveAdminFile(previous+".callers.json", callerFiles); err != nil {
		return err
	}
	if err := os.Link(state, previous); err != nil {
		return err
	}
	// On the disk before the restored settings can be in use.
	if err := saveAdminFile(state+restoredMarker, time.Now().UTC()); err != nil {
		return err
	}
	if err := syncFolder(filepath.Dir(state)); err != nil {
		return err
	}
	return os.Rename(pending, state)
}

// restoredMarker says that voicemail messages may still be waiting for an
// address from before a restore. startVoicemail removes it.
const restoredMarker = ".restored"

func restoreCallerFiles(ctx context.Context, db *sql.DB, config string) error {
	var exists int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'ringmeow_restore_lists'").Scan(&exists); err != nil || exists == 0 {
		return err
	}
	var blob []byte
	if err := db.QueryRowContext(ctx, "SELECT value FROM ringmeow_restore_lists").Scan(&blob); err != nil {
		return err
	}
	var lists backupLists
	if err := json.Unmarshal(blob, &lists); err != nil {
		return err
	}
	// The restored lists replace any plain files (activateRestore kept a copy
	// of those beside the previous database).
	for _, name := range []string{"allowlist.json", "blocklist.json"} {
		if err := removeLegacyFile(filepath.Join(config, name)); err != nil && !os.IsNotExist(err) {
			// Saved lists are never replaced by a file, so a file that
			// cannot be deleted is left unread instead of stopping the restore.
			log.Printf("Could not delete %s while restoring; it will not be read.", name)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, callerListsTable); err != nil {
		return err
	}
	for name, rows := range map[string][]caller{"allow": lists.Allow, "block": lists.Block} {
		if rows == nil {
			rows = []caller{}
		}
		blob, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO ringmeow_caller_lists (name, value) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET value = excluded.value", name, blob); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE ringmeow_restore_lists"); err != nil {
		return err
	}
	return tx.Commit()
}

type restoreDataKey struct{}

func parseRestoreForm(r *http.Request) (*http.Request, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return r, err
	}
	fields := make(url.Values)
	var data []byte
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil || len(fields) > 8 {
			return r, errors.New("invalid backup form")
		}
		name := part.FormName()
		if name == "backup" && part.FileName() != "" && data == nil {
			data, err = io.ReadAll(io.LimitReader(part, backupLimit+1))
			if err != nil || len(data) == 0 || len(data) > backupLimit {
				return r, errors.New("invalid backup file")
			}
		} else {
			value, err := io.ReadAll(io.LimitReader(part, 513))
			if err != nil || len(value) > 512 || fields.Has(name) {
				return r, errors.New("invalid backup form field")
			}
			fields.Set(name, string(value))
		}
	}
	if len(data) == 0 {
		return r, errors.New("missing backup file")
	}
	r.PostForm = fields
	return r.WithContext(context.WithValue(r.Context(), restoreDataKey{}, data)), nil
}

// homeRestoreBind picks the SIP address for a restored home-network setup
// that names no device: the address of an entered device's route, the saved
// address if this PC still has it, or this PC's network address.
func homeRestoreBind(devices *sipDevices, connection dashboardConnection, fallbackDevice string, sipPort int) (netip.Addr, error) {
	if fallbackDevice != "" {
		return selectSIPListeningAddress(fallbackDevice, sipPort)
	}
	if bind, err := devices.bindAddress(connection.address); err == nil && devices.Bind != "" && !bind.IsLoopback() {
		return bind, nil
	}
	for _, bind := range []netip.Addr{connection.lanAddress, connection.address} {
		if bind.IsValid() && bind.Is4() && bind.IsPrivate() {
			return bind, nil
		}
	}
	return netip.Addr{}, errors.New("No home network address was found for this restore. Enter the phone or PBX IP address or select Keep SIP local to this PC.")
}
