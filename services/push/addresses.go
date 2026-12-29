// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"net/url"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
)

// Push through an address the owner's own sender posts to: the address is issued (or joined)
// first and kept, and switching push on checks it. It outlives a failed check and a relaunch, so
// the owner sets the sender up once; once checked it takes over from any other method.

// Address is the account's address: the one issued and not yet checked, or the one push is on
// with; nil when there is none.
func (s *Service) Address(ctx context.Context, account model.AccountID) *url.URL {
	if i, ok := s.issued(ctx, account); ok {
		return i.address.URL
	}
	if r, ok, _ := s.registrationOf(ctx, account); ok {
		return r.Address
	}
	return nil
}

// IsAddressActive is whether push is on through the account's address (not another method).
func (s *Service) IsAddressActive(ctx context.Context, account model.AccountID) bool {
	if _, ok := s.issued(ctx, account); ok {
		return false
	}
	r, ok, _ := s.registrationOf(ctx, account)
	return ok && r.Address != nil
}

// AddressDropped is whether the account's address was dropped since it was last handed out (its
// channel or relay subscription went away): the settings say so until a new one is issued or it
// is removed.
func (s *Service) AddressDropped(ctx context.Context, account model.AccountID) bool {
	dropped, err := s.cfg.Store.PushDropped(ctx, account)
	return err == nil && dropped
}

// IssueAddress hands out the account's address: a new one, or with joining the one a sender
// already posts to. An address already issued or on is answered as it is, unless another is
// joined; text that is not one of the method's addresses is refused before the relay is asked.
func (s *Service) IssueAddress(ctx context.Context, a model.Account, joining *url.URL) (_ *url.URL, err error) {
	defer func() { s.reportFault(err) }()
	if !s.acquire(ctx) {
		return nil, ctx.Err()
	}
	defer s.release()
	current := s.Address(ctx, a.ID)
	if current != nil && (joining == nil || joining.String() == current.String()) {
		return current, nil
	}
	m := s.addressed(ctx, a)
	if m == nil {
		return nil, ErrUnsupported
	}
	if joining != nil && !m.Recognizes(joining, s.RelayBase()) {
		return nil, ErrUnknownAddress
	}
	token := s.currentToken()
	if token == nil {
		return nil, ErrNoDeviceToken
	}
	sub, device, err := s.subscribed(ctx, token)
	if err != nil {
		return nil, err
	}
	access := s.access(sub, device)
	var address Address
	if joining != nil {
		joined, err := m.Join(ctx, joining, access)
		if err == nil && joined == nil {
			err = ErrUnknownAddress
		}
		if err != nil {
			s.unsubscribe(ctx, sub, device)
			return nil, err
		}
		address = *joined
	} else {
		address, err = m.Issue(ctx, access)
		if err != nil {
			s.unsubscribe(ctx, sub, device)
			return nil, err
		}
	}
	if address.URL == nil {
		s.unsubscribe(ctx, sub, device)
		return nil, ErrUnknownAddress
	}
	// The new address is in place: the one it replaces goes.
	_ = s.removeAddressHeld(ctx, a.ID)
	if err := s.saveIssued(ctx, issuedAddress{account: a, relay: sub, method: m.Kind(), address: address}); err != nil {
		s.unsubscribe(ctx, sub, device)
		return nil, err
	}
	_ = s.cfg.Store.SetPushDropped(ctx, a.ID, false)
	return address.URL, nil
}

// RemoveAddress ends the account's address, whether push is on with it or it is only issued;
// push through another method stays.
func (s *Service) RemoveAddress(ctx context.Context, account model.AccountID) (err error) {
	defer func() { s.reportFault(err) }()
	if !s.acquire(ctx) {
		return ctx.Err()
	}
	defer s.release()
	err = s.removeAddressHeld(ctx, account)
	_ = s.cfg.Store.SetPushDropped(ctx, account, false)
	return err
}

func (s *Service) removeAddressHeld(ctx context.Context, account model.AccountID) error {
	r, ok, err := s.registrationOf(ctx, account)
	if err != nil {
		return ErrStorage
	}
	if ok && r.Address != nil {
		return s.disableHeld(ctx, account)
	}
	s.removeIssuedHeld(ctx, account)
	return nil
}

// removeIssuedHeld removes the account's issued address: its channel membership, its pending
// subscription and the record. Best effort at the relay; the record goes whatever it answers.
func (s *Service) removeIssuedHeld(ctx context.Context, account model.AccountID) {
	i, ok := s.issued(ctx, account)
	if !ok {
		return
	}
	device, _, haveDevice, err := s.device(ctx)
	if m := s.method(i.method); err == nil && haveDevice && m != nil {
		_ = m.Remove(ctx, i.address.Handle, i.account, s.access(i.relay, device))
		s.unsubscribe(ctx, i.relay, device)
	}
	_ = s.cfg.Store.RemovePushIssued(ctx, account)
}

// enableIssued switches push on with the issued address: the method checks it. A failed check
// keeps the address (and its pending subscription) for the next try, and any other method's push
// stays on; a passed one takes over from it. An issued subscription the relay no longer has drops
// the address.
func (s *Service) enableIssued(ctx context.Context, a model.Account, i issuedAddress) error {
	m := s.method(i.method)
	if m == nil {
		return ErrUnsupported
	}
	device, _, ok, err := s.device(ctx)
	if err != nil {
		return err
	}
	if !ok {
		s.dropIssued(ctx, a.ID)
		return ErrUnknownAddress
	}
	// What the address takes over from, read before the server is asked: one not read is never
	// left on beside it.
	previous, err := s.registrationsOf(ctx, a.ID)
	if err != nil {
		return ErrStorage
	}
	address := i.address
	handle, err := m.Subscribe(ctx, s.setup(a, i.relay, device, &address))
	if isGoneAtRelay(err) {
		s.dropIssued(ctx, a.ID)
		return ErrUnknownAddress
	}
	if err != nil {
		return err
	}
	err = func() error {
		if err := s.startRenewals(ctx, i.relay.ID); err != nil {
			return err
		}
		reg := Registration{Account: a, Relay: i.relay, Method: m.Kind(), Handle: handle, Address: address.URL}
		if err := s.save(ctx, s.folded(ctx, reg, s.access(i.relay, device))); err != nil {
			return err
		}
		return s.retrying(ctx, func() error { return s.cfg.Relay.Activate(ctx, i.relay, device) })
	}()
	if err != nil {
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		_ = s.removeRegistration(clean, i.relay.ID)
		if isGoneAtRelay(err) {
			// The relay lost the pending subscription before it was activated: the address
			// pushes nowhere, so it goes as one the check found gone does.
			s.dropIssued(clean, a.ID)
			return ErrUnknownAddress
		}
		return err
	}
	_ = s.cfg.Store.RemovePushIssued(ctx, a.ID)
	_ = s.cfg.Store.SetPushDropped(ctx, a.ID, false)
	for _, old := range previous {
		s.retire(ctx, old, device)
	}
	s.markOn(ctx, a.ID)
	return nil
}

// retire ends a registration another has replaced: its server side, its relay subscription and
// what is kept for it.
func (s *Service) retire(ctx context.Context, r Registration, device relay.Device) {
	if m := s.method(r.Method); m != nil {
		_ = m.Remove(ctx, r.Handle, r.Account, s.access(r.Relay, device))
	}
	s.unsubscribe(ctx, r.Relay, device)
	_ = s.removeRegistration(ctx, r.Relay.ID)
}

func (s *Service) dropIssued(ctx context.Context, account model.AccountID) {
	s.removeIssuedHeld(ctx, account)
	_ = s.cfg.Store.SetPushDropped(ctx, account, true)
}

// dropAddressed switches off an addressed registration whose address is gone: nothing posts to a
// new one. The settings say it was dropped.
func (s *Service) dropAddressed(ctx context.Context, r Registration, device *relay.Device) {
	if device != nil {
		s.unsubscribe(ctx, r.Relay, *device)
	}
	_ = s.removeRegistration(ctx, r.Relay.ID)
	_ = s.cfg.Store.SetPushDropped(ctx, r.Account.ID, true)
	s.markOffIfNone(ctx, r.Account.ID)
}

// dropRefused takes off an addressed registration push for which was refused for good, for a
// reason that says nothing of its address (kept, not noted as dropped): the account shows push
// off instead of on with a relay subscription that is lost.
func (s *Service) dropRefused(ctx context.Context, r Registration) {
	clean, cancel := cleanupContext(ctx)
	defer cancel()
	_ = s.removeRegistration(clean, r.Relay.ID)
	s.markOffIfNone(clean, r.Account.ID)
}

// rejoin replaces the relay subscription an addressed registration lost: a new one joins the
// same address (which proved itself already) and is activated; an address that is gone too
// switches push off, and so does a failure no wait mends. Deferred: a failure a wait mends left
// it for the next run.
func (s *Service) rejoin(ctx context.Context, r Registration, m AddressedMethod, token []byte) (deferred bool) {
	sub, device, err := s.subscribed(ctx, token)
	if err != nil {
		if ctx.Err() == nil && isFinalRefusal(err) {
			s.noteFailure(r.Account.ID, err)
			var stored *relay.Device
			if d, _, ok, err := s.device(ctx); err == nil && ok {
				stored = &d
			}
			s.dropAddressed(ctx, r, stored)
			s.tell(r.Account.ID, StateFailed, err)
			return false
		}
		if ctx.Err() == nil && s.failed(ctx, r.Account.ID, err) {
			s.dropRefused(ctx, r)
			return false
		}
		return true
	}
	err = func() error {
		if r.Address == nil {
			return ErrUnknownAddress
		}
		address, err := m.Join(ctx, r.Address, s.access(sub, device))
		if err != nil {
			return err
		}
		if address == nil {
			return ErrUnknownAddress
		}
		if err := s.startRenewals(ctx, sub.ID); err != nil {
			return err
		}
		reg := Registration{Account: r.Account, Relay: sub, Method: m.Kind(), Handle: address.Handle, Address: r.Address}
		if err := s.save(ctx, s.folded(ctx, reg, s.access(sub, device))); err != nil {
			return err
		}
		return s.retrying(ctx, func() error { return s.cfg.Relay.Activate(ctx, sub, device) })
	}()
	if err != nil {
		s.unsubscribe(ctx, sub, device)
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		_ = s.removeRegistration(clean, sub.ID)
		if ctx.Err() == nil && isFinalRefusal(err) {
			s.noteFailure(r.Account.ID, err)
			s.dropAddressed(ctx, r, &device)
			s.tell(r.Account.ID, StateFailed, err)
			return false
		}
		if ctx.Err() == nil && s.failed(ctx, r.Account.ID, err) {
			s.dropRefused(clean, r)
			return false
		}
		return true
	}
	s.succeeded(ctx, r.Account.ID)
	s.unsubscribe(ctx, r.Relay, device)
	_ = s.removeRegistration(ctx, r.Relay.ID)
	s.tell(r.Account.ID, StateOn, nil)
	return false
}

// unsubscribe removes a relay subscription, also when ctx was cancelled.
func (s *Service) unsubscribe(ctx context.Context, sub relay.Subscription, device relay.Device) {
	clean, cancel := cleanupContext(ctx)
	defer cancel()
	_ = s.cfg.Relay.Unsubscribe(clean, sub, device)
}

// addressed is the first addressed method that offers the account.
func (s *Service) addressed(ctx context.Context, a model.Account) AddressedMethod {
	for _, m := range s.cfg.Methods {
		if am, ok := m.(AddressedMethod); ok && am.Offers(ctx, a) {
			return am
		}
	}
	return nil
}
