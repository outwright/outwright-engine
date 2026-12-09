// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// An account in the file that this device already has: updated with what the owner chose, or
// left as it is when the owner left it off.

// hereAccounts is the accounts this device has, by address and by id; each is updated once.
type hereAccounts struct {
	byAddress map[string]model.Account
	byID      map[model.AccountID]model.Account
	updated   map[string]bool
}

// importHere handles an entry for an account left off or already here, and reports it; false for
// one to add.
func (p *AccountsPart) importHere(ctx context.Context, e entry, here *hereAccounts, c Choices, r *Report) bool {
	item := accountItemOf(e.account)
	address := strings.ToLower(e.account.Email)
	// Left off: not added, and one already here is left as it is.
	if c.LeavesOff(address) {
		r.Skipped = append(r.Skipped, Skip{Item: item, Reason: LeftOff})
		return true
	}
	if a, ok := here.byAddress[address]; ok && !here.updated[address] {
		here.updated[address] = true
		_, sameID := here.byID[normalID(e.account.ID)]
		p.update(ctx, a, sameID, e, c, r)
		return true
	}
	if a, ok := here.byID[normalID(e.account.ID)]; ok {
		filled, failed := p.fillSecret(a, e)
		switch {
		case filled:
			r.Restored = append(r.Restored, item)
		case failed:
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
		default:
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: AlreadyHere})
		}
		return true
	}
	return false
}

type secretOutcome int

const (
	secretNone secretOutcome = iota
	secretReplaced
	secretFilled
	secretFailed
)

// update is an account already here by its address: its secret replaced when the owner chose the
// file's, or filled in when it has none (the same id, as after a backup restored without its
// secret store); its servers when the owner chose the file's; and its signature taken where the
// rule says. Reported once: failed when the secret store or the store refused, replaced when
// anything was taken from the file, restored when the secret was filled in, already here
// otherwise.
func (p *AccountsPart) update(ctx context.Context, here model.Account, sameID bool, e entry, c Choices, r *Report) {
	item := accountItemOf(e.account)
	address := strings.ToLower(here.Email)
	secret := secretNone
	if file, ok := p.replacement(here, e); ok && c.Replaces(passwordID(address)) {
		secret = secretFailed
		if p.keep(file, here) {
			secret = secretReplaced
		}
	} else if sameID {
		switch filled, failed := p.fillSecret(here, e); {
		case filled:
			secret = secretFilled
		case failed:
			secret = secretFailed
		}
	}
	// What the file gives is taken into the account as it is when it is written: what changed here
	// meanwhile stays, and an account removed meanwhile is not brought back.
	take := func(current model.Account) (model.Account, bool) {
		updated, taken := current, false
		if servers, ok := p.withServers(current, e.account, c); ok {
			updated, taken = servers, true
		}
		if signature, ok := p.signatureFor(current, e.account, c); ok {
			updated.Signature, updated.SignatureIsDefault, taken = signature, false, true
		}
		if more := otherAddresses(updated, e.account); len(more) > 0 {
			updated.Addresses, taken = append(slices.Clone(updated.Addresses), more...), true
		}
		return updated, taken
	}
	_, taken := take(here)
	var written model.Account
	saveFailed := taken && p.cfg.Store.ChangeAccount(ctx, here.ID, func(current model.Account) (model.Account, error) {
		updated, _ := take(current)
		written = updated
		return updated, nil
	}) != nil
	// The account's secret goes along to the servers the owner took from the file.
	if taken && !saveFailed && (written.IMAP.Host != here.IMAP.Host || written.SMTP.Host != here.SMTP.Host) {
		saveFailed = !p.rebind(here, written)
	}
	switch {
	case secret == secretFailed || saveFailed:
		r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
	case secret == secretReplaced || taken:
		r.Replaced = append(r.Replaced, item)
	case secret == secretFilled:
		r.Restored = append(r.Restored, item)
	default:
		r.Skipped = append(r.Skipped, Skip{Item: item, Reason: AlreadyHere})
	}
}

// otherAddresses is the file's extra sender addresses the account here does not have, within what
// it can keep. The device that wrote the file checked them with the server.
func otherAddresses(here, file model.Account) []model.SenderAddress {
	var out []model.SenderAddress
	for _, s := range file.Addresses {
		if len(here.Addresses) >= model.MaxSenderAddresses {
			break
		}
		if _, ok := here.Sender(s.Email); !ok {
			out = append(out, s)
			here.Addresses = append(slices.Clone(here.Addresses), s)
		}
	}
	return out
}
