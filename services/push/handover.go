// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"encoding/base64"
	"net/url"
	"strings"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// maxHanded is the most entries of each list a handed registry is read for (the relay takes ten
// subscriptions a device).
const maxHanded = 1_000

// Handed is the Swift engine's push registry as the phone's handover hands it to the engine
// (push.import_registry): the relay device, the registrations with their method secrets, the
// addresses issued and not yet checked, and the accounts whose address was dropped. Accounts are
// named by the Swift engine's ids, which a setup file kept as the engine's.
type Handed struct {
	Device        *HandedDevice        `json:"device"`
	Registrations []HandedRegistration `json:"registrations"`
	Issued        []HandedIssued       `json:"issued"`
	Dropped       []string             `json:"dropped"`
}

// HandedDevice is the relay device: its id, its secret and the APNs token it was last given.
type HandedDevice struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	Token  []byte `json:"token"`
}

// HandedRegistration is one account with push on: its relay subscription, the method its server
// side was made with and that method's handle, an addressed method's address ("" for none), and
// the method's secret (JMAP's Web Push keys, raw; none for the others).
type HandedRegistration struct {
	Account      string `json:"account"`
	Subscription string `json:"subscription"`
	PushURL      string `json:"push_url"`
	Method       string `json:"method"`
	Handle       string `json:"handle"`
	Address      string `json:"address"`
	Keys         []byte `json:"keys"`
}

// HandedIssued is an address issued for an account and not yet checked.
type HandedIssued struct {
	Account      string `json:"account"`
	Subscription string `json:"subscription"`
	PushURL      string `json:"push_url"`
	Method       string `json:"method"`
	Handle       string `json:"handle"`
	Address      string `json:"address"`
}

// Imported is what ImportRegistry kept: registrations and issued addresses, and how many entries
// it passed over.
type Imported struct {
	Registrations int `json:"registrations"`
	Issued        int `json:"issued"`
	Skipped       int `json:"skipped"`
}

// ImportRegistry keeps the handed registry, so push goes on for every account it was on for, on
// the same server-side registrations, with nothing asked of the relay or the mail servers. An
// entry is kept under the account of held it names (ids compared in any case); one naming no
// account held, or out of shape, or for an account push is on for here already under another
// subscription, is passed over and counted. A registration's secret is kept
// before it, its renewals start and its account's push mark is set as a switch on sets it. Taken
// again (an interrupted handover), each entry replaces itself. The handed device is kept only
// when the engine has none of its own. Only a store or secret store that fails is an error.
func (s *Service) ImportRegistry(ctx context.Context, h Handed, held []model.Account) (Imported, error) {
	ctx = model.BackgroundOf(ctx)
	if !s.acquire(ctx) {
		return Imported{}, ctx.Err()
	}
	defer s.release()
	byID := map[string]model.Account{}
	for _, a := range held {
		byID[strings.ToLower(string(a.ID))] = a
	}
	find := func(id string) (model.Account, bool) {
		a, ok := byID[strings.ToLower(id)]
		return a, ok
	}
	var out Imported
	if err := s.importDevice(ctx, h.Device); err != nil {
		return out, err
	}
	for i, r := range h.Registrations {
		a, ok := find(r.Account)
		reg, shaped := handedRegistration(r)
		if i >= maxHanded || !ok || !shaped {
			out.Skipped++
			continue
		}
		other, err := s.hasOtherRegistration(ctx, a.ID, reg.Relay.ID)
		if err != nil {
			return out, ErrStorage
		}
		if other {
			out.Skipped++
			continue
		}
		reg.Account = a
		if err := s.importRegistration(ctx, reg, r.Keys); err != nil {
			return out, err
		}
		out.Registrations++
	}
	for i, issued := range h.Issued {
		a, ok := find(issued.Account)
		address, shaped := handedIssued(issued)
		if i >= maxHanded || !ok || !shaped {
			out.Skipped++
			continue
		}
		address.account = a
		if err := s.saveIssued(ctx, address); err != nil {
			return out, err
		}
		out.Issued++
	}
	for i, id := range h.Dropped {
		a, ok := find(id)
		if i >= maxHanded || !ok {
			out.Skipped++
			continue
		}
		if s.cfg.Store.SetPushDropped(ctx, a.ID, true) != nil {
			return out, ErrStorage
		}
	}
	return out, nil
}

// hasOtherRegistration is whether the account has push on here under another subscription than
// subscriptionID: it keeps that one, and never gets two.
func (s *Service) hasOtherRegistration(ctx context.Context, account model.AccountID, subscriptionID string) (bool, error) {
	regs, err := s.registrationsOf(ctx, account)
	if err != nil {
		return false, err
	}
	for _, r := range regs {
		if r.Relay.ID != subscriptionID {
			return true, nil
		}
	}
	return false, nil
}

// importDevice keeps the handed device when the engine has none.
func (s *Service) importDevice(ctx context.Context, d *HandedDevice) error {
	if d == nil || d.ID == "" || d.Secret == "" {
		return nil
	}
	if _, _, ok, err := s.device(ctx); err != nil || ok {
		return err
	}
	return s.setDevice(ctx, relay.Device{ID: d.ID, Secret: d.Secret}, d.Token)
}

// importRegistration keeps r's secret, then r, then starts its renewals and its account's mark.
func (s *Service) importRegistration(ctx context.Context, r Registration, secret []byte) error {
	if len(secret) > 0 {
		if s.cfg.Secrets.Set(secretsKey+r.Relay.ID, model.NewSecret(base64.StdEncoding.EncodeToString(secret))) != nil {
			return ErrStorage
		}
	}
	if err := s.save(ctx, r); err != nil {
		return err
	}
	if s.cfg.Store.StartPushRenewals(ctx, r.Relay.ID) != nil {
		return ErrStorage
	}
	s.markOn(ctx, r.Account.ID)
	return nil
}

// handedRegistration is r as a registration without its account; false when it is out of shape.
func handedRegistration(r HandedRegistration) (Registration, bool) {
	row := store.PushRegistration{Subscription: r.Subscription, PushURL: r.PushURL, Method: r.Method, Handle: r.Handle,
		Address: r.Address}
	if row.Subscription == "" || row.Method == "" || row.Handle == "" {
		return Registration{}, false
	}
	return asRegistration(row)
}

// handedIssued is i as an issued address without its account; false when it is out of shape.
func handedIssued(i HandedIssued) (issuedAddress, bool) {
	push, err1 := url.Parse(i.PushURL)
	address, err2 := url.Parse(i.Address)
	if err1 != nil || err2 != nil || push.Host == "" || address.Host == "" || i.Subscription == "" || i.Method == "" {
		return issuedAddress{}, false
	}
	return issuedAddress{relay: relay.Subscription{ID: i.Subscription, PushURL: push}, method: i.Method,
		address: Address{Handle: i.Handle, URL: address}}, true
}
