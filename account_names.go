package main

import (
	"context"
	"errors"
	"maps"
	"strings"
	"unicode"
	"unicode/utf8"
)

func validAccountName(name string) bool {
	if !utf8.ValidString(name) || len(name) > 240 || utf8.RuneCountInString(name) > 60 || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return false
		}
	}
	return true
}

func (p *adminPasswords) setAccountName(ctx context.Context, identity, name string) error {
	if err := p.saveAccountName(ctx, identity, name); err != nil {
		return err
	}
	// Publish the new name for call events, now that p.mu is released.
	if p.namesChanged != nil {
		p.namesChanged()
	}
	return nil
}

func (p *adminPasswords) saveAccountName(ctx context.Context, identity, name string) error {
	if !validCallerPolicyIdentity(identity) {
		return errors.New("Pair this WhatsApp account first.")
	}
	name = strings.TrimSpace(name)
	if !validAccountName(name) {
		return errors.New("Enter an account name of up to 60 characters.")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.values
	next.AccountNames = maps.Clone(next.AccountNames)
	if name == "" {
		delete(next.AccountNames, identity)
	} else {
		if next.AccountNames == nil {
			next.AccountNames = make(map[string]string)
		}
		next.AccountNames[identity] = name
	}
	if err := p.persist(ctx, next); err != nil {
		return errors.New("Could not save the account name.")
	}
	p.values = next
	return nil
}
