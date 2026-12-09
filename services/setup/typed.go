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

// ExportTyped is a setup file sealed with the passphrase the owner typed (ErrWeakPassphrase when it
// is too easy to guess), or with a new one when typed is "": generated is then its words joined by hyphens, for the owner to write down, and ""
// otherwise. items is what went into it.
func (e *Exchange) ExportTyped(ctx context.Context, typed string) (file []byte, generated string, items []Item, err error) {
	var pass adapter.Passphrase
	if typed == "" {
		if pass, err = adapter.GeneratePassphrase(); err != nil {
			return nil, "", nil, err
		}
		generated = pass.Display()
	} else {
		if pass, err = typedPassphrase(typed); err != nil {
			return nil, "", nil, err
		}
		if err = pass.CheckStrength(); err != nil {
			return nil, "", nil, err
		}
	}
	file, items, err = e.Export(ctx, pass)
	if err != nil {
		return nil, "", nil, err
	}
	return file, generated, items, nil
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
	return e.restore(context.WithoutCancel(ctx), p, nil, nil, true), nil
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
