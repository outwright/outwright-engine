// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// Contacts is the contacts of the books given (nil for all) whose name, organisation or address
// holds text (case and accents ignored; "" for all), by family name, else name. A contact whose
// delete is queued is left out. At most maxRows.
func (s *Store) Contacts(ctx context.Context, books []model.AddressBookID, text string) ([]model.Contact, error) {
	needle := folded(strings.TrimSpace(truncate(text, maxQueryText)))
	all, err := s.contactsWhere(ctx, "contacts", `SELECT `+contactColumns+` FROM contact WHERE `+shownContact+`
		ORDER BY sort_key, id LIMIT ?`, maxRows)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(c model.Contact) bool {
		return (books != nil && !slices.Contains(books, c.AddressBookID)) || (needle != "" && !contactHolds(c.Details, needle))
	}), nil
}
