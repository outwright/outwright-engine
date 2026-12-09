// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// The owner's changes that met the server's newer version (a 412), held beside it until the owner
// keeps one of the two, as the app's conflict banner does: Apply again sends the owner's change
// over the server's, Discard keeps the server's.

// ErrNoConflict: the event or contact holds no conflict to resolve.
var ErrNoConflict = errors.New("davsync: no conflict to resolve")

// EventConflicts is the events holding a conflict, in id order.
func (s *Service) EventConflicts(ctx context.Context) ([]model.EventID, error) {
	ids, err := s.cfg.Store.EventConflicts(ctx)
	return ids, requestErr(err)
}

// HeldEventChanges is the owner's changes the event's conflict holds, in order; ErrNoConflict for
// none.
func (s *Service) HeldEventChanges(ctx context.Context, id model.EventID) ([]model.EventEdit, error) {
	held, err := s.cfg.Store.HeldEventConflict(ctx, id)
	switch {
	case err != nil:
		return nil, requestErr(err)
	case len(held) == 0:
		return nil, ErrNoConflict
	}
	return held, nil
}

// ApplyEventConflictAgain queues the owner's held changes again over the server's version.
func (s *Service) ApplyEventConflictAgain(ctx context.Context, id model.EventID) error {
	ctx = ownersOwn(ctx)
	if _, err := s.HeldEventChanges(ctx, id); err != nil {
		return err
	}
	return requestErr(s.cfg.Store.ApplyEventConflictAgain(ctx, id))
}

// DiscardEventConflict keeps the server's version: the owner's held changes go.
func (s *Service) DiscardEventConflict(ctx context.Context, id model.EventID) error {
	ctx = ownersOwn(ctx)
	if _, err := s.HeldEventChanges(ctx, id); err != nil {
		return err
	}
	return requestErr(s.cfg.Store.DiscardEventConflict(ctx, id))
}

// ContactConflicts is the contacts holding a conflict, in id order, each with the owner's
// version as its Conflict.
func (s *Service) ContactConflicts(ctx context.Context) ([]model.Contact, error) {
	ids, err := s.cfg.Store.ContactConflicts(ctx)
	if err != nil {
		return nil, requestErr(err)
	}
	out := make([]model.Contact, 0, len(ids))
	for _, id := range ids {
		c, ok, err := s.cfg.Store.Contact(ctx, id)
		if err != nil {
			return nil, requestErr(err)
		}
		if ok && c.Conflict != nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// heldContact is the contact holding a conflict; ErrNoConflict when it holds none.
func (s *Service) heldContact(ctx context.Context, id model.ContactID) (model.Contact, error) {
	c, ok, err := s.cfg.Store.Contact(ctx, id)
	switch {
	case err != nil:
		return model.Contact{}, requestErr(err)
	case !ok:
		return model.Contact{}, ErrNotFound
	case c.Conflict == nil:
		return model.Contact{}, ErrNoConflict
	}
	return c, nil
}

// ApplyContactConflictAgain queues the owner's held version again over the server's card.
func (s *Service) ApplyContactConflictAgain(ctx context.Context, id model.ContactID) (model.Contact, error) {
	ctx = ownersOwn(ctx)
	c, err := s.heldContact(ctx, id)
	if err != nil {
		return model.Contact{}, err
	}
	return c, requestErr(s.cfg.Store.ApplyContactConflictAgain(ctx, id))
}

// DiscardContactConflict keeps the server's card: the owner's version, and a photo of theirs not
// on the server, go; a server keeping photos apart (Graph) is read for its photo again, as the
// app's Discard does.
func (s *Service) DiscardContactConflict(ctx context.Context, id model.ContactID) (model.Contact, error) {
	ctx = ownersOwn(ctx)
	c, err := s.heldContact(ctx, id)
	if err != nil {
		return model.Contact{}, err
	}
	if err := s.cfg.Store.DiscardContactConflict(ctx, id); err != nil {
		return model.Contact{}, requestErr(err)
	}
	s.FetchContactPhoto(ctx, id)
	return c, nil
}
