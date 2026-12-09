// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"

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
	switch m.Renew(ctx, r.Handle, r.Account, s.cfg.Now().Add(Lifetime), access) {
	case Gone:
		return true, false
	case Unknown:
		return false, true
	}
	return false, false
}

// reestablish replaces a subscription the relay or the mail server lost. What is left of it on
// either goes first (it pushes nowhere), then push is switched on again. The old registration is
// dropped once that worked or was refused for good; after a passing failure (or a cancel) it
// stays, so the account shows on and the next run tries again (true).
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
	if err := s.enableHeld(ctx, a, token, m); err != nil && (ctx.Err() != nil || !IsRefusal(err)) {
		return true
	}
	clean, cancel := cleanupContext(ctx)
	defer cancel()
	_ = s.removeRegistration(clean, r.Relay.ID)
	s.markOffIfNone(clean, r.Account.ID)
	return false
}
