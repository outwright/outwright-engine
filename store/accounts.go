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
		err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ? AND id NOT IN (SELECT account FROM account_leaving)`, string(id)).Scan(&data)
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
	folders, err := messageIDs(ctx, s.readDB(ctx), `SELECT id FROM folder WHERE account = ? LIMIT ?`, string(id), maxRows)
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
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT data FROM account WHERE id NOT IN (SELECT account FROM account_leaving) ORDER BY sort_order, email, id LIMIT ?`, maxAccounts)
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
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT data FROM account WHERE id = ? AND id NOT IN (SELECT account FROM account_leaving)`, string(id)).Scan(&data)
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
		err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ? AND id NOT IN (SELECT account FROM account_leaving)`, string(id)).Scan(&data)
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

// LeavingAccount is an account being removed: gone from Accounts, its mail deleted in groups.
// Deleted is how many of its messages are gone, of the Total it had when its removal began.
type LeavingAccount struct {
	ID             model.AccountID
	Email          string
	Deleted, Total int
}

// opRemove is the write gate's name of a group of an account's removal.
const opRemove = "remove account"

// hiddenAccounts is the ids of the accounts being removed or turned off on this device, for the
// reads that span every account to leave out: both tables are small, so it costs them nothing
// that grows with the mailbox.
const hiddenAccounts = `(SELECT account FROM account_leaving UNION SELECT account FROM account_off)`

// listedEvent is an event of an account not hidden, or of a subscribed calendar (no account).
const listedEvent = `(e.account IS NULL OR e.account NOT IN ` + hiddenAccounts + `)`

// LeaveAccount marks the account as leaving, in one short write, before any of it is deleted: from
// then on Accounts and Account leave it out, so nothing syncs it, and its removal goes on
// (RemoveAccountTelling, or the store's upkeep) until it is gone. An account already leaving
// stays as it was; one not here is ErrNoSuchAccount.
func (s *Store) LeaveAccount(ctx context.Context, id model.AccountID) error {
	err := s.write(ctx, "leave account", func(tx execer) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM account WHERE id = ?`, string(id)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAccount
		}
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO account_leaving (account, total)
			SELECT ?, (SELECT COUNT(*) FROM message WHERE account = ?)
			WHERE NOT EXISTS (SELECT 1 FROM account_leaving WHERE account = ?)`, string(id), string(id), string(id))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		// Its calendars and address books go from every view at once; they go for good with it.
		if _, err := tx.ExecContext(ctx, `UPDATE calendar SET gone = 1 WHERE account = ?`, string(id)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE address_book SET gone = 1 WHERE account = ?`, string(id))
		return err
	})
	if err == nil {
		s.wantUpkeep()
	}
	return err
}

// Leaving is every account being removed, with how far its removal has got.
func (s *Store) Leaving(ctx context.Context) ([]LeavingAccount, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT a.id, a.email, l.total, l.deleted
		FROM account a JOIN account_leaving l ON l.account = a.id ORDER BY a.sort_order, a.email, a.id LIMIT ?`, maxAccounts)
	if err != nil {
		return nil, wrap("leaving accounts", err)
	}
	defer rows.Close()
	var out []LeavingAccount
	for rows.Next() {
		var (
			l  LeavingAccount
			id string
		)
		if err := rows.Scan(&id, &l.Email, &l.Total, &l.Deleted); err != nil {
			return nil, wrap("leaving accounts", err)
		}
		l.ID = model.AccountID(id)
		// Mail a sync brought in as the removal began goes too: the total grows with it.
		l.Total = max(l.Total, l.Deleted)
		out = append(out, l)
	}
	return out, wrap("leaving accounts", rows.Err())
}

// RemoveAccount removes the account with its folders, messages, queued changes and standing rules.
func (s *Store) RemoveAccount(ctx context.Context, id model.AccountID) error {
	return s.RemoveAccountTelling(ctx, id, nil)
}

// RemoveAccountTelling is RemoveAccount, told (when not nil) how far it has got, the account's
// messages deleted of all it had: before the first group goes, and after every group. It marks
// the account leaving first (LeaveAccount), then deletes it a group at a time (removeGroup), each
// group its own transaction: a removal cut off (its ctx ended) leaves the account leaving, and the
// next removal of it, or the store's upkeep, goes on from there.
func (s *Store) RemoveAccountTelling(ctx context.Context, id model.AccountID, told func(done, total int)) error {
	if err := s.LeaveAccount(ctx, id); err != nil {
		return err
	}
	return s.FinishRemovingAccount(ctx, id, told)
}

// FinishRemovingAccount deletes what is left of an account leaving (LeaveAccount) and the account,
// told as RemoveAccountTelling is; an account the upkeep finished meanwhile is done.
func (s *Store) FinishRemovingAccount(ctx context.Context, id model.AccountID, told func(done, total int)) error {
	if told == nil {
		told = func(int, int) {}
	}
	// One removal at a time: the upkeep's holds it for one group at most (leavingStep).
	s.removing.Lock()
	defer s.removing.Unlock()
	done, total, err := s.removalProgress(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		// The upkeep finished it meanwhile.
		return nil
	}
	if err != nil {
		return wrap("remove account", err)
	}
	told(done, total)
	for {
		deleted, gone, err := s.removeGroup(ctx, id)
		if err != nil {
			return err
		}
		if gone {
			// Mail that left the account meanwhile (a sync's expunge) was never deleted here: what
			// was deleted is all there was.
			if done != total {
				told(done, done)
			}
			return nil
		}
		if deleted > 0 {
			done += deleted
			total = max(total, done)
			told(done, total)
		}
	}
}

// removalProgress is how far a leaving account's removal has got: its messages deleted of all it
// had. sql.ErrNoRows when it is gone.
func (s *Store) removalProgress(ctx context.Context, id model.AccountID) (done, total int, err error) {
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT COALESCE(l.total, 0), COALESCE(l.deleted, 0)
		FROM account a LEFT JOIN account_leaving l ON l.account = a.id WHERE a.id = ?`,
		string(id)).Scan(&total, &done)
	return done, max(total, done), err
}

// removeGroup deletes the next group of a leaving account: its events, then its contacts (few, and
// cheap, so none of them lingers where reminders or contacts are read), then its messages, as many as the removal's sizer gives, in one transaction; then, with none left, its
// standing rules and the account itself, in one short write (gone). deleted is how many of its
// messages the group took.
func (s *Store) removeGroup(ctx context.Context, id model.AccountID) (deleted int, gone bool, err error) {
	sizer := s.sizer(classOf(ctx), opRemove)
	n := max(1, sizer.size())
	for _, table := range []string{"event", "contact", "message"} {
		ids, err := s.someIDs(ctx, `SELECT id FROM `+table+` WHERE account = ? ORDER BY id LIMIT ?`, string(id), n)
		if err != nil {
			return 0, false, wrap("remove account", err)
		}
		if len(ids) == 0 {
			continue
		}
		err = s.writeRows(ctx, opRemove, len(ids), func(tx execer) error {
			return sizer.group(len(ids), func() error {
				res, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id IN (SELECT value FROM json_each(?)) AND account = ?`,
					jsonOf(ids), string(id))
				if err != nil || table != "message" {
					return err
				}
				// Mail that left the account meanwhile (a sync's expunge) is not counted.
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				deleted = int(n)
				_, err = tx.ExecContext(ctx, `UPDATE account_leaving SET deleted = deleted + ? WHERE account = ?`, n, string(id))
				return err
			})
		})
		return deleted, false, err
	}
	// The gate's standing rules name the account by id alone: they go with it, so an account
	// brought back under its id (a setup keeps the file's) asks again.
	return 0, true, s.write(ctx, "remove account", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gate_rules WHERE account = ?`, string(id)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM account WHERE id = ?`, string(id))
		return err
	})
}

// someIDs is the ids query selects, its last argument the most it gives.
func (s *Store) someIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// leavingStep is one group of the upkeep's removals: the next group of an account left leaving by a
// removal cut off (removeGroup), in the class of the rest of the owner's change, so it goes after
// the owner's writes and before sync's. done when no account is leaving, or a removal of the
// owner's holds it (that removal finishes it).
func (s *Store) leavingStep(ctx context.Context) (bool, error) {
	var id string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT account FROM account_leaving ORDER BY account LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, wrap("remove account", err)
	}
	if !s.removing.TryLock() {
		return true, nil
	}
	defer s.removing.Unlock()
	_, _, err = s.removeGroup(OwnersRest(ctx), model.AccountID(id))
	return false, err
}
