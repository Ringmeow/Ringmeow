package main

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// phonesView is what the Dashboard shows about extensions.
type phonesView struct {
	Lines   []lineChoice
	RingAll string          // the number that rings all phones, or ""
	Next    string          // a free extension for the next phone
	From    []callsFromLine // phones that ring for several accounts
}

// callsFromLine is a phone whose calls to WhatsApp can go out from more than
// one account.
type callsFromLine struct {
	lineChoice
	Accounts []voicemailAccount
	Chosen   string // the account's ID, or ""
}

// lineKey is a line's name for the browser, which is never sent an account.
func lineKey(name string, linked []voicemailAccount) string {
	for _, account := range linked {
		if account.identity == name {
			return "own-" + account.ID
		}
	}
	if name == sharedLine || isPhoneLine(name) {
		return name
	}
	return "off" // the login of an account that is not linked now
}

func lineFromKey(key string, linked []voicemailAccount) string {
	for _, account := range linked {
		if key == "own-"+account.ID {
			return account.identity
		}
	}
	return key
}

func (p *adminPasswords) phonesView(shared *registrar, linked []voicemailAccount) phonesView {
	names, identities := make(map[string]string), make([]string, 0, len(linked))
	for _, account := range linked {
		names[account.identity] = account.Name
		identities = append(identities, account.identity)
	}
	state := p.forCall()
	view := phonesView{Lines: p.lineChoices(shared, func(identity string) string { return names[identity] }), RingAll: state.values.ringAllNumber()}
	for i := range view.Lines {
		view.Lines[i].Key = lineKey(view.Lines[i].Name, linked)
	}
	for number := 201; number < 1000 && view.Next == ""; number++ {
		p.mu.RLock()
		if p.values.freeExtension(strconv.Itoa(number), "") == nil {
			view.Next = strconv.Itoa(number)
		}
		p.mu.RUnlock()
	}
	for _, choice := range view.Lines {
		line := state.line(choice.Name, shared)
		if own := slices.Contains(identities, choice.Name); own {
			continue // calls from its own account
		}
		row := callsFromLine{lineChoice: choice}
		chosen, _ := state.callsFrom(line, shared, identities)
		for _, account := range linked {
			if slices.Contains(state.ringLines(account.identity, shared), line) {
				row.Accounts = append(row.Accounts, account)
				if account.identity == chosen {
					row.Chosen = account.ID
				}
			}
		}
		if len(row.Accounts) > 1 {
			view.From = append(view.From, row)
		}
	}
	return view
}

// ringChoices is the lines to tick for one account.
func (p *adminPasswords) ringChoices(shared *registrar, account string, lines []lineChoice) []lineChoice {
	state := p.forCall()
	own, _ := state.accountRoute(account, shared)
	rings := state.ringLines(account, shared)
	choices := slices.Clone(lines)
	for i := range choices {
		line := state.line(choices[i].Name, shared)
		choices[i].Own = line == own
		choices[i].Ticked = slices.Contains(rings, line)
	}
	return choices
}

func registerPhones(mux *http.ServeMux, passwords *adminPasswords, shared *registrar, linked func() []voicemailAccount,
	render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	save := func(act func(*http.Request) (string, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if shared == nil {
				http.NotFound(w, r)
				return
			}
			message, err := act(r)
			if err != nil {
				render(w, r, http.StatusBadRequest, err.Error(), false)
				return
			}
			render(w, r, http.StatusOK, message, false)
		}
	}
	mux.HandleFunc("POST /phones/add", save(func(r *http.Request) (string, error) {
		number := strings.TrimSpace(r.PostForm.Get("sip-user"))
		if r.PostForm.Get("replacement") != r.PostForm.Get("confirmation") {
			return "", errPasswordsDiffer
		}
		if err := passwords.addPhone(r.Context(), shared, r.PostForm.Get("current"), number, r.PostForm.Get("name"), r.PostForm.Get("replacement")); err != nil {
			return "", err
		}
		return "Extension " + number + " added. Enter it and its password on the phone. Then choose which accounts ring on it under WhatsApp accounts.", nil
	}))
	mux.HandleFunc("POST /phones/remove", save(func(r *http.Request) (string, error) {
		if err := passwords.removePhone(r.Context(), r.PostForm.Get("current"), r.PostForm.Get("line")); err != nil {
			return "", err
		}
		return "Extension removed. The phone cannot sign in with it any more.", nil
	}))
	mux.HandleFunc("POST /phones/rename", save(func(r *http.Request) (string, error) {
		return "Phone name saved.", passwords.renamePhone(r.Context(), r.PostForm.Get("line"), r.PostForm.Get("name"))
	}))
	mux.HandleFunc("POST /phones/extension", save(func(r *http.Request) (string, error) {
		number := strings.TrimSpace(r.PostForm.Get("number"))
		return "Dial " + number + " on another phone to ring this one.", passwords.setExtension(r.Context(), lineFromKey(r.PostForm.Get("line"), linked()), number)
	}))
	mux.HandleFunc("POST /phones/all", save(func(r *http.Request) (string, error) {
		number := strings.TrimSpace(r.PostForm.Get("number"))
		if err := passwords.setRingAll(r.Context(), number); err != nil {
			return "", err
		}
		if number == "" {
			return "There is no number for ringing all phones now.", nil
		}
		return "Dial " + number + " on any phone to ring all the others.", nil
	}))
	mux.HandleFunc("POST /phones/rings", save(func(r *http.Request) (string, error) {
		// The form names the account whose phones it shows, not only its place in
		// the list: another number may have been linked there since.
		accounts, stamp := linked(), r.PostForm.Get("account")
		at := slices.IndexFunc(accounts, func(a voicemailAccount) bool { return a.ID == stamp })
		if at < 0 {
			return "", errPairFirst
		}
		var lines []string
		for _, key := range r.PostForm["line"] {
			lines = append(lines, lineFromKey(key, accounts))
		}
		return "Saved which phones ring for this account.", passwords.setRings(r.Context(), accounts[at].identity, lines)
	}))
	mux.HandleFunc("POST /phones/calls-from", save(func(r *http.Request) (string, error) {
		chosen, accounts := make(map[string]string), linked()
		for _, account := range accounts {
			chosen[account.ID] = account.identity
		}
		for _, key := range r.PostForm["line"] {
			id := r.PostForm.Get("from-" + key)
			identity, known := chosen[id]
			if id != "" && !known {
				return "", errPairFirst
			}
			if err := passwords.setCallsFrom(r.Context(), lineFromKey(key, accounts), identity); err != nil {
				return "", err
			}
		}
		return "Saved which account each phone calls from.", nil
	}))
}

// extensionStates is the live state of each line, for the open page.
func (p *adminPasswords) extensionStates(shared *registrar, linked []voicemailAccount) map[string]string {
	if shared == nil {
		return nil
	}
	state := p.forCall()
	lines := map[string]*registrar{sharedLine: shared}
	for name, line := range state.routes {
		lines[name] = line
	}
	states := make(map[string]string, len(lines))
	for name, line := range lines {
		if line == nil {
			continue
		}
		key := lineKey(name, linked)
		_, states[key] = line.registrationStatus()
	}
	return states
}
