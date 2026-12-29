// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// MaxBlockedSenders is the most senders one account blocks.
const MaxBlockedSenders = 1000

// MaxBlockedMoves is the most messages the engine remembers moving for one account; the oldest go.
const MaxBlockedMoves = 10000

// ErrBlockedSendersFull: the account blocks MaxBlockedSenders already.
var ErrBlockedSendersFull = errors.New("store: the account's list of blocked senders is full")

// MaxBlockedMessageID is the longest Message-ID NoteBlockedMove keeps, in bytes (a header line's
// limit, RFC 5322).
const MaxBlockedMessageID = 998

// errNoBlockAddress: text that is no blockable address (model.BlockAddress).
var errNoBlockAddress = errors.New("not a blockable address")

// errNoBlockedMessageID: an empty or overlong Message-ID.
var errNoBlockedMessageID = errors.New("no usable Message-ID")

// BlockSender blocks an address for an account, as of at, and queues it for the server. An
// address model.BlockAddress refuses is refused; one blocked already is kept as it was.
func (s *Store) BlockSender(ctx context.Context, account, address string, at time.Time) error {
	key, ok := model.BlockAddress(address)
	if !ok {
		return &storeError{op: "block sender", err: errNoBlockAddress}
	}
	return s.write(ctx, "block sender", func(tx execer) error {
		var held, kept int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(address = ?), 0) FROM blocked_sender
			WHERE account = ?`, key, account).Scan(&held, &kept); err != nil {
			return err
		}
		if kept > 0 {
			return nil
		}
		if held >= MaxBlockedSenders {
			return ErrBlockedSendersFull
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO blocked_sender (account, address, blocked_at) VALUES (?, ?, ?)`,
			account, key, at.Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO blocked_change (account, address, remove) VALUES (?, ?, 0)
			ON CONFLICT (account, address) DO UPDATE SET remove = 0`, account, key)
		return err
	})
}

// UnblockSender takes an address off an account's list and queues its removal from the server;
// one not on the list is no error. Text the list would not keep now goes by its trimmed,
// lowercased self, so it can always be taken off.
func (s *Store) UnblockSender(ctx context.Context, account, address string) error {
	key, ok := model.BlockAddress(address)
	if !ok {
		key = strings.ToLower(strings.TrimSpace(address))
	}
	if key == "" {
		return nil
	}
	return s.write(ctx, "unblock sender", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM blocked_sender WHERE account = ? AND address = ?`,
			account, key); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO blocked_change (account, address, remove) VALUES (?, ?, 1)
			ON CONFLICT (account, address) DO UPDATE SET remove = 1`, account, key)
		return err
	})
}

// BlockedSenders is an account's list, by address.
func (s *Store) BlockedSenders(ctx context.Context, account string) ([]model.BlockedSender, error) {
	return s.blockedSenders(ctx, `SELECT account, address, blocked_at FROM blocked_sender WHERE account = ?
		ORDER BY address LIMIT ?`, account, MaxBlockedSenders)
}

// AllBlockedSenders is every account's list, by account and address.
func (s *Store) AllBlockedSenders(ctx context.Context) ([]model.BlockedSender, error) {
	return s.blockedSenders(ctx, `SELECT account, address, blocked_at FROM blocked_sender
		ORDER BY account, address`)
}

func (s *Store) blockedSenders(ctx context.Context, query string, args ...any) ([]model.BlockedSender, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap("blocked senders", err)
	}
	defer rows.Close()
	out := []model.BlockedSender{}
	for rows.Next() {
		var b model.BlockedSender
		var at int64
		if err := rows.Scan(&b.Account, &b.Address, &at); err != nil {
			return nil, wrap("blocked senders", err)
		}
		b.BlockedAt = time.Unix(at, 0)
		out = append(out, b)
	}
	return out, wrap("blocked senders", rows.Err())
}

// BlockChanges is an account's changes not yet on its server, by address.
func (s *Store) BlockChanges(ctx context.Context, account string) ([]model.BlockChange, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT address, remove FROM blocked_change WHERE account = ?
		ORDER BY address LIMIT ?`, account, 2*MaxBlockedSenders)
	if err != nil {
		return nil, wrap("block changes", err)
	}
	defer rows.Close()
	out := []model.BlockChange{}
	for rows.Next() {
		var c model.BlockChange
		if err := rows.Scan(&c.Address, &c.Remove); err != nil {
			return nil, wrap("block changes", err)
		}
		out = append(out, c)
	}
	return out, wrap("block changes", rows.Err())
}

// PendingBlockAdds is the addresses an account blocked that have not reached its server yet.
func (s *Store) PendingBlockAdds(ctx context.Context, account string) ([]string, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT address FROM blocked_change WHERE account = ? AND remove = 0
		LIMIT ?`, account, MaxBlockedSenders)
	if err != nil {
		return nil, wrap("pending block adds", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var address string
		if err := rows.Scan(&address); err != nil {
			return nil, wrap("pending block adds", err)
		}
		out = append(out, address)
	}
	return out, wrap("pending block adds", rows.Err())
}

// SettleBlocks takes the server's list after a flush: the changes applied (as they were queued)
// are done, and the account's list becomes the server's, with the changes still queued laid over
// it. A sender listed already keeps when it was blocked; a new one is blocked as of at. Server
// entries model.BlockAddress refuses are left out, and the list stops at MaxBlockedSenders.
func (s *Store) SettleBlocks(ctx context.Context, account string, server []string, applied []model.BlockChange,
	at time.Time) error {
	return s.write(ctx, "settle blocks", func(tx execer) error {
		for _, c := range applied {
			if _, err := tx.ExecContext(ctx, `DELETE FROM blocked_change WHERE account = ? AND address = ? AND remove = ?`,
				account, c.Address, c.Remove); err != nil {
				return err
			}
		}
		pending := map[string]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT address, remove FROM blocked_change WHERE account = ?`, account)
		if err != nil {
			return err
		}
		for rows.Next() {
			var address string
			var remove bool
			if err := rows.Scan(&address, &remove); err != nil {
				rows.Close()
				return err
			}
			pending[address] = remove
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		want := []string{}
		seen := map[string]bool{}
		add := func(address string) {
			if !seen[address] && len(want) < MaxBlockedSenders {
				seen[address] = true
				want = append(want, address)
			}
		}
		for _, entry := range server {
			// A removal still queued keeps the sender off the list.
			if key, ok := model.BlockAddress(entry); ok && !pending[key] {
				add(key)
			}
		}
		for address, remove := range pending {
			if !remove {
				add(address)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM blocked_sender WHERE account = ?
			AND address NOT IN (SELECT value FROM json_each(?))`, account, jsonOf(want)); err != nil {
			return err
		}
		for _, address := range want {
			if _, err := tx.ExecContext(ctx, `INSERT INTO blocked_sender (account, address, blocked_at) VALUES (?, ?, ?)
				ON CONFLICT (account, address) DO NOTHING`, account, address, at.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

// BlockPath is the way an account's blocked senders reach Junk, and whether Outwright made the
// script it keeps them in; undecided until SetBlockPath.
func (s *Store) BlockPath(ctx context.Context, account string) (model.BlockPath, bool, error) {
	var path string
	var made bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT path, made_script FROM block_path WHERE account = ?`, account).
		Scan(&path, &made)
	if errors.Is(err, sql.ErrNoRows) {
		return model.BlockPathUndecided, false, nil
	}
	if err != nil {
		return model.BlockPathUndecided, false, wrap("block path", err)
	}
	return model.BlockPath(path), made, nil
}

// SetBlockPath keeps the way an account's blocked senders reach Junk. A change of path queues
// every sender on the list as an add, so the new path gets them all.
func (s *Store) SetBlockPath(ctx context.Context, account string, p model.BlockPath, madeScript bool) error {
	return s.write(ctx, "set block path", func(tx execer) error {
		var was string
		err := tx.QueryRowContext(ctx, `SELECT path FROM block_path WHERE account = ?`, account).Scan(&was)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO block_path (account, path, made_script) VALUES (?, ?, ?)
			ON CONFLICT (account) DO UPDATE SET path = excluded.path, made_script = excluded.made_script,
				probe_timeouts = 0`,
			account, string(p), madeScript); err != nil {
			return err
		}
		if model.BlockPath(was) == p {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO blocked_change (account, address, remove)
			SELECT account, address, 0 FROM blocked_sender WHERE account = ?
			ON CONFLICT (account, address) DO UPDATE SET remove = 0`, account)
		return err
	})
}

// BlockedMoved is whether the engine noted moving the message with messageID to Junk for a
// blocked sender (NoteBlockedMove).
func (s *Store) BlockedMoved(ctx context.Context, account, messageID string) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM blocked_move WHERE account = ? AND message_id = ?`,
		account, messageID).Scan(&n)
	return n > 0, wrap("blocked moved", err)
}

// NoteBlockedMove notes that the engine moved the message with messageID to Junk for a blocked
// sender, as of at: true the first time, false when it had moved it before. It remembers
// MaxBlockedMoves per account, the oldest going first. An empty or overlong Message-ID is refused.
func (s *Store) NoteBlockedMove(ctx context.Context, account, messageID string, at time.Time) (bool, error) {
	if messageID == "" || len(messageID) > MaxBlockedMessageID {
		return false, &storeError{op: "note blocked move", err: errNoBlockedMessageID}
	}
	first := false
	err := s.write(ctx, "note blocked move", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO blocked_move (account, message_id, moved_at) VALUES (?, ?, ?)
			ON CONFLICT (account, message_id) DO NOTHING`, account, messageID, at.Unix())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		first = true
		_, err = tx.ExecContext(ctx, `DELETE FROM blocked_move WHERE account = ? AND message_id IN (
			SELECT message_id FROM blocked_move WHERE account = ? ORDER BY moved_at DESC, message_id DESC
			LIMIT -1 OFFSET ?)`, account, account, MaxBlockedMoves)
		return err
	})
	return first && err == nil, err
}

// NoteBlockProbe notes how a look for the account's block path that decided nothing ended: timedOut
// when the server never answered at all. It answers how many such looks in a row timed out; any
// other end starts the count again.
func (s *Store) NoteBlockProbe(ctx context.Context, account string, timedOut bool) (int, error) {
	n := 0
	err := s.write(ctx, "note block probe", func(tx execer) error {
		if !timedOut {
			_, err := tx.ExecContext(ctx, `UPDATE block_path SET probe_timeouts = 0 WHERE account = ?`, account)
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO block_path (account, path, probe_timeouts) VALUES (?, '', 1)
			ON CONFLICT (account) DO UPDATE SET probe_timeouts = probe_timeouts + 1
			RETURNING probe_timeouts`, account).Scan(&n)
	})
	return n, err
}

// ResetBlockPath makes the account's block path undecided again, as when its servers or its
// sign-in changed: the next flush looks for a path anew, with no timeouts counted, and every
// sender on the list is queued as an add, so the path found gets them all.
func (s *Store) ResetBlockPath(ctx context.Context, account string) error {
	return s.write(ctx, "reset block path", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE block_path SET path = '', made_script = 0, probe_timeouts = 0
			WHERE account = ?`, account); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO blocked_change (account, address, remove)
			SELECT account, address, 0 FROM blocked_sender WHERE account = ?
			ON CONFLICT (account, address) DO UPDATE SET remove = 0`, account)
		return err
	})
}
