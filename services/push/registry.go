// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"net/url"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// issuedAddress is an address handed out for an account and not yet checked.
type issuedAddress struct {
	account model.Account
	relay   relay.Subscription
	method  string
	address Address
}

// The registry: the registrations and issued addresses in the store, their secrets and the
// device's in the secret store.

func asRegistration(r store.PushRegistration) (Registration, bool) {
	u, err := url.Parse(r.PushURL)
	if err != nil || u.Host == "" {
		return Registration{}, false
	}
	out := Registration{Account: r.Account, Relay: relay.Subscription{ID: r.Subscription, PushURL: u}, Method: r.Method, Handle: r.Handle,
		CoversFolders: r.CoversFolders}
	if r.Address != "" {
		a, err := url.Parse(r.Address)
		if err != nil {
			return Registration{}, false
		}
		out.Address = a
	}
	return out, true
}

// registrations is every registration that reads; an error when the store cannot be read.
func (s *Service) registrations(ctx context.Context) ([]Registration, error) {
	rows, err := s.cfg.Store.PushRegistrations(ctx)
	if err != nil {
		s.cfg.Log.Warn("push registrations", "error", err.Error())
		return nil, ErrStorage
	}
	return s.readable(rows), nil
}

// readable is the rows that read as registrations; each that does not is skipped, and logged
// once per subscription in this process (every status asks for the registrations).
func (s *Service) readable(rows []store.PushRegistration) []Registration {
	var out []Registration
	for _, row := range rows {
		r, ok := asRegistration(row)
		if !ok {
			if _, logged := s.unreadable.LoadOrStore(row.Subscription, true); !logged {
				s.cfg.Log.Warn("push registration skipped", "account", string(row.Account.ID), "error", "unreadable")
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// registrationsOf is the account's registrations; an error when the store cannot be read.
func (s *Service) registrationsOf(ctx context.Context, account model.AccountID) ([]Registration, error) {
	rows, err := s.cfg.Store.PushRegistrationsOf(ctx, account)
	if err != nil {
		s.cfg.Log.Warn("push registrations", "account", string(account), "error", err.Error())
		return nil, ErrStorage
	}
	return s.readable(rows), nil
}

// registrationOf is the account's registration; an error when the store cannot be read.
func (s *Service) registrationOf(ctx context.Context, account model.AccountID) (Registration, bool, error) {
	regs, err := s.registrationsOf(ctx, account)
	if err != nil || len(regs) == 0 {
		return Registration{}, false, err
	}
	return regs[0], true, nil
}

func (s *Service) save(ctx context.Context, r Registration) error {
	row := store.PushRegistration{Subscription: r.Relay.ID, PushURL: r.Relay.PushURL.String(), Account: r.Account,
		Method: r.Method, Handle: r.Handle, CoversFolders: r.CoversFolders}
	if r.Address != nil {
		row.Address = r.Address.String()
	}
	if s.cfg.Store.SavePushRegistration(ctx, row) != nil {
		return ErrStorage
	}
	return nil
}

// removeRegistration removes the subscription's secret, then its registration and renewal mark:
// a store that will not write leaves no secret behind.
func (s *Service) removeRegistration(ctx context.Context, subscriptionID string) error {
	if s.cfg.Secrets.Remove(secretsKey+subscriptionID) != nil {
		return ErrStorage
	}
	if s.cfg.Store.RemovePushRegistration(ctx, subscriptionID) != nil {
		return ErrStorage
	}
	return nil
}

// issued is the address issued for the account and not yet checked.
func (s *Service) issued(ctx context.Context, account model.AccountID) (issuedAddress, bool) {
	i, ok, err := s.cfg.Store.PushIssuedFor(ctx, account)
	if err != nil || !ok {
		return issuedAddress{}, false
	}
	push, err1 := url.Parse(i.PushURL)
	address, err2 := url.Parse(i.Address)
	if err1 != nil || err2 != nil || push.Host == "" {
		return issuedAddress{}, false
	}
	return issuedAddress{account: i.Account, relay: relay.Subscription{ID: i.Subscription, PushURL: push}, method: i.Method,
		address: Address{Handle: i.Handle, URL: address}}, true
}

func (s *Service) saveIssued(ctx context.Context, i issuedAddress) error {
	row := store.PushIssued{Account: i.account, Subscription: i.relay.ID, PushURL: i.relay.PushURL.String(), Method: i.method,
		Handle: i.address.Handle, Address: i.address.URL.String()}
	if s.cfg.Store.SavePushIssued(ctx, row) != nil {
		return ErrStorage
	}
	return nil
}

// device is the relay device and the token it was last given; ok is false when there is none (or
// its secret is gone, which makes it of no use).
func (s *Service) device(ctx context.Context) (relay.Device, []byte, bool, error) {
	d, ok, err := s.cfg.Store.PushDevice(ctx)
	if err != nil {
		return relay.Device{}, nil, false, ErrStorage
	}
	if !ok {
		return relay.Device{}, nil, false, nil
	}
	secret, ok, err := s.cfg.Secrets.Get(deviceKey)
	if err != nil {
		return relay.Device{}, nil, false, ErrStorage
	}
	if !ok || secret.IsZero() {
		return relay.Device{}, nil, false, nil
	}
	return relay.Device{ID: d.ID, Secret: secret.Reveal()}, d.Token, true, nil
}

// setDevice keeps the device: its secret first, then its record.
func (s *Service) setDevice(ctx context.Context, d relay.Device, token []byte) error {
	if s.cfg.Secrets.Set(deviceKey, model.NewSecret(d.Secret)) != nil {
		return ErrStorage
	}
	if s.cfg.Store.SetPushDevice(ctx, store.PushDevice{ID: d.ID, Token: bytes.Clone(token)}) != nil {
		return ErrStorage
	}
	return nil
}

// forgetDevice forgets the relay device: the next subscription registers again.
func (s *Service) forgetDevice(ctx context.Context) error {
	if s.cfg.Store.ForgetPushDevice(ctx) != nil || s.cfg.Secrets.Remove(deviceKey) != nil {
		return ErrStorage
	}
	return nil
}
