// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// ErrNoGraph: the account's provider has no Graph here, so its calendars or contacts cannot come
// over Graph.
var ErrNoGraph = errors.New("davsync: the account's provider has no Graph here")

// ErrOtherAddress: the address waiting for the owner's yes is not the one the owner answered.
var ErrOtherAddress = errors.New("davsync: another address is waiting")

// SetCalendarOn turns the account's calendar on or off (AccountSettings.setCalendarOn). Off: the
// CalDAV address is kept but unused, none is looked for, an address waiting for the owner is
// dropped, and the calendars held here go with their unsent changes (the server keeps them);
// the CalDAV server is asked nothing more. On: the address kept is used, or one is looked for
// again on the next refresh. A sync of the calendar under way is stopped at once.
func (s *Service) SetCalendarOn(ctx context.Context, id model.AccountID, on bool) error {
	return s.setOn(ctx, id, true, on)
}

// SetContactsOn turns the account's contacts on or off, as SetCalendarOn does the calendar.
func (s *Service) SetContactsOn(ctx context.Context, id model.AccountID, on bool) error {
	return s.setOn(ctx, id, false, on)
}

func (s *Service) setOn(ctx context.Context, id model.AccountID, calendars, on bool) error {
	_, err := s.edit(ctx, id, func(a *model.Account) error {
		_, waiting, off := davSide(a, calendars)
		if !on {
			*waiting = ""
		}
		*off = !on
		return nil
	})
	if err != nil {
		return err
	}
	if on {
		s.LookForDAVAgain(id)
		return nil
	}
	return s.clearInTurn(ctx, id, calendars)
}

// SetCalendarVia is which protocol the account's calendars come over: Graph only where its
// provider has a Graph here (ErrNoGraph). A change drops the calendars the other protocol brought,
// with their unsent changes, and the next refresh brings them over the new one.
func (s *Service) SetCalendarVia(ctx context.Context, id model.AccountID, via model.CalendarVia) error {
	return s.setVia(ctx, id, true, func(a *model.Account) bool {
		if a.CalendarVia == via {
			return false
		}
		a.CalendarVia = via
		return true
	}, via == model.CalendarViaGraph)
}

// SetContactsVia is which protocol the account's contacts come over, as SetCalendarVia.
func (s *Service) SetContactsVia(ctx context.Context, id model.AccountID, via model.ContactsVia) error {
	return s.setVia(ctx, id, false, func(a *model.Account) bool {
		if a.ContactsVia == via {
			return false
		}
		a.ContactsVia = via
		return true
	}, via == model.ContactsViaGraph)
}

// errSame is an edit that changes nothing: nothing is written.
var errSame = errors.New("davsync: nothing to change")

func (s *Service) setVia(ctx context.Context, id model.AccountID, calendars bool, set func(*model.Account) bool, graph bool) error {
	_, err := s.edit(ctx, id, func(a *model.Account) error {
		if graph && s.cfg.GraphBases[a.Provider] == "" {
			return ErrNoGraph
		}
		if !set(a) {
			return errSame
		}
		return nil
	})
	if errors.Is(err, errSame) {
		return nil
	}
	if err != nil {
		return err
	}
	s.LookForDAVAgain(id)
	return s.clearInTurn(ctx, id, calendars)
}

// SideChanged is what follows an account kept with another CalDAV (calendars) or CardDAV address
// (accounts.ApplyDAVAddress): its syncers follow at once, a side left without an address drops what
// it held here, and one left on without an address is looked for on the next refresh.
func (s *Service) SideChanged(ctx context.Context, a model.Account, calendars bool) error {
	s.syncersFor(a)
	if inUse, _, off := davSide(&a, calendars); *inUse == "" && !*off {
		s.LookForDAVAgain(a.ID)
	}
	if leftOff(a, calendars) {
		return s.clearInTurn(ctx, a.ID, calendars)
	}
	return nil
}

// ConfirmDAV is the owner's answer to the CalDAV (calendars) or CardDAV address found off the
// account's domain (AccountSettings.confirm/decline), the one asked about (address): a yes uses it
// from the next sync on; a no drops it, no password goes there and none is looked for again, and the
// side is off when that leaves it no address, what it held going with it. Another address waiting by
// then is ErrOtherAddress, and nothing is kept; with none waiting, a yes keeps the account as it is.
// The account as kept is answered.
func (s *Service) ConfirmDAV(ctx context.Context, id model.AccountID, calendars, yes bool, address string) (model.Account, error) {
	kept, err := s.edit(ctx, id, func(a *model.Account) error {
		inUse, waiting, off := davSide(a, calendars)
		switch {
		case yes && *waiting == "":
			return errSame
		case *waiting != address:
			return ErrOtherAddress
		case yes:
			*inUse, *waiting, *off = *waiting, "", false
		default:
			*waiting, *off = "", *inUse == ""
		}
		return nil
	})
	if errors.Is(err, errSame) {
		return s.cfg.Store.Account(ctx, id)
	}
	if err != nil {
		return model.Account{}, err
	}
	if leftOff(kept, calendars) {
		return kept, s.clearInTurn(ctx, id, calendars)
	}
	return kept, nil
}

// davSide is the account's address in use, the one waiting for a yes, and whether the side is
// off: its calendars' (CalDAV) or its contacts' (CardDAV).
func davSide(a *model.Account, calendars bool) (inUse, waiting *string, off *bool) {
	if calendars {
		return &a.CalDAV, &a.CalDAVUnconfirmed, &a.CalDAVOff
	}
	return &a.CardDAV, &a.CardDAVUnconfirmed, &a.CardDAVOff
}

// leftOff is whether what the side holds here goes: it is left without an address in use, or off.
// A side that comes over Graph keeps what Graph brought: its DAV address is not what it syncs with.
// Dropping is idempotent: a side with nothing held drops nothing.
func leftOff(a model.Account, calendars bool) bool {
	inUse, _, off := davSide(&a, calendars)
	overGraph := (calendars && a.CalendarVia == model.CalendarViaGraph) || (!calendars && a.ContactsVia == model.ContactsViaGraph)
	return (*inUse == "" || *off) && !overGraph
}

// clearInTurn is clear in the account's turn, as the owner's own work: a sync of the side under
// way (its old syncer) finishes the step it is in first, so nothing it takes in is kept after the
// drop.
func (s *Service) clearInTurn(ctx context.Context, id model.AccountID, calendars bool) error {
	lock := s.cfg.Locks.For(id)
	if err := lock.AcquireFirst(ctx); err != nil {
		return err
	}
	defer lock.Release()
	return s.clear(ctx, id, calendars)
}

// clear drops what the side held here.
func (s *Service) clear(ctx context.Context, id model.AccountID, calendars bool) error {
	if calendars {
		return s.cfg.Store.ClearCalendars(ctx, id)
	}
	return s.cfg.Store.ClearContacts(ctx, id)
}

// LookForDAVAgain has the account's CalDAV and CardDAV addresses looked for again on the next
// refresh, though they were looked for earlier in this process (SyncCoordinator.lookForDAVAgain).
func (s *Service) LookForDAVAgain(id model.AccountID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.looked, id)
}

// UnsentChanges is how many of the account's event changes (calendars) or contact changes are
// not on the server yet: lost if that side is turned off or switched now.
func (s *Service) UnsentChanges(ctx context.Context, id model.AccountID, calendars bool) (int, error) {
	if calendars {
		return s.cfg.Store.PendingEventChangeCount(ctx, id)
	}
	return s.cfg.Store.PendingContactChangeCount(ctx, id)
}

// edit makes change to the account as it is now, in one write (store.ChangeAccount: one removed is
// not brought back), and makes its syncers anew, stopping at once whatever the old ones were doing.
// What change returns as an error is returned, and nothing is kept. The account's secrets go along
// to a CalDAV or CardDAV host the owner gave (accounts.Service.CarrySecrets); when they cannot, the
// addresses are put back and the error returned.
func (s *Service) edit(ctx context.Context, id model.AccountID, change func(*model.Account) error) (model.Account, error) {
	var was, kept model.Account
	err := s.cfg.Store.ChangeAccount(ctx, id, func(a model.Account) (model.Account, error) {
		was = a
		if err := change(&a); err != nil {
			return a, err
		}
		kept = a
		return a, nil
	})
	if errors.Is(err, store.ErrNoSuchAccount) {
		return model.Account{}, errors.Join(accounts.ErrNoSuchAccount, err)
	}
	if err != nil {
		return model.Account{}, err
	}
	if s.cfg.Accounts != nil {
		if err := s.cfg.Accounts.CarrySecrets(was, kept); err != nil {
			back := s.cfg.Store.ChangeAccount(ctx, id, func(a model.Account) (model.Account, error) {
				a.CalDAV, a.CalDAVUnconfirmed, a.CalDAVOff = was.CalDAV, was.CalDAVUnconfirmed, was.CalDAVOff
				a.CardDAV, a.CardDAVUnconfirmed, a.CardDAVOff = was.CardDAV, was.CardDAVUnconfirmed, was.CardDAVOff
				return a, nil
			})
			return model.Account{}, errors.Join(err, back)
		}
	}
	s.syncersFor(kept)
	return kept, nil
}
