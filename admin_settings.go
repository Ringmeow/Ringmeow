package main

import (
	"context"
	"crypto/md5" // #nosec G501 -- SIP digest login (RFC 2617/8760) needs MD5 for phones that only support it
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"golang.org/x/crypto/argon2"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sipRealm is part of every stored SIP password digest. Digests saved with
// another realm stop matching and their passwords must be entered again.
const sipRealm = "Ringmeow"

type passwordValues struct {
	GuidePending          bool                         `json:",omitempty"`
	Menu                  menuSettings                 `json:",omitzero"`
	AdminSetupPending     bool                         `json:",omitempty"`
	SIPDevices            *sipDevices                  `json:",omitempty"`
	SIPRealm              string                       `json:",omitempty"` // realm of SIP256 and SIPMD5
	DND                   map[string]dndSchedule       `json:",omitempty"`
	DNDHistory            map[string][]dndHistoryEntry `json:",omitempty"`
	Ports                 servicePorts
	SharedSIPDisabled     bool              `json:",omitempty"`
	HTTPDisabled          bool              `json:",omitempty"`
	SIPTransport          string            `json:",omitempty"`
	OutgoingCalls         bool              `json:",omitempty"`
	NoMailReset           bool              `json:",omitempty"` // a forgotten admin password cannot be reset by e-mail
	OutgoingRegion        string            `json:",omitempty"`
	AllowAllCalls         bool              `json:",omitempty"`
	UnlistedVoicemail     bool              `json:",omitempty"` // voicemail takes callers who are not on the allow list
	Alerts                alertSettings     `json:",omitempty"`
	CallListsSent         callListsSent     `json:",omitempty"`
	UpdateMailVersion     string            `json:",omitempty"` // version the update e-mail was handled for
	Webhook               webhookSettings   `json:",omitempty"`
	Voicemail             voicemailSettings `json:",omitempty"`
	Household             householdPassword `json:",omitzero"` // for others in the home
	Admin                 [32]byte
	AdminSalt             [16]byte
	SIPFingerprint        [32]byte
	SIPUser               string
	SIP256                string
	SIPMD5                string
	AccountNames          map[string]string              `json:",omitempty"`
	SIPDeviceNames        map[string]string              `json:",omitempty"` // device IP -> friendly name
	AccountCallerPolicies map[string]accountCallerPolicy `json:",omitempty"`
	AccountSIP            map[string]accountSIP          `json:",omitempty"` // by account, or "phone/" and its extension
	Rings                 map[string][]string            `json:",omitempty"` // account -> lines that ring besides its own
	CallsFrom             map[string]string              `json:",omitempty"` // line -> account its calls go out from
	Extensions            map[string]string              `json:",omitempty"` // line -> what other phones dial, see phones.go
	RingAll               string                         `json:",omitempty"` // dialled to ring all phones; "" is the usual 200
	MFA                   adminMFA
	MFAVersion            [16]byte
	RecentCalls           []callLogEntry `json:",omitempty"`
	BackupMail            backupMail     `json:",omitzero"`
	LastBackup            time.Time      `json:",omitzero"`
	SeenVersion           string         `json:",omitempty"` // version whose "What's new" was dismissed
}

type adminPasswords struct {
	mu     sync.RWMutex
	db     *sql.DB
	values passwordValues
	routes map[string]*registrar
	// resetRound goes up whenever resetFor changes, so that changing a
	// setting and changing it back still ends a password reset code.
	resetFor   resetKey
	resetRound uint64
	// unlinked holds numbers whose WhatsApp link ended (or was unpaired)
	// since their last successful pairing or connection here. A dedicated
	// login cannot be saved for them, so a save that passed the page's
	// pairing check just before the link ended cannot create a working line.
	unlinked map[string]bool
	// pairedAt holds when each number last paired in this run, so a retry
	// after a failed save counts the 30 days to the pairing.
	pairedAt map[string]time.Time
	// unsavedPark holds the latest parking whose save failed, so removing
	// that unlinked slot still deletes the login it left behind.
	unsavedPark map[string]parkAttempt
	// claims holds, for each number, the linked devices that paired in this
	// run or whose live link could not save turning the login on yet: while
	// one of their links has not ended, the login is theirs and another
	// line's save cannot take it.
	claims map[string]map[string]bool
	// savedLinks holds the linked devices saved here at startup (device to
	// number). Until each one's link ends, its number's login is held as if
	// claimed: after a restart nothing else records that a number whose login
	// waits to be turned on is still linked, before it reconnects.
	savedLinks map[string]string
	// linkEnded holds the linked devices whose WhatsApp link ended in this
	// run (a device's link ends once: pairing again makes a new device).
	linkEnded map[string]time.Time
	// activating holds the linked devices with a retry running to turn
	// their number's login on.
	activating      map[string]bool
	learnedDevices  *sipDevices // saved by Add a phone since the service started
	setupCredential [32]byte
	setupCodePath   string
	// onCall, when set, is told about every call added to Call history, with
	// the webhook addresses and alert settings saved at that moment, for the
	// call webhook and missed-call e-mails. It must not wait.
	onCall func(callLogEntry, webhookSettings, alertSettings)
	// webhookGeneration goes up whenever a saved webhook address is removed;
	// see webhookSettings.Generation. Guarded by mu.
	webhookGeneration uint64
	// namesChanged, if set, runs after an account is renamed, without p.mu
	// held. It publishes the line names (lineTitles.refresh).
	namesChanged func()
	// webhookKindGenerations go up, per kind of event, whenever that event is
	// unticked; see webhookSettings.KindGenerations. Guarded by mu.
	webhookKindGenerations map[string]uint64
	// webhookNow is a copy of webhookState, replaced whenever the webhook
	// settings change, so a call can read them without waiting for mu.
	webhookNow atomic.Pointer[webhookSettings]
	// callNow is what a call needs to know, replaced whenever anything
	// changes, so a call can read it without waiting for mu.
	callNow atomic.Pointer[callState]
}

// callState is a copy of the settings and lines for a call. A call must
// never wait for mu, which a save can hold for seconds; while a save is in
// progress it sees the settings from before it.
type callState struct {
	values passwordValues
	routes map[string]*registrar
}

// publishCallState replaces the copy calls read. The caller holds mu.
func (p *adminPasswords) publishCallState() {
	p.callNow.Store(&callState{values: p.values, routes: maps.Clone(p.routes)})
}

// unlock publishes what changed and releases mu after a change.
func (p *adminPasswords) unlock() {
	if now := p.values.resetCredential(); now != p.resetFor {
		p.resetFor = now
		p.resetRound++
	}
	p.publishCallState()
	p.mu.Unlock()
}

// forCall is the settings and lines for a call, without waiting.
func (p *adminPasswords) forCall() callState {
	if now := p.callNow.Load(); now != nil {
		return *now
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return callState{values: p.values, routes: maps.Clone(p.routes)}
}

func (p *adminPasswords) snapshot() passwordValues {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.values
}

func (p *adminPasswords) beginSetup(code, path string) {
	if code != "" && p.values.matchesAdmin(code) {
		p.setupCredential = p.values.Admin
		p.setupCodePath = path
	}
}

func (p *adminPasswords) setupPending() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.values.AdminSetupPending || p.setupCodePath != "" && p.values.Admin == p.setupCredential
}

func (v passwordValues) matchesAdmin(input string) bool {
	if len(input) > 128 {
		return false
	}
	if v.AdminSalt == ([16]byte{}) {
		hash := sha256.Sum256([]byte(input))
		return subtle.ConstantTimeCompare(hash[:], v.Admin[:]) == 1
	}
	key := argon2.IDKey([]byte(input), v.AdminSalt[:], 2, adminArgon2Memory, 1, 32)
	return subtle.ConstantTimeCompare(key, v.Admin[:]) == 1
}

// adminArgon2Memory is the memory, in KiB, of the admin password hash. Only
// the tests lower it (main_test.go), so hundreds of test logins stay quick
// under the race detector; a saved hash is always checked with the value it
// was made with in the same program.
var adminArgon2Memory = adminArgon2Default

const adminArgon2Default uint32 = 32 * 1024

func (v *passwordValues) setAdmin(input string) error {
	if _, err := rand.Read(v.AdminSalt[:]); err != nil {
		return err
	}
	copy(v.Admin[:], argon2.IDKey([]byte(input), v.AdminSalt[:], 2, adminArgon2Memory, 1, 32))
	return nil
}

func (v *passwordValues) setSIP(user, input string) {
	material := []byte(user + ":" + sipRealm + ":" + input)
	sum256, sumMD5 := sha256.Sum256(material), md5.Sum(material) // #nosec G401 -- SIP digest login needs MD5 for older phones
	v.SIPUser, v.SIPFingerprint = user, sha256.Sum256([]byte(input))
	v.SIP256, v.SIPMD5 = hex.EncodeToString(sum256[:]), hex.EncodeToString(sumMD5[:])
	v.SIPRealm = sipRealm
}

func validNewPassword(value string) bool {
	return len(value) >= 24 && plainPassword(value)
}

func validAdminPassword(value string) bool {
	return len(value) >= 12 && plainPassword(value)
}

func plainPassword(value string) bool {
	return len(value) <= 128 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

func (p *adminPasswords) change(current, replacement, confirmation, sipUser string, sip *registrar) error {
	return p.changePassword(current, replacement, confirmation, sipUser, sip, false)
}

func (p *adminPasswords) changePassword(current, replacement, confirmation, sipUser string, sip *registrar, setup bool) error {
	return p.replacePassword(current, replacement, confirmation, sipUser, sip, setup, func(v passwordValues) bool {
		if setup {
			return v.AdminSetupPending || p.setupCodePath != "" && v.Admin == p.setupCredential
		}
		return v.matchesAdmin(current)
	})
}

// replacePassword changes a password if allowed says the saved settings let
// it, which it is asked with p.mu held.
func (p *adminPasswords) replacePassword(current, replacement, confirmation, sipUser string, sip *registrar, setup bool, allowed func(passwordValues) bool) error {
	if replacement != confirmation {
		return errors.New("The new passwords do not match.")
	}
	if sip == nil {
		if !validAdminPassword(replacement) {
			return errors.New("Use 12 to 128 characters without leading or trailing spaces.")
		}
	} else if !validNewPassword(replacement) {
		return errors.New("Use 24 to 128 characters without leading or trailing spaces.")
	}
	p.mu.Lock()
	defer p.unlock()
	if !allowed(p.values) {
		return errors.New("The current admin password is incorrect.")
	}
	next := p.values
	if replacement == current {
		return errors.New("The admin and SIP passwords must be distinct.")
	}
	// The same SIP password may be entered again to save it with the current realm.
	if (sip == nil || sipUser == "" || sipUser == next.SIPUser) && sha256.Sum256([]byte(replacement)) == next.SIPFingerprint && (sip == nil || next.SIPRealm == sipRealm) {
		return errors.New("Choose a new password distinct from the current SIP password.")
	}
	next.AccountSIP = maps.Clone(next.AccountSIP)
	for account, route := range next.AccountSIP {
		if route.Fingerprint == sha256.Sum256([]byte(replacement)) || (sip != nil && route.User == sipUser) {
			if route.parked() && sip != nil && !p.heldLocked(account) {
				// A login parked for an unlinked number gives way to a new
				// shared-line login; it has no route. Changing only the admin
				// password never deletes it, nor does a save once the number
				// has paired again.
				next.dropLogin(account)
				continue
			}
			return errors.New("That username or password is already used by a dedicated SIP line.")
		}
	}
	if sip == nil {
		if setup {
			next.GuidePending = true
			next.Menu.Offer = true
			next.SeenVersion = appVersion // a new installation has nothing new to show
		}
		if next.Household.matches(replacement) {
			return errors.New("Choose a password that is not the household password.")
		}
		next.AdminSetupPending = false
		if err := next.setAdmin(replacement); err != nil {
			return errors.New("Could not generate a password salt.")
		}
	} else {
		if sipUser == "" {
			sipUser = next.SIPUser
		}
		if !digits.MatchString(sipUser) {
			return errors.New("Enter a SIP username containing 1 to 20 digits.")
		}
		if err := next.usernameFree(sipUser, sharedLine); err != nil {
			return err
		}
		next.setSIP(sipUser, replacement)
		next.giveExtensions()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the password in the encrypted database.")
	}
	if sip != nil {
		sip.mu.Lock()
		sip.applyPassword(next)
		sip.mu.Unlock()
	}
	p.values = next
	return nil
}

func (r *registrar) applyPassword(values passwordValues) {
	r.user = values.SIPUser
	r.disabled = values.SharedSIPDisabled
	r.password = ""
	r.sip256, r.sipMD5 = values.SIP256, values.SIPMD5
	r.address = netip.AddrPort{}
	r.bindingExpiry = time.Time{}
	r.nonces = nil
}

func saveAdminFile(path string, value any) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".ringmeow-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	err = encoder.Encode(value)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func (p *adminPasswords) persist(ctx context.Context, values passwordValues) error {
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO ringmeow_credentials (id, value) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET value=excluded.value`, raw)
	return err
}

func loadAdminPasswords(ctx context.Context, db *sql.DB, legacyPath, user, admin, sip string) (*adminPasswords, error) {
	return loadAdminPasswordsForSetup(ctx, db, legacyPath, user, admin, sip, false)
}

func loadAdminPasswordsForSetup(ctx context.Context, db *sql.DB, legacyPath, user, admin, sip string, setup bool) (*adminPasswords, error) {
	// A database from before 1.0.5 kept its settings in a table under the
	// product's former name, which is no longer read (owner's decision,
	// 31 Dec 2026). Detect it before touching anything and refuse to start,
	// rather than create the current table or load a stale credentials.json
	// over it and reset the box to a new installation. Its saved data is left
	// untouched so it can still be opened by an older version or exported.
	if legacy, err := tableExists(ctx, db, legacyCredentialsTable); err != nil {
		return nil, err
	} else if legacy {
		if current, err := currentCredentialsPresent(ctx, db); err != nil {
			return nil, err
		} else if !current {
			return nil, errLegacyDatabase
		}
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ringmeow_credentials (id INTEGER PRIMARY KEY CHECK(id=1), value BLOB NOT NULL)`); err != nil {
		return nil, err
	}
	var values passwordValues
	var encoded []byte
	err := db.QueryRowContext(ctx, `SELECT value FROM ringmeow_credentials WHERE id=1`).Scan(&encoded)
	migrate := errors.Is(err, sql.ErrNoRows)
	if err != nil && !migrate {
		return nil, err
	}
	if migrate {
		encoded, err = os.ReadFile(legacyPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, errors.New("cannot read legacy credentials")
		}
	}
	if len(encoded) != 0 && json.Unmarshal(encoded, &values) != nil {
		return nil, errors.New("invalid saved credentials")
	}
	if migrate && os.IsNotExist(err) {
		// Only a fresh installation defaults to accepting non-blocked callers.
		values.AllowAllCalls = true
		values.SharedSIPDisabled = true
		values.OutgoingCalls = true
	}
	if migrate {
		switch {
		case values.Admin == ([32]byte{}):
			values.AdminSetupPending = setup
			if !validAdminPassword(admin) {
				return nil, errors.New("valid initial admin password is required")
			}
			if err = values.setAdmin(admin); err != nil {
				return nil, err
			}
		case values.AdminSalt == ([16]byte{}) && values.matchesAdmin(admin):
			if err = values.setAdmin(admin); err != nil {
				return nil, err
			}
		}
		if values.SIPUser == "" {
			if !validNewPassword(sip) || (admin != "" && sip == admin) {
				return nil, errors.New("distinct initial SIP password is required")
			}
			values.setSIP(user, sip)
		}
	}
	sha, shaErr := hex.DecodeString(values.SIP256)
	md, mdErr := hex.DecodeString(values.SIPMD5)
	if values.Admin == ([32]byte{}) || !digits.MatchString(values.SIPUser) || (migrate && values.SIPUser != user) || shaErr != nil || mdErr != nil || len(sha) != 32 || len(md) != 16 || values.SIPFingerprint == ([32]byte{}) {
		return nil, errors.New("invalid saved credentials")
	}
	if (len(values.MFA.Secret) != 0 && (len(values.MFA.Secret) != 20 || values.MFAVersion == ([16]byte{}))) ||
		len(values.MFA.Recovery) > 8 || (len(values.MFA.Secret) == 0 && len(values.MFA.Recovery) != 0) {
		return nil, errors.New("invalid saved two-step verification settings")
	}
	for _, schedule := range values.DND {
		if schedule.validate() != nil {
			return nil, errors.New("invalid saved Do Not Disturb settings")
		}
	}
	for account, name := range values.AccountNames {
		if !validCallerPolicyIdentity(account) || !validAccountName(name) || name == "" {
			return nil, errors.New("invalid saved account name")
		}
	}
	for device, name := range values.SIPDeviceNames {
		if !validSIPDeviceKey(device) || !validAccountName(name) || name == "" {
			return nil, errors.New("invalid saved SIP device name")
		}
	}
	for account, policy := range values.AccountCallerPolicies {
		if !validCallerPolicyIdentity(account) || policy.validate() != nil {
			return nil, errors.New("invalid saved account caller rules")
		}
	}
	users := map[string]bool{values.SIPUser: true}
	for account, route := range values.AccountSIP {
		if account == "" || !route.valid() || users[route.User] || route.Phone != isPhoneLine(account) || route.Phone && account != phoneLinePrefix+route.User {
			return nil, errors.New("invalid saved account SIP credentials")
		}
		users[route.User] = true
	}
	if !values.validPhoneChoices() {
		return nil, errors.New("invalid saved phone choices")
	}
	p := &adminPasswords{db: db, values: values, resetFor: values.resetCredential()}
	p.publishWebhookState()
	p.publishCallState()
	if migrate {
		if err = p.persist(ctx, values); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *adminPasswords) setCallPolicy(ctx context.Context, allowAll, unlistedVoicemail bool) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	next.AllowAllCalls, next.UnlistedVoicemail = allowAll, unlistedVoicemail
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the call policy.")
	}
	p.values = next
	return nil
}

func (p *adminPasswords) saveOutgoingCalls(ctx context.Context, enabled bool, region, admin string) error {
	p.mu.Lock()
	defer p.unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	next := p.values
	if region != "" && !supportedDiallingRegion(region) {
		return errors.New("Choose a supported dialling country or use international numbers.")
	}
	next.OutgoingCalls = enabled
	next.OutgoingRegion = region
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the outgoing call setting.")
	}
	p.values = next
	return nil
}

func (p *adminPasswords) finishGuide(ctx context.Context) error {
	p.mu.Lock()
	defer p.unlock()
	if !p.values.GuidePending {
		return nil
	}
	next := p.values
	next.GuidePending = false
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	return nil
}

// errLegacyDatabase is returned when the database is from before 1.0.5: its
// credentials live in a table under the product's former name, which is no
// longer read. Such an installation cannot be upgraded directly, so the loader
// refuses to start rather than overwrite its saved settings.
var errLegacyDatabase = errors.New("this installation is from before 1.0.5 and cannot be upgraded directly; its saved settings are left unchanged")

// one-time move: begin
// legacyCredentialsTable is the credentials table name used before 1.0.5.
const legacyCredentialsTable = "whatssip_credentials" // #nosec G101 -- a database table name, not a hardcoded credential

// one-time move: end

// tableExists reports whether a table of the given name is present.
func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count)
	return count > 0, err
}

// currentCredentialsPresent reports whether the current credentials table
// exists and already holds the saved row.
func currentCredentialsPresent(ctx context.Context, db *sql.DB) (bool, error) {
	present, err := tableExists(ctx, db, "ringmeow_credentials")
	if err != nil || !present {
		return false, err
	}
	var count int
	err = db.QueryRowContext(ctx, "SELECT count(*) FROM ringmeow_credentials WHERE id=1").Scan(&count)
	return count > 0, err
}
