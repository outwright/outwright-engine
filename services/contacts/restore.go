// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// DiscardFailedChange puts a contact back to the server's version, read from the card the store
// keeps: the owner gives up a change the server did not take, so the server's version comes back
// and the change goes. A contact the server never had goes too.
func DiscardFailedChange(ctx context.Context, s *store.Store, id model.ContactID) error {
	held, err := s.ServerCard(ctx, id)
	if err != nil {
		return err
	}
	details, photo, ok := ServerVersion(held)
	if !ok {
		return s.RestoreContactServerVersion(ctx, id, nil, nil)
	}
	return s.RestoreContactServerVersion(ctx, id, &details, photo)
}

// ServerVersion is the details and inline photo of a stored server copy: a vCard, or a Graph
// account's JSON (never mistaken for each other, and with no photo inline); false without a
// readable person card (none, junk, or a group).
func ServerVersion(data []byte) (model.ContactDetails, []byte, bool) {
	if data == nil {
		return model.ContactDetails{}, nil, false
	}
	if fields, ok := graph.FieldsOf(data); ok {
		return GraphDetails(fields), nil, true
	}
	cards, err := vcard.Read(data)
	if err != nil || len(cards) == 0 || cards[0].IsGroup() {
		return model.ContactDetails{}, nil, false
	}
	details, photo := ContactFrom(cards[0])
	return details, photo, true
}
