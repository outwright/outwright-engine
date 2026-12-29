// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// What RenewAll does when the relay has lost the device or a subscription.

// checkedDevice is the stored device after telling the relay its current token (which also
// proves the relay still knows it), nil when there is none or the relay no longer knows it.
// token is what a registration made now would use: this launch's, nil before APNs has given one
// (the stored one may be what APNs just refused) or when the relay could not be asked, and then
// nothing is made again.
func (s *Service) checkedDevice(ctx context.Context) (*relay.Device, []byte) {
	launch := s.currentToken()
	device, stored, ok, err := s.device(ctx)
	if err != nil || !ok {
		return nil, launch
	}
	current := launch
	if current == nil {
		current = stored
	}
	err = s.retrying(ctx, func() error { return s.cfg.Relay.UpdateToken(ctx, current, device) })
	switch {
	case isGoneAtRelay(err):
		_ = s.forgetDevice(ctx)
		return nil, launch
	case err != nil:
		// The relay refusing the app is a fault of ours whichever call meets it.
		if errors.Is(err, relay.ErrRefused) {
			s.reportFault(err)
		}
		return &device, nil
	}
	if !bytes.Equal(current, stored) {
		_ = s.cfg.Store.SetPushDevice(ctx, store.PushDevice{ID: device.ID, Token: current})
	}
	return &device, launch
}

// isLost is whether the relay no longer has the registration's subscription: no device, or a 404
// (or 401) for it on this one. unsure: the relay could not be asked (busy, down).
func (s *Service) isLost(ctx context.Context, r Registration, device *relay.Device) (lost, unsure bool) {
	if device == nil {
		return true, false
	}
	err := s.retrying(ctx, func() error {
		_, err := s.cfg.Relay.PendingBody(ctx, r.Relay, *device)
		return err
	})
	return isGoneAtRelay(err), err != nil && !isGoneAtRelay(err)
}

// renewedIsGone moves the server side's expiry on; gone when the mail server no longer has it.
// Other outcomes, and a method this build lacks, wait for the next run (unsure: the mail server
// could not be asked).
func (s *Service) renewedIsGone(ctx context.Context, r Registration, device *relay.Device) (gone, unsure bool) {
	m := s.method(r.Method)
	if m == nil {
		return false, false
	}
	var access *RelayAccess
	if device != nil {
		access = s.access(r.Relay, *device)
	}
	renewed, cause := m.Renew(ctx, r.Handle, r.Account, s.cfg.Now().Add(Lifetime), access)
	switch renewed {
	case Gone:
		return true, false
	case Unknown:
		s.logRenewal(r, cause)
		return false, true
	}
	// Told the alerting folders again, so a telling that failed since is made good.
	if told := s.folded(ctx, r, access); told.Handle != r.Handle || told.CoversFolders != r.CoversFolders {
		_ = s.save(ctx, told)
	}
	return false, false
}

// errRenewalUnknown is the cause of a renewal that found Unknown and named none.
var errRenewalUnknown = errors.New("push: renewal could not be made")

// logRenewal logs a renewal that could not be made, with its cause (the method's error, which
// names no URL, token or address).
func (s *Service) logRenewal(r Registration, cause error) {
	if cause == nil {
		cause = errRenewalUnknown
	}
	s.reportFault(cause)
	s.cfg.Log.Warn("push renewal failed", "account", string(r.Account.ID), "method", r.Method, "error", cause)
}

// reestablish replaces a subscription the relay or the mail server lost. What is left of it on
// either goes first (it pushes nowhere), then push is switched on again. The old registration is
// dropped once that worked or was refused for good (failed: a failure no wait mends, or a server
// that never proved itself three times in a row); after a failure a wait mends (or a cancel) it
// stays, so the account shows on, and a run after its wait (due) tries again (true).
func (s *Service) reestablish(ctx context.Context, r Registration, token []byte) (deferred bool) {
	return s.reestablishAs(ctx, r, r.Account, token)
}

// reestablishAs is reestablish made for the account as a is: what is left of the subscription is
// taken off the server the registration names, and push is switched on again on a's.
func (s *Service) reestablishAs(ctx context.Context, r Registration, a model.Account, token []byte) (deferred bool) {
	m := s.method(r.Method)
	if addressed, ok := m.(AddressedMethod); ok {
		return s.rejoin(ctx, r, addressed, token)
	}
	device, _, haveDevice, _ := s.device(ctx)
	if m != nil {
		var access *RelayAccess
		if haveDevice {
			access = s.access(r.Relay, device)
		}
		_ = m.Remove(ctx, r.Handle, r.Account, access)
	}
	if haveDevice {
		_ = s.cfg.Relay.Unsubscribe(ctx, r.Relay, device)
	}
	switch err := s.enableHeld(ctx, a, token, m); {
	case err == nil:
		s.succeeded(ctx, a.ID)
		s.tell(a.ID, StateOn, nil)
	case ctx.Err() != nil:
		return true
	case !s.failed(ctx, a.ID, err):
		return true
	default:
		s.tell(a.ID, StateFailed, err)
	}
	clean, cancel := cleanupContext(ctx)
	defer cancel()
	_ = s.removeRegistration(clean, r.Relay.ID)
	s.markOffIfNone(clean, r.Account.ID)
	return false
}

// restore sets push up for every account whose Notifications switch is on, where push is included
// for the owner and offered for the account, that has no push (a registration or an issued
// address) and whose wait after a failure is over: what the switch means when the owner turns it
// on. Without this launch's token nothing is made, and an account that wants push asks for a later
// run (deferred), as a passing failure does. Before the app has told whether push is included (an
// update's first launch, while it is being told), a switched-on account asks for a later run too.
func (s *Service) restore(ctx context.Context, token []byte) (deferred bool) {
	included, told, err := s.cfg.Store.PushIncludedTold(ctx)
	if err != nil {
		return false
	}
	if !told {
		return s.anyNotifies(ctx)
	}
	if !included {
		return false
	}
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return true
	}
	for _, a := range accounts {
		if ctx.Err() != nil {
			return true
		}
		if !s.wantsPush(ctx, a) {
			continue
		}
		if token == nil {
			// Nothing can be made before this launch's token: asked again once it came.
			deferred = true
			continue
		}
		switch err := s.enableHeld(ctx, a, token, nil); {
		case err == nil:
			s.succeeded(ctx, a.ID)
			// The owner switched notifications off while it was being made: it goes again.
			if on, err := s.cfg.Store.Notifies(ctx, a.ID); err == nil && !on {
				_ = s.disableHeld(ctx, a.ID)
			}
			s.tell(a.ID, map[bool]State{true: StateOn, false: StateOff}[s.IsEnabled(ctx, a.ID)], nil)
		case ctx.Err() != nil:
			return true
		case !s.failed(ctx, a.ID, err):
			deferred = true
		default:
			s.tell(a.ID, StateFailed, err)
		}
	}
	return deferred
}

// anyNotifies is whether any account's Notifications switch is on.
func (s *Service) anyNotifies(ctx context.Context) bool {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return false
	}
	for _, a := range accounts {
		if on, err := s.cfg.Store.Notifies(ctx, a.ID); err == nil && on {
			return true
		}
	}
	return false
}

// wantsPush is whether the account's switch is on and push is offered for it but not on, and
// renewal may try it now.
func (s *Service) wantsPush(ctx context.Context, a model.Account) bool {
	if on, err := s.cfg.Store.Notifies(ctx, a.ID); err != nil || !on {
		return false
	}
	if off, err := s.cfg.Store.IsAccountOff(ctx, a.ID); err != nil || off {
		return false
	}
	// Unread is not off: push is never made again beside one the store could not show.
	if _, ok, err := s.registrationOf(ctx, a.ID); err != nil || ok {
		return false
	}
	if _, ok := s.issued(ctx, a.ID); ok {
		return false
	}
	// Push through an address went with it: the owner hands out another, never push another way.
	if s.AddressDropped(ctx, a.ID) {
		return false
	}
	return s.offering(ctx, a) != nil && s.due(ctx, a.ID)
}
