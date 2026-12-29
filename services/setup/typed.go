// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"strings"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
)

// The ways a setup file or a move fails that a command tells apart: the adapter's, named here so
// the layers above it need not import it.
var (
	ErrWrongPassphrase = adapter.ErrWrongPassphrase
	ErrWeakPassphrase  = adapter.ErrWeakPassphrase
	ErrMalformed       = adapter.ErrMalformed
	ErrTooLarge        = adapter.ErrTooLarge
	ErrUnsupported     = adapter.ErrUnsupported
	ErrHandshakeFailed = adapter.ErrHandshakeFailed
	ErrStopped         = adapter.ErrStopped
	ErrTimedOut        = adapter.ErrTimedOut
	ErrConnectionLost  = adapter.ErrConnectionLost
)

// ErrNotAPassphrase is a passphrase typed that is nothing, or more than a passphrase can be.
var ErrNotAPassphrase = errors.New("setup: not a passphrase")

// typedPassphrase reads what the owner typed.
func typedPassphrase(typed string) (adapter.Passphrase, error) {
	p, err := adapter.ParsePassphrase(typed)
	if err != nil {
		return adapter.Passphrase{}, ErrNotAPassphrase
	}
	return p, nil
}

// CheckTyped is nil for a passphrase the owner typed that is strong enough to lock secrets with,
// the check a setup file's passphrase gets: ErrNotAPassphrase for none, ErrWeakPassphrase for one
// too easy to guess. Another copy of secrets (the OpenPGP keys) asks the same.
func CheckTyped(typed string) error {
	pass, err := typedPassphrase(typed)
	if err != nil {
		return err
	}
	return pass.CheckStrength()
}

// SuggestedWords is at most limit words of the passphrase's list that begin with prefix (case does
// not matter), in the list's order, never a hyphenated one: what a screen suggests while a
// passphrase is typed. An empty prefix suggests none.
func SuggestedWords(prefix string, limit int) []string {
	prefix = strings.ToLower(prefix)
	words, err := adapter.WordList()
	found := []string{}
	if prefix == "" || err != nil {
		return found
	}
	for _, w := range words {
		if len(found) >= limit {
			break
		}
		if strings.HasPrefix(w, prefix) && !strings.Contains(w, "-") {
			found = append(found, w)
		}
	}
	return found
}

// ExportTyped is a setup file sealed with the passphrase the owner typed: ErrNotAPassphrase for
// none (a passphrase is never made for the owner), ErrWeakPassphrase when it is too easy to guess.
// items is what went into it.
func (e *Exchange) ExportTyped(ctx context.Context, typed string) (file []byte, items []Item, err error) {
	pass, err := typedPassphrase(typed)
	if err != nil {
		return nil, nil, err
	}
	if err = pass.CheckStrength(); err != nil {
		return nil, nil, err
	}
	return e.Export(ctx, pass)
}

// ImportHandover opens file with the passphrase and brings everything in it here asking nothing:
// every account comes, as the phone's move onto its new engine needs (the file is the same
// device's own). What is here already is kept as it is, so a handover tried again (the first was
// cut short) never takes back what the owner changed since: only what is missing is filled in. Only
// the owner's own connection asks for it.
func (e *Exchange) ImportHandover(ctx context.Context, file []byte, typed string) (Report, error) {
	ctx = model.BackgroundOf(ctx)
	pass, err := typedPassphrase(typed)
	if err != nil {
		return Report{}, err
	}
	b, err := adapter.ReadBundle(file, pass)
	if err != nil {
		return Report{}, err
	}
	p := e.Preview(ctx, b)
	return e.restore(context.WithoutCancel(ctx), p, nil, nil, Choices{Handover: true, File: true}), nil
}

// ImportTyped opens file with the passphrase the owner typed and brings it here as Run does. A
// file that does not open asks nothing and adds nothing.
func (e *Exchange) ImportTyped(ctx context.Context, file []byte, typed string, a Asker) (Report, error) {
	ctx = model.BackgroundOf(ctx)
	pass, err := typedPassphrase(typed)
	if err != nil {
		return Report{}, err
	}
	b, err := adapter.ReadBundle(file, pass)
	if err != nil {
		return Report{}, err
	}
	return e.Run(ctx, b, a)
}

// PassphraseStrength is how far a passphrase being typed has got toward a setup file's floor, in
// percent from 0 to 100, and whether it is there: 100 exactly when a file made with it would take it.
func PassphraseStrength(text string) (share int, enough bool) {
	share = adapter.StrengthShare(text)
	return share, share >= 100
}
