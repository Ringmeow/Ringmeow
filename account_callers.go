package main

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/polymorfa/hypermeow/types"
)

// Rules follow the linked WhatsApp identity, not its editable SIP username.
type accountCallerPolicy struct {
	Mode  string   `json:",omitempty"`
	Allow []caller `json:",omitempty"`
	Block []caller `json:",omitempty"`
}

func (p accountCallerPolicy) effectiveMode() string {
	if p.Mode == "" {
		return "inherit"
	}
	return p.Mode
}
func (p accountCallerPolicy) validate() error {
	switch p.effectiveMode() {
	case "inherit", "allow-list", "all":
	default:
		return errors.New("Choose a valid account call policy.")
	}
	if _, err := indexCallers(p.Allow); err != nil {
		return err
	}
	if _, err := indexCallers(p.Block); err != nil {
		return err
	}
	for _, entry := range p.Block {
		if entry.Important {
			return errors.New("Blocked callers cannot be marked important.")
		}
	}
	return nil
}
func validCallerPolicyIdentity(account string) bool {
	id, err := types.ParseJID(account)
	return err == nil && id.User != "" && (id.Server == types.DefaultUserServer || id.Server == types.HiddenUserServer) && id.ToNonAD().String() == account
}

func (p *adminPasswords) changeAccountPolicy(ctx context.Context, account string, change func(*accountCallerPolicy) error) error {
	if !validCallerPolicyIdentity(account) {
		return errors.New("Pair this WhatsApp account first.")
	}
	p.mu.Lock()
	defer p.unlock()
	next := p.values
	next.AccountCallerPolicies = maps.Clone(next.AccountCallerPolicies)
	if next.AccountCallerPolicies == nil {
		next.AccountCallerPolicies = make(map[string]accountCallerPolicy)
	}
	policy := next.AccountCallerPolicies[account]
	if err := change(&policy); err != nil {
		return err
	}
	if err := policy.validate(); err != nil {
		return err
	}
	next.AccountCallerPolicies[account] = policy
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save account caller rules.")
	}
	p.values = next
	return nil
}

func (p *adminPasswords) setAccountCallerMode(ctx context.Context, account, mode string) error {
	if mode != "inherit" && mode != "allow-list" && mode != "all" {
		return errors.New("Choose a valid account call policy.")
	}
	return p.changeAccountPolicy(ctx, account, func(policy *accountCallerPolicy) error {
		policy.Mode = mode
		return nil
	})
}

func (p *adminPasswords) editAccountCaller(ctx context.Context, account, list, key string, replacement *caller) error {
	return p.changeAccountPolicy(ctx, account, func(policy *accountCallerPolicy) error {
		var rows *[]caller
		switch list {
		case "allow":
			rows = &policy.Allow
		case "block":
			rows = &policy.Block
		default:
			return errors.New("Choose an allow or block list.")
		}
		// Do not mutate a slice visible to other readers of the current settings.
		updated := slices.Clone(*rows)
		if key != "" {
			i := slices.IndexFunc(updated, func(entry caller) bool { return callerKey(entry) == key })
			if i < 0 {
				return errors.New("Caller no longer exists. Reload the page.")
			}
			updated = slices.Delete(updated, i, i+1)
		} else if replacement == nil {
			return errors.New("Choose a caller to remove.")
		}
		if replacement != nil {
			item := *replacement
			if list == "block" {
				item.Important = false
			}
			updated = append(updated, item)
		}
		indexed, err := indexCallers(updated)
		if err != nil {
			return err
		}
		*rows = uniqueCallers(indexed)
		return nil
	})
}

type accountCallerListView struct {
	Kind, Title, Singular string
	Allow                 bool
	Rows                  []caller
}

func accountCallerLists(p accountCallerPolicy) []accountCallerListView {
	return []accountCallerListView{{Kind: "allow", Title: "Account allow list", Singular: "allowed caller", Allow: true, Rows: p.Allow}, {Kind: "block", Title: "Account block list", Singular: "blocked caller", Rows: p.Block}}
}
func (p accountCallerPolicy) EffectiveMode() string { return p.effectiveMode() }
