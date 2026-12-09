// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// sealingExecer is what a write hands its statements when the store has a sealer, so the package's
// helpers keep decrypted values encrypted without a caller knowing.
type sealingExecer struct {
	execer
	x Sealer
	// draft is KeepDraft's decision for the draft it writes (to be encrypted or not); nil decides
	// from the row.
	draft *bool
}

// sealerOf is the sealer of a write and KeepDraft's decision, if any; nil when the store has none.
func sealerOf(tx execer) (Sealer, *bool) {
	if s, ok := tx.(sealingExecer); ok {
		return s.x, s.draft
	}
	return nil, nil
}

// withDraft is tx deciding the draft it writes: encrypted when seal, else plain.
func withDraft(tx execer, seal bool) execer {
	if s, ok := tx.(sealingExecer); ok {
		s.draft = &seal
		return s
	}
	return tx
}

// sealKind is how a row's decrypted values are kept.
type sealKind int

const (
	// sealNone: the row holds nothing decrypted, or the store has no sealer.
	sealNone sealKind = iota
	// sealReceived: a protected message opened here, or the owner's protected Sent copy; its
	// plain subject is the outer one the server shows, its subject and preview encrypted.
	sealReceived
	// sealDraft: a draft to be encrypted; its body, subject and preview encrypted.
	sealDraft
)

// sealing decides, inside the store and from the row itself, whether the row's values are kept
// encrypted: id is the stored row (0 for one not stored yet), r and facts what is being written.
func sealing(ctx context.Context, tx execer, id int64, r *model.MessageRow, facts *BodyFacts) (sealKind, error) {
	x, draft := sealerOf(tx)
	if x == nil {
		return sealNone, nil
	}
	if draft != nil {
		if *draft {
			return sealDraft, nil
		}
		return sealNone, nil
	}
	if id != 0 {
		var (
			subject, body, protected, decrypted, plainBody bool
			protection                                     sql.NullString
		)
		err := tx.QueryRowContext(ctx, `SELECT m.sealed_subject IS NOT NULL, `+sealedBodyOf("m")+`, m.is_protected,
			m.is_decrypted, m.protection, COALESCE(`+bodyBytesOf("m")+`, 0) > 0 FROM message m WHERE m.id = ?`, id).
			Scan(&subject, &body, &protected, &decrypted, &protection, &plainBody)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sealNone, err
		}
		if body || encrypts(protection) {
			// Held plain from before the store had a sealer: stored encrypted before anything else
			// is written, so nothing new lands beside plain text and nothing plain is left behind.
			if !subject || (!body && plainBody && encrypts(protection)) {
				if err := sealPlainRow(ctx, tx, id, sealDraft); err != nil {
					return sealNone, err
				}
			}
			return sealDraft, nil
		}
		if subject {
			return sealReceived, nil
		}
		if protected && decrypted {
			if err := sealPlainRow(ctx, tx, id, sealReceived); err != nil {
				return sealNone, err
			}
			return sealReceived, nil
		}
	}
	if (r != nil && r.IsProtected && r.IsDecrypted) || (facts != nil && facts.Protected && facts.Decrypted) {
		return sealReceived, nil
	}
	return sealNone, nil
}

// encrypts is whether a kept requirement asks the draft to be encrypted. One that does not read is
// taken as asking it, so a draft is never kept plain on a doubt.
func encrypts(protection sql.NullString) bool {
	if !protection.Valid {
		return false
	}
	var r model.ProtectionRequirement
	if err := json.Unmarshal([]byte(protection.String), &r); err != nil {
		return true
	}
	return r.Kind.Encrypts() && !r.PlainChosen
}

// keepSealed stores the given values of row id encrypted; a nil value is left as it is.
func keepSealed(ctx context.Context, tx execer, id int64, subject, preview *string, body []byte) error {
	x, _ := sealerOf(tx)
	if x == nil {
		return nil
	}
	set := func(column string, plain []byte) error {
		sealed, err := x.Seal(id, plain)
		if err != nil {
			return err
		}
		if column == "sealed_body" {
			return putSealedBody(ctx, tx, id, sealed)
		}
		_, err = tx.ExecContext(ctx, `UPDATE message SET `+column+` = ? WHERE id = ?`, sealed, id)
		return err
	}
	if subject != nil {
		if err := set("sealed_subject", []byte(*subject)); err != nil {
			return err
		}
	}
	if preview != nil {
		if err := set("sealed_preview", []byte(*preview)); err != nil {
			return err
		}
	}
	if body != nil {
		if err := set("sealed_body", body); err != nil {
			return err
		}
	}
	return nil
}

// clearSealed drops the row's encrypted values and fingerprints, for a row now held plain.
func clearSealed(ctx context.Context, tx execer, id int64) error {
	var values, body bool
	err := tx.QueryRowContext(ctx, `SELECT m.sealed_subject IS NOT NULL OR m.sealed_preview IS NOT NULL, `+sealedBodyOf("m")+`
		FROM message m WHERE m.id = ?`, id).Scan(&values, &body)
	if err != nil || !values && !body {
		return ignoreNoRows(err) // nothing was held encrypted, so no fingerprint either
	}
	if values {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET sealed_subject = NULL, sealed_preview = NULL WHERE id = ?`, id); err != nil {
			return err
		}
	}
	if body {
		if err := putSealedBody(ctx, tx, id, nil); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sealed_word WHERE message = ?`, id)
	return err
}

// openedColumn is the row's encrypted column opened, "" when it is not set; errUnopened when it
// cannot be opened now.
func openedColumn(ctx context.Context, tx execer, id int64, column string) (string, error) {
	x, _ := sealerOf(tx)
	if x == nil {
		return "", nil
	}
	var sealed []byte
	err := tx.QueryRowContext(ctx, `SELECT `+column+` FROM message WHERE id = ?`, id).Scan(&sealed)
	if err != nil || sealed == nil {
		return "", ignoreNoRows(err)
	}
	plain, ok := x.Open(id, sealed)
	if !ok {
		return "", errUnopened
	}
	return string(plain), nil
}

// errUnopened is a value kept encrypted that the sealer could not open now.
var errUnopened = errors.New("store: kept encrypted, not opened")

func ignoreNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// keepWords replaces the row's fingerprints of field by those of text, while the sealer makes
// them; when it does not (Plus ended), those made before stay.
func keepWords(ctx context.Context, tx execer, id int64, field WordField, text string) error {
	x, _ := sealerOf(tx)
	if x == nil || !x.Indexes() {
		return nil
	}
	words := x.Words(field, text)
	if len(words) == 0 && len(SearchWords(text)) > 0 {
		return nil // the key is away: the fingerprints made stay
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sealed_word WHERE message = ? AND field = ?`, id, int(field)); err != nil {
		return err
	}
	for _, w := range words {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO sealed_word (message, field, word) VALUES (?, ?, ?)`,
			id, int(field), w); err != nil {
			return err
		}
	}
	return nil
}

// reindexSealed is reindex of a row kept encrypted: its search entry holds only what is not
// protected (the sender and the plain, outer subject), and its words become fingerprints.
func reindexSealed(ctx context.Context, tx execer, id int64, bodyText *string) error {
	var subject, name, email string
	var indexed, junk bool
	err := tx.QueryRowContext(ctx, `SELECT m.subject, m.from_name, m.from_email, m.indexed, COALESCE(f.kind = 'junk', 0)
		FROM message m LEFT JOIN folder f ON f.id = m.folder WHERE m.id = ?`, id).Scan(&subject, &name, &email, &indexed, &junk)
	if err != nil {
		return ignoreNoRows(err)
	}
	if junk {
		// Junk is never searched (indexRow): no entry, nor fingerprints made for it.
		if indexed {
			return unindex(ctx, tx, id)
		}
		return nil
	}
	if indexed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_fts WHERE rowid = ?`, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO message_fts (rowid, subject, sender_name, sender_address, preview, body)
		VALUES (?, ?, ?, ?, '', '')`, id, subject, name, email); err != nil {
		return err
	}
	if err := markIndexed(ctx, tx, id, indexed); err != nil {
		return err
	}
	inner, err := openedColumn(ctx, tx, id, "sealed_subject")
	if errors.Is(err, errUnopened) {
		return nil // the key is away: the fingerprints made stay
	}
	if err != nil {
		return err
	}
	if err := keepWords(ctx, tx, id, WordSubject, inner); err != nil {
		return err
	}
	if bodyText == nil {
		return nil
	}
	preview, err := openedColumn(ctx, tx, id, "sealed_preview")
	if errors.Is(err, errUnopened) {
		return nil
	}
	if err != nil {
		return err
	}
	return keepWords(ctx, tx, id, WordText, preview+" "+*bodyText)
}

// sealPlainRow stores encrypted a row whose decrypted values are held plain (written before the
// store had a sealer): its subject, preview and, for a draft, its body; its words from its search
// entry, since a received message's body is ciphertext.
func sealPlainRow(ctx context.Context, tx execer, id int64, kind sealKind) error {
	var (
		subject, preview string
		body             []byte
		text             sql.NullString
		held             bool
	)
	err := tx.QueryRowContext(ctx, `SELECT m.subject, m.preview, f.body, m.sealed_subject IS NOT NULL FROM message m
		LEFT JOIN message_fts f ON f.rowid = m.id WHERE m.id = ?`, id).Scan(&subject, &preview, &text, &held)
	if err != nil {
		return ignoreNoRows(err)
	}
	if kind == sealDraft {
		parts, err := bodyOf(ctx, tx, id)
		if err != nil {
			return err
		}
		body = parts.body
	}
	var sealedBody []byte
	if kind == sealDraft && len(body) > 0 {
		sealedBody = body
	}
	if held {
		if err := keepSealed(ctx, tx, id, nil, nil, sealedBody); err != nil {
			return err
		}
	} else if err := keepSealed(ctx, tx, id, &subject, &preview, sealedBody); err != nil {
		return err
	}
	if sealedBody != nil {
		if err := putBody(ctx, tx, id, []byte{}); err != nil {
			return err
		}
	}
	// The plain subject held is the decrypted one; the server's outer subject comes back with the
	// next header sync.
	clearSubject := "subject = '', "
	if held {
		clearSubject = ""
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET `+clearSubject+`preview = '' WHERE id = ?`, id); err != nil {
		return err
	}
	words := text.String
	return reindexSealed(ctx, tx, id, &words)
}

// settleSealedSend keeps the Sent copy a sent draft becomes: its body is the copy sent, so the
// draft held encrypted goes; a protected copy keeps its subject and preview encrypted, stored so now
// when the draft was held plain.
func settleSealedSend(ctx context.Context, tx execer, id int64, protected bool) error {
	if x, _ := sealerOf(tx); x == nil {
		return nil
	}
	if err := putSealedBody(ctx, tx, id, nil); err != nil {
		return err
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT sealed_subject IS NOT NULL FROM message WHERE id = ?`, id).Scan(&held); err != nil {
		return ignoreNoRows(err)
	}
	if !protected || held {
		return nil
	}
	return sealPlainRow(ctx, tx, id, sealReceived)
}
