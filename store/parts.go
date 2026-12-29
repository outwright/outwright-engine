// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// Part is one part of a message fetched by its section (RFC 3501's BODY[<section>]), to show it
// before its whole body is held: the bytes as the server gave them, or decoded when the server
// decoded them (BINARY). The whole body replaces every part.
type Part struct {
	Section string
	Data    []byte
	Decoded bool
}

// maxParts bounds the parts one message holds.
const maxParts = 64

// SetParts keeps the message's parts in place of those held. A message whose body is held keeps
// none: the body is what it shows.
func (s *Store) SetParts(ctx context.Context, message model.MessageID, parts []Part) error {
	if len(parts) > maxParts {
		parts = parts[:maxParts]
	}
	return s.write(ctx, "set parts", func(tx execer) error {
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT body IS NOT NULL FROM message WHERE id = ?`, int64(message)).Scan(&held); err != nil {
			return notFound(err, ErrNoSuchMessage)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_part WHERE message = ?`, int64(message)); err != nil || held {
			return err
		}
		for _, p := range parts {
			data := p.Data
			if data == nil {
				data = []byte{}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_part (message, section, data, decoded) VALUES (?, ?, ?, ?)`,
				int64(message), p.Section, data, p.Decoded); err != nil {
				return err
			}
		}
		return nil
	})
}

// Parts is the message's parts held, by section.
func (s *Store) Parts(ctx context.Context, message model.MessageID) ([]Part, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT section, data, decoded FROM message_part WHERE message = ? ORDER BY rowid LIMIT ?`,
		int64(message), maxParts)
	if err != nil {
		return nil, wrap("parts", err)
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		if err := rows.Scan(&p.Section, &p.Data, &p.Decoded); err != nil {
			return nil, wrap("parts", err)
		}
		out = append(out, p)
	}
	return out, wrap("parts", rows.Err())
}

// Attachment is one attachment of a message as its structure names it, known before its body is
// held.
type Attachment struct {
	Section, Type, Name string
	Size                int
	Inline              bool
}

// maxAttachments bounds the attachments one message is listed with.
const maxAttachments = 256

// SetAttachments keeps the message's attachments in place of those held.
func (s *Store) SetAttachments(ctx context.Context, message model.MessageID, list []Attachment) error {
	return s.SetAttachmentLists(ctx, map[model.MessageID][]Attachment{message: list})
}

// SetAttachmentLists is SetAttachments of several messages in one write (a sync's batch).
func (s *Store) SetAttachmentLists(ctx context.Context, lists map[model.MessageID][]Attachment) error {
	if len(lists) == 0 {
		return nil
	}
	return s.write(ctx, "set attachments", func(tx execer) error {
		for message, list := range lists {
			if len(list) > maxAttachments {
				list = list[:maxAttachments]
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_attachment WHERE message = ?`, int64(message)); err != nil {
				return err
			}
			for _, a := range list {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_attachment (message, section, type, name, size, inline)
					VALUES (?, ?, ?, ?, ?, ?)`, int64(message), a.Section, a.Type, a.Name, max(0, a.Size), a.Inline); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Attachments is the message's attachments as its structure names them, in its order.
func (s *Store) Attachments(ctx context.Context, message model.MessageID) ([]Attachment, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT section, type, name, size, inline FROM message_attachment WHERE message = ?
		ORDER BY rowid LIMIT ?`, int64(message), maxAttachments)
	if err != nil {
		return nil, wrap("attachments", err)
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var a Attachment
		if err := rows.Scan(&a.Section, &a.Type, &a.Name, &a.Size, &a.Inline); err != nil {
			return nil, wrap("attachments", err)
		}
		out = append(out, a)
	}
	return out, wrap("attachments", rows.Err())
}

// maxKeywords bounds the keywords one message keeps.
const maxKeywords = 64

// keywordsOf is what is kept of a message's flags as keywords: every one but the system flags
// with columns of their own, once each, in their order.
func keywordsOf(flags []string) []string {
	out := []string{}
	for _, f := range flags {
		if f == "" || strings.EqualFold(f, `\Seen`) || strings.EqualFold(f, `\Flagged`) || slices.Contains(out, f) {
			continue
		}
		if len(out) == maxKeywords {
			break
		}
		out = append(out, f)
	}
	return out
}

// SetKeywords keeps the keywords of the folder's messages by uid, each in place of those held.
func (s *Store) SetKeywords(ctx context.Context, folder model.FolderID, byUID map[uint32][]string) error {
	return s.write(ctx, "set keywords", func(tx execer) error {
		for uid, flags := range byUID {
			b, err := json.Marshal(keywordsOf(flags))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET keywords = ? WHERE `+byFolderUID,
				string(b), int64(folder), int64(uid)); err != nil {
				return err
			}
		}
		return nil
	})
}

// decodeKeywords is a row's keywords as kept; none for what does not read.
func decodeKeywords(text string) []string {
	var out []string
	if json.Unmarshal([]byte(text), &out) != nil {
		return nil
	}
	return out
}
