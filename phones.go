package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A home phone of its own, that is, one that belongs to no WhatsApp account,
// is a saved login like an account's own line, kept among them under this
// prefix and its extension: signing in, passwords and backups work alike.
const phoneLinePrefix = "phone/"

// The shared line's name where lines are chosen (its extension can change).
const sharedLine = "shared"

const (
	usualRingAll = "200" // next to 201, so that one FRITZ!Box dialling rule covers all
	ringAllOff   = "off"
	maxPhones    = 20
)

func isPhoneLine(line string) bool { return strings.HasPrefix(line, phoneLinePrefix) }

// extensionDigits is what can be dialled from phone to phone: shorter than any
// telephone number.
var extensionDigits = regexp.MustCompile(`^[0-9]{2,6}$`)

// reservedNumber reports whether a number is one people may dial for help
// somewhere in the world. It never rings a home phone, also when a login has
// had that number since before phones could call each other: 15, 17 and 18,
// 000, three digits from 100 or 900 up, 18000 and 116 with three more.
func reservedNumber(number string) bool {
	switch len(number) {
	case 2:
		return number == "15" || number == "17" || number == "18"
	case 3:
		return number == "000" || number[0] == '1' || number[0] == '9'
	case 5:
		return number == "18000"
	case 6:
		return strings.HasPrefix(number, "116")
	}
	return false
}

// diallable reports whether phones can call a line by its login name. Any
// login works for signing in; not every one can be an extension.
func (v passwordValues) diallable(number string) bool {
	return extensionDigits.MatchString(number) && !reservedNumber(number) && number != v.Voicemail.DialNumber()
}

// ringAllNumber is dialled to ring every phone, or "" when that is off. The
// usual number gives way to a login or the voicemail number that is the same.
func (v passwordValues) ringAllNumber() string {
	number := v.RingAll
	switch number {
	case "":
		number = usualRingAll
	case ringAllOff:
		return ""
	}
	if number == v.SIPUser || number == v.Voicemail.DialNumber() {
		return ""
	}
	for _, extension := range v.Extensions {
		if extension == number {
			return ""
		}
	}
	for _, saved := range v.AccountSIP {
		if saved.User == number {
			return ""
		}
	}
	return number
}

// line is a saved line by its name, or nil if no phone can sign in on it.
func (c callState) line(name string, shared *registrar) *registrar {
	if name == sharedLine {
		if c.values.SharedSIPDisabled {
			return nil
		}
		return shared
	}
	return c.routes[name]
}

// ringLines is every line that rings for an account, its own first, then the
// phones ticked for it. It is never empty.
func (c callState) ringLines(account string, shared *registrar) []*registrar {
	own, _ := c.accountRoute(account, shared)
	lines := []*registrar{own}
	for _, name := range c.values.Rings[account] {
		if line := c.line(name, shared); line != nil && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return lines
}

// lineName is the name of a line that is in use.
func (c callState) lineName(line, shared *registrar) string {
	if line == shared {
		return sharedLine
	}
	for name, route := range c.routes {
		if route == line {
			return name
		}
	}
	return ""
}

// login is what a line's phone signs in as.
func (v passwordValues) login(name string) string {
	if name == sharedLine {
		return v.SIPUser
	}
	return v.AccountSIP[name].User
}

// extension is a line's number for the other phones: a short one of its own,
// so that the phone's settings stay as they are, or else its login.
func (c callState) extension(name string) string {
	if number := c.values.Extensions[name]; number != "" {
		return number
	}
	return c.values.login(name)
}

// lineNames are the lines that have a login and are not switched off, the
// shared one first.
func (v passwordValues) lineNames() []string {
	names := slices.Sorted(maps.Keys(v.AccountSIP))
	if !v.SharedSIPDisabled {
		names = slices.Insert(names, 0, sharedLine)
	}
	return names
}

// giveExtensions gives every line without one the next free short number, from
// 201 up. A login that is short enough already stays its number. It reports
// whether anything changed.
func (v *passwordValues) giveExtensions() bool {
	changed := false
	for _, name := range v.lineNames() {
		login := v.login(name)
		if v.Extensions[name] != "" || len(login) <= 3 && v.freeExtension(login, name) == nil {
			continue
		}
		for number := 201; number < 1000; number++ {
			if candidate := strconv.Itoa(number); v.freeExtension(candidate, name) == nil {
				v.Extensions = maps.Clone(v.Extensions)
				if v.Extensions == nil {
					v.Extensions = make(map[string]string)
				}
				v.Extensions[name], changed = candidate, true
				break
			}
		}
	}
	return changed
}

// usernameFree says whether a line can sign in with a username: not if another
// line has it as its extension, because phones can dial both.
func (v passwordValues) usernameFree(username, line string) error {
	for name, extension := range v.Extensions {
		if name != line && extension == username {
			return errors.New("Another phone has the extension " + username + ". Choose another username, or change that extension under Phones first.")
		}
	}
	return nil
}

// startExtensions gives lines from before there were extensions theirs.
func (p *adminPasswords) startExtensions(ctx context.Context) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	if !next.giveExtensions() {
		return nil
	}
	return p.saveNow(ctx, next)
}

// setExtension changes the number other phones dial for a line.
func (p *adminPasswords) setExtension(ctx context.Context, name, number string) error {
	p.mu.Lock()
	defer p.unlock()
	if name != sharedLine && p.values.AccountSIP[name].User == "" {
		return errPhoneGone
	}
	if err := p.values.freeExtension(number, name); err != nil {
		return err
	}
	next := p.values
	next.Extensions = maps.Clone(next.Extensions)
	if next.Extensions == nil {
		next.Extensions = make(map[string]string)
	}
	next.Extensions[name] = number
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save the extension.")
	}
	return nil
}

// dialled is which lines a number dialled on a phone rings, if it is an
// extension or the number for all phones. Never the phone itself.
func (c callState) dialled(number string, from, shared *registrar) (lines []*registrar, all, ok bool) {
	if !c.values.diallable(number) {
		return nil, false, false
	}
	for _, called := range []func(string) string{c.extension, c.values.login} { // the login works too
		for _, name := range c.values.lineNames() {
			if called(name) == number {
				return without(from, c.line(name, shared)), false, true
			}
		}
	}
	if number != c.values.ringAllNumber() {
		return nil, false, false
	}
	if !c.values.SharedSIPDisabled {
		lines = append(lines, shared)
	}
	for _, line := range c.routes {
		lines = append(lines, line)
	}
	return without(from, lines...), true, true
}

func without(from *registrar, lines ...*registrar) []*registrar {
	return slices.DeleteFunc(lines, func(line *registrar) bool { return line == nil || line == from })
}

// callsFrom is the account a phone's calls to WhatsApp go out from. It is ""
// if there is none, or if several could be meant. linked are the accounts that
// can be used.
func (c callState) callsFrom(line, shared *registrar, linked []string) (account string, several bool) {
	var here []string
	for _, account := range linked {
		if own, _ := c.accountRoute(account, shared); own == line && line != shared {
			return account, false // the account's own line
		}
		if slices.Contains(c.ringLines(account, shared), line) {
			here = append(here, account)
		}
	}
	if chosen := c.values.CallsFrom[c.lineName(line, shared)]; slices.Contains(here, chosen) {
		return chosen, false
	}
	if len(here) == 1 {
		return here[0], false
	}
	return "", len(here) > 1
}

// lineLabel is what a phone is called: its own name, or that of its device.
func (c callState) lineLabel(name string, device netip.Addr) string {
	if label := c.values.AccountSIP[name].Label; label != "" {
		return label
	}
	return c.values.SIPDeviceNames[device.String()]
}

// lineChoice is a line as the Dashboard offers it.
type lineChoice struct {
	Name      string // "shared", an account or "phone/102"
	Key       string // the same for the browser, without the account
	Extension string
	Login     string // what the phone signs in as
	Label     string // the phone's name, or what the line is for
	Phone     bool   // a phone of its own, that can be removed
	State     string // as in sipDeviceStatus
	Diallable bool   // other phones can dial it
	Ticked    bool
	Own       bool // the account's own line, which always rings
}

// lineChoices lists the lines phones can use, by extension.
func (p *adminPasswords) lineChoices(shared *registrar, accountTitle func(string) string) []lineChoice {
	state := p.forCall()
	names := []string{}
	if !state.values.SharedSIPDisabled {
		names = append(names, sharedLine)
	}
	for name := range state.routes {
		names = append(names, name)
	}
	choices := make([]lineChoice, 0, len(names))
	for _, name := range names {
		line := state.line(name, shared)
		if line == nil {
			continue
		}
		target, status := line.registrationStatus()
		choice := lineChoice{Name: name, Extension: state.extension(name), Login: state.values.login(name), Phone: isPhoneLine(name), State: status, Diallable: state.values.diallable(state.extension(name))}
		device, _ := netip.ParseAddr(target.Host)
		label := state.lineLabel(name, device)
		if label == "" {
			switch {
			case name == sharedLine:
				label = "Shared line"
			case !choice.Phone && accountTitle != nil:
				label = accountTitle(name) + "'s own line"
			}
		}
		choice.Label = label
		choices = append(choices, choice)
	}
	sort.Slice(choices, func(a, b int) bool {
		x, y := choices[a].Extension, choices[b].Extension
		return len(x) < len(y) || len(x) == len(y) && x < y
	})
	return choices
}

// freeExtension says what is wrong with an extension for a line, if anything.
func (v passwordValues) freeExtension(number, except string) error {
	switch {
	case !extensionDigits.MatchString(number):
		return errors.New("Choose an extension of 2 to 6 digits.")
	case reservedNumber(number):
		return errors.New("Choose another extension: " + number + " can be an emergency or service number.")
	case number == v.SIPUser && except != sharedLine:
		return errors.New("Extension " + number + " is already used by the shared line.")
	case (voicemailSettings{On: true, Dial: v.Voicemail.Dial}).DialNumber() == number: // also while it is off
		return errors.New("Extension " + number + " is the number to dial for voicemail.")
	case number == v.ringAllNumber():
		return errors.New("Extension " + number + " is the number that rings all phones.")
	}
	for name, saved := range v.AccountSIP {
		if name != except && saved.User == number {
			return errors.New("Extension " + number + " is already in use.")
		}
	}
	for name, extension := range v.Extensions {
		if name != except && extension == number {
			return errors.New("Extension " + number + " is already in use.")
		}
	}
	return nil
}

// addPhone adds a phone with its own extension and password.
func (p *adminPasswords) addPhone(ctx context.Context, shared *registrar, admin, number, label, password string) error {
	p.mu.Lock()
	defer p.unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	label = strings.TrimSpace(label)
	if !validAccountName(label) {
		return errors.New("Use a name of up to 60 characters.")
	}
	if err := p.values.freeExtension(number, ""); err != nil {
		return err
	}
	phones := 0
	for name := range p.values.AccountSIP {
		if isPhoneLine(name) {
			phones++
		}
	}
	if phones >= maxPhones {
		return errors.New("Ringmeow supports up to 20 phones like this.")
	}
	if !validNewPassword(password) {
		return errors.New("Use a SIP password of 24 to 128 characters without leading or trailing spaces.")
	}
	fingerprint := sha256.Sum256([]byte(password))
	if password == admin || fingerprint == p.values.SIPFingerprint {
		return errors.New("Choose a password distinct from the admin and shared SIP passwords.")
	}
	for _, saved := range p.values.AccountSIP {
		if saved.Fingerprint == fingerprint {
			return errors.New("Choose a password that no other phone has.")
		}
	}
	var credentials passwordValues
	credentials.setSIP(number, password)
	entry := accountSIP{User: number, Label: label, Phone: true, SHA256: credentials.SIP256, MD5: credentials.SIPMD5, Fingerprint: fingerprint, Realm: credentials.SIPRealm}
	next := p.values
	next.AccountSIP = cloneAccountSIP(next.AccountSIP)
	next.AccountSIP[phoneLinePrefix+number] = entry
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save the phone.")
	}
	if p.routes == nil {
		p.routes = make(map[string]*registrar)
	}
	p.routes[phoneLinePrefix+number] = entry.registrar(shared)
	return nil
}

var (
	errPhoneGone       = errors.New("That phone is not in the list any more.")
	errPasswordsDiffer = errors.New("The SIP passwords do not match.")
	errPairFirst       = errors.New("Pair this WhatsApp account before choosing its phones.")
)

// renamePhone names a phone of its own; without a name it shows its device's.
func (p *adminPasswords) renamePhone(ctx context.Context, name, label string) error {
	label = strings.TrimSpace(label)
	if !validAccountName(label) {
		return errors.New("Use a name of up to 60 characters.")
	}
	p.mu.Lock()
	defer p.unlock()
	entry, ok := p.values.AccountSIP[name]
	if !ok || !entry.Phone {
		return errPhoneGone
	}
	next := p.values
	next.AccountSIP = cloneAccountSIP(next.AccountSIP)
	entry.Label = label
	next.AccountSIP[name] = entry
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save the phone's name.")
	}
	return nil
}

// removePhone removes a phone's login and its ticks.
func (p *adminPasswords) removePhone(ctx context.Context, admin, name string) error {
	p.mu.Lock()
	defer p.unlock()
	if !p.values.matchesAdmin(admin) {
		return errors.New("The current admin password is incorrect.")
	}
	if _, ok := p.values.AccountSIP[name]; !ok || !isPhoneLine(name) {
		return errPhoneGone
	}
	next := p.values
	next.AccountSIP = cloneAccountSIP(next.AccountSIP)
	next.dropLogin(name)
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not remove the phone.")
	}
	p.disableRoute(name)
	return nil
}

// dropLogin deletes a line's login and every choice about it, so that a later
// line of the same name starts without them. AccountSIP must be a copy.
func (v *passwordValues) dropLogin(name string) {
	delete(v.AccountSIP, name)
	if v.Extensions[name] != "" {
		v.Extensions = maps.Clone(v.Extensions)
		delete(v.Extensions, name)
	}
	v.forgetLine(name)
}

// forgetLine drops the choices about a line that is gone.
func (v *passwordValues) forgetLine(name string) {
	if len(v.Rings) == 0 && len(v.CallsFrom) == 0 {
		return
	}
	rings := make(map[string][]string, len(v.Rings))
	for account, lines := range v.Rings {
		if kept := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return line == name }); len(kept) != 0 {
			rings[account] = kept
		}
	}
	v.Rings = rings
	v.CallsFrom = maps.Clone(v.CallsFrom)
	delete(v.CallsFrom, name)
}

// setRings saves which phones ring for an account, besides its own line.
func (p *adminPasswords) setRings(ctx context.Context, account string, chosen []string) error {
	if account == "" {
		return errPairFirst
	}
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	next.Rings = maps.Clone(next.Rings)
	if next.Rings == nil {
		next.Rings = make(map[string][]string)
	}
	_, own := p.values.AccountSIP[account]
	var lines []string
	for _, name := range chosen {
		_, saved := p.values.AccountSIP[name]
		if name == account || slices.Contains(lines, name) || name == sharedLine && !own {
			continue // rings already
		}
		if name != sharedLine && !saved {
			return errors.New("One of these phones is not in the list any more. Check the choice and save again.")
		}
		lines = append(lines, name)
	}
	if len(lines) == 0 {
		delete(next.Rings, account)
	} else {
		next.Rings[account] = lines
	}
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save which phones ring.")
	}
	return nil
}

// setCallsFrom saves the accounts phones call out from; "" leaves it open. If
// one of the phones is gone, nothing is changed.
func (p *adminPasswords) setCallsFrom(ctx context.Context, chosen map[string]string) error {
	p.mu.Lock()
	defer p.unlock()
	for line := range chosen {
		if _, saved := p.values.AccountSIP[line]; line != sharedLine && !saved {
			return errPhoneGone
		}
	}
	next := p.values
	next.CallsFrom = maps.Clone(next.CallsFrom)
	if next.CallsFrom == nil {
		next.CallsFrom = make(map[string]string)
	}
	for line, account := range chosen {
		next.CallsFrom[line] = account
		if account == "" {
			delete(next.CallsFrom, line)
		}
	}
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save which accounts the phones call from.")
	}
	return nil
}

// setRingAll saves the number that rings all phones; "" turns it off.
func (p *adminPasswords) setRingAll(ctx context.Context, number string) error {
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	if number == "" {
		next.RingAll = ringAllOff
	} else {
		next.RingAll = ringAllOff // the number of today may be chosen again
		if err := next.freeExtension(number, ""); err != nil {
			return err
		}
		if next.RingAll = number; number == usualRingAll {
			next.RingAll = ""
		}
	}
	if err := p.saveNow(ctx, next); err != nil {
		return errors.New("Could not save the number.")
	}
	return nil
}

// saveNow saves and takes over next. The caller holds p.mu.
func (p *adminPasswords) saveNow(ctx context.Context, next passwordValues) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.persist(ctx, next); err != nil {
		return err
	}
	p.values = next
	return nil
}

// validPhoneChoices checks saved choices. A line that is gone does no harm:
// it rings nowhere.
func (v passwordValues) validPhoneChoices() bool {
	if v.RingAll != "" && v.RingAll != ringAllOff && (!extensionDigits.MatchString(v.RingAll) || reservedNumber(v.RingAll)) {
		return false
	}
	for _, number := range v.Extensions {
		if !extensionDigits.MatchString(number) || reservedNumber(number) {
			return false
		}
	}
	for account := range v.Rings {
		if !validCallerPolicyIdentity(account) {
			return false
		}
	}
	for _, account := range v.CallsFrom {
		if !validCallerPolicyIdentity(account) {
			return false
		}
	}
	return true
}
