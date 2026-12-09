// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/outwright/outwright-engine/model"
)

// maxAccounts is the most accounts read at once.
const maxAccounts = 1_000

// SaveAccount adds the account or replaces the one with its id. It holds no secret.
func (s *Store) SaveAccount(ctx context.Context, a model.Account) error {
	return s.saveAccount(ctx, a)
}

// ChangeAccount changes the account with its id as it is in the transaction that writes it:
// change is given that account and answers the one to keep, so what was saved meanwhile (a
// signature, an address, the sync's findings) stays unless change itself edits it. ErrNoSuchAccount
// when there is none: an account removed meanwhile is not brought back. What change returns as
// an error is returned, and nothing is kept. An account that now signs in to another mailbox
// (model.SameMailbox) forgets what was held of the old one in the same write (forgetMailbox).
func (s *Store) ChangeAccount(ctx context.Context, id model.AccountID, change func(model.Account) (model.Account, error)) error {
	return s.ChangeAccountWith(ctx, id, change, nil)
}

// ChangeAccountWith is ChangeAccount that keeps the account's settings (key to JSON value, as
// SetAccountSetting) in the same write: all of it is kept, or none.
//
// When the account will sign in to another mailbox, the numbered rows of the old one go first, in
// groups, each folder's sync state forgotten before (dropNumbered): a stop between groups leaves
// the old mailbox held, synced whole again, and the write that changes the account forgets the few
// left. change may so run twice, the first time on the account as held, to see whether it moves.
func (s *Store) ChangeAccountWith(ctx context.Context, id model.AccountID, change func(model.Account) (model.Account, error),
	settings map[string]string) error {
	if err := s.dropOldMailbox(ctx, id, change); err != nil {
		return err
	}
	return s.write(ctx, "change account", func(tx execer) error {
		var data string
		err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ?`, string(id)).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAccount
		}
		if err != nil {
			return err
		}
		current, ok := decodeAccount(data)
		if !ok {
			return fmt.Errorf("%w: its row cannot be read", ErrNoSuchAccount)
		}
		next, err := change(current)
		if err != nil {
			return err
		}
		next.ID = id
		moved := !model.SameMailbox(current, next)
		if moved && next.MailVia == model.MailViaJMAP {
			// Another mailbox's mail comes over IMAP until its server is asked whether it offers
			// JMAP, as an account added is.
			next.MailVia = model.MailViaIMAP
		}
		if err := putAccount(ctx, tx, next); err != nil {
			return err
		}
		if err := putSettings(ctx, tx, id, settings); err != nil {
			return err
		}
		if moved {
			return forgetMailbox(ctx, tx, id)
		}
		return nil
	})
}

// dropOldMailbox is ChangeAccountWith's drop of the old mailbox's numbered rows, in groups, when
// change points the account at another mailbox; nothing when it does not, or refuses.
func (s *Store) dropOldMailbox(ctx context.Context, id model.AccountID, change func(model.Account) (model.Account, error)) error {
	current, err := s.Account(ctx, id)
	if err != nil {
		// The write says so, in its own words.
		return nil
	}
	next, err := change(current)
	if err != nil || model.SameMailbox(current, next) {
		return nil
	}
	folders, err := messageIDs(ctx, s.db, `SELECT id FROM folder WHERE account = ? LIMIT ?`, string(id), maxRows)
	if err != nil {
		return wrap("change account", err)
	}
	for _, f := range folders {
		if _, err := s.dropNumbered(ctx, "change account", model.FolderID(f), nil); err != nil && !errors.Is(err, ErrNoSuchFolder) {
			return err
		}
	}
	return nil
}

// SaveAccountWith is SaveAccount that keeps the account's settings (key to JSON value, as
// SetAccountSetting) in the same write: an account is never held without them.
func (s *Store) SaveAccountWith(ctx context.Context, a model.Account, settings map[string]string) error {
	return s.write(ctx, "save account", func(tx execer) error {
		if err := putAccount(ctx, tx, a); err != nil {
			return err
		}
		return putSettings(ctx, tx, a.ID, settings)
	})
}

// putSettings keeps the account's settings, in key order.
func putSettings(ctx context.Context, tx execer, id model.AccountID, settings map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_setting (account, key, value) VALUES (?, ?, ?)
			ON CONFLICT (account, key) DO UPDATE SET value = excluded.value`, string(id), key, settings[key]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) saveAccount(ctx context.Context, a model.Account) error {
	return s.write(ctx, "save account", func(tx execer) error { return putAccount(ctx, tx, a) })
}

// putAccount writes the account, adding it or replacing the one with its id.
func putAccount(ctx context.Context, tx execer, a model.Account) error {
	if err := a.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("store: save account: %w", err)
	}
	var email, extra sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT a.email, `+ownAddressesColumn+` FROM account a WHERE a.id = ?`, string(a.ID)).
		Scan(&email, &extra)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account (id, email, sort_order, data) VALUES (?, ?, ?, ?)
	ON CONFLICT (id) DO UPDATE SET email = excluded.email, sort_order = excluded.sort_order, data = excluded.data`,
		string(a.ID), a.Email, a.SortOrder, string(data)); err != nil {
		return err
	}
	// The account's events are owned by its addresses: whether each is an invitation the owner
	// declined follows them.
	if email.Valid && !slices.Equal(ownOf(email, extra), a.OwnEmails()) {
		return recomputeHidden(ctx, tx, a.ID)
	}
	return nil
}

// Accounts is every account, in the owner's order. One whose row cannot be read is left out.
func (s *Store) Accounts(ctx context.Context) ([]model.Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM account ORDER BY sort_order, email, id LIMIT ?`, maxAccounts)
	if err != nil {
		return nil, wrap("accounts", err)
	}
	defer rows.Close()
	var out []model.Account
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, wrap("accounts", err)
		}
		if a, ok := decodeAccount(data); ok {
			out = append(out, a)
		}
	}
	return out, wrap("accounts", rows.Err())
}

// Account is one account; ErrNoSuchAccount when there is none, or its row cannot be read.
func (s *Store) Account(ctx context.Context, id model.AccountID) (model.Account, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ?`, string(id)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, ErrNoSuchAccount
	}
	if err != nil {
		return model.Account{}, wrap("account", err)
	}
	a, ok := decodeAccount(data)
	if !ok {
		return model.Account{}, fmt.Errorf("%w: its row cannot be read", ErrNoSuchAccount)
	}
	return a, nil
}

func decodeAccount(data string) (model.Account, bool) {
	var a model.Account
	if json.Unmarshal([]byte(data), &a) != nil || a.ID == "" {
		return model.Account{}, false
	}
	return a, true
}

// SetAccountTenant keeps the tenant of the account's sign-in and nothing else of it, read and
// written in one transaction so an edit made at the same time stays; ErrNoSuchAccount when there is
// no such account (one removed meanwhile is not brought back).
func (s *Store) SetAccountTenant(ctx context.Context, id model.AccountID, tenant string) error {
	return s.write(ctx, "set account tenant", func(tx execer) error {
		var data string
		err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ?`, string(id)).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAccount
		}
		if err != nil {
			return err
		}
		a, ok := decodeAccount(data)
		if !ok {
			return ErrNoSuchAccount
		}
		if a.Tenant == tenant {
			return nil
		}
		a.Tenant = tenant
		out, err := json.Marshal(a)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE account SET data = ? WHERE id = ?`, string(out), string(id))
		return err
	})
}

// RemoveAccount removes the account with its folders, messages, queued changes and standing rules.
func (s *Store) RemoveAccount(ctx context.Context, id model.AccountID) error {
	return s.RemoveAccountTelling(ctx, id, nil)
}

// RemoveAccountTelling is RemoveAccount, told (when not nil) how far it has got, the account's
// messages deleted of all it had: before the first goes, and after every group of them.
func (s *Store) RemoveAccountTelling(ctx context.Context, id model.AccountID, told func(done, total int)) error {
	if told == nil {
		told = func(int, int) {}
	}
	var done, total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM message WHERE account = ?`, string(id)).
		Scan(&total); err != nil {
		return wrap("remove account", err)
	}
	told(done, total)
	// Its mail, events and contacts first, in groups, so the account goes after in one short write.
	for _, table := range []string{"message", "event", "contact"} {
		step := func(ids []int64) func(tx execer, from, to int) error {
			return func(tx execer, from, to int) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id IN (SELECT value FROM json_each(?)) AND account = ?`,
					jsonOf(ids[from:to]), string(id))
				return err
			}
		}
		err := s.eachPage(ctx, "remove account", `SELECT id FROM `+table+` WHERE account = ?`, []any{string(id)},
			func(ids []int64) error {
				return s.inGroupsThen(ctx, "remove account", len(ids), step(ids), func(from, to int) {
					if table != "message" {
						return
					}
					// Mail the sync brought in meanwhile goes too: the total grows with it.
					done += to - from
					total = max(total, done)
					told(done, total)
				})
			})
		if err != nil {
			return err
		}
		// Mail that left the account meanwhile (a sync's expunge) was never deleted here: what was
		// deleted is all there was.
		if table == "message" && done != total {
			told(done, done)
		}
	}
	// The gate's standing rules name the account by id alone: they go with it, so an account
	// brought back under its id (a setup keeps the file's) asks again.
	return s.write(ctx, "remove account", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gate_rules WHERE account = ?`, string(id)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM account WHERE id = ?`, string(id))
		return err
	})
}
