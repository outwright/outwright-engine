// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// MaxPictureSenders is the most senders the owner always downloads pictures from that are kept.
const MaxPictureSenders = 5000

// ErrPictureSendersFull: the list of picture senders holds MaxPictureSenders already.
var ErrPictureSendersFull = errors.New("store: the list of senders whose pictures are downloaded is full")

// errNoPictureSender: text that is no address or domain (model.PictureSender).
var errNoPictureSender = errors.New("not an address or a domain")

// AllowPictures keeps a sender the owner always downloads pictures from: an address or a domain,
// as model.PictureSender reads it. One kept already is kept as it is.
func (s *Store) AllowPictures(ctx context.Context, sender string) error {
	key, ok := model.PictureSender(sender)
	if !ok {
		return &storeError{op: "allow pictures", err: errNoPictureSender}
	}
	return s.write(ctx, "allow pictures", func(tx execer) error {
		var kept, held int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(sender = ?), 0) FROM picture_sender`, key).
			Scan(&held, &kept); err != nil {
			return err
		}
		if kept > 0 {
			return nil
		}
		if held >= MaxPictureSenders {
			return ErrPictureSendersFull
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO picture_sender (sender) VALUES (?)`, key)
		return err
	})
}

// ForgetPictures takes a sender off the list; one not on it is no error. Text the list would not
// keep now (an entry a later rule refuses) goes by its trimmed, lowercased self, so it can always
// be taken off.
func (s *Store) ForgetPictures(ctx context.Context, sender string) error {
	key, ok := model.PictureSender(sender)
	if !ok {
		key = strings.ToLower(strings.TrimSpace(sender))
	}
	_, err := s.exec(ctx, `DELETE FROM picture_sender WHERE sender IN (?, ?)`, key,
		strings.ToLower(strings.TrimSpace(sender)))
	return wrap("forget pictures", err)
}

// PictureSenders is the list, in order.
func (s *Store) PictureSenders(ctx context.Context) ([]string, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT sender FROM picture_sender ORDER BY sender LIMIT ?`, MaxPictureSenders)
	if err != nil {
		return nil, wrap("picture senders", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var sender string
		if err := rows.Scan(&sender); err != nil {
			return nil, wrap("picture senders", err)
		}
		out = append(out, sender)
	}
	return out, wrap("picture senders", rows.Err())
}

// PicturesAllowed is whether the list names a message's sender, by the From address: the address
// itself, without case, or its domain when vouched (the domain the owner's own server says the
// message passed DMARC for) is that domain. A domain kept by an earlier rule that a later one
// refuses (now told shared) allows nothing.
func (s *Store) PicturesAllowed(ctx context.Context, from, vouched string) (bool, error) {
	names := model.PictureSendersOf(from)
	if len(names) != 2 {
		return false, nil
	}
	domain := names[1]
	if domain != vouched || !model.PictureDomainAllowed(domain) {
		domain = names[0]
	}
	var found int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM picture_sender WHERE sender IN (?, ?)`, names[0], domain).Scan(&found)
	if err != nil {
		return false, wrap("pictures allowed", err)
	}
	return found > 0, nil
}
