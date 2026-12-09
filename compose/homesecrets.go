// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"errors"
	"log/slog"

	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
)

// maxMovedSecrets bounds the secrets one home moves: far more than any home holds.
const maxMovedSecrets = 100_000

// errTooManySecrets is a home naming more secrets than any home holds; nothing is moved.
var errTooManySecrets = errors.New("compose: too many secrets to move")

// homeSecretsMoved is the store's mark that its home's secrets are under its own service.
const homeSecretsMoved = "true"

// moveHomeSecrets brings a home other than the owner's, whose store was kept before each home had
// a secret service of its own, its secrets from the service every home shared, once: the store is
// marked when they are moved, and a store made since (fresh) is marked at once, so its home never
// reads the shared service. Only what the home's store names is taken: its own secrets leave the
// shared service, the shared ones (one name in every home) are copied and stay. A secret the home
// holds already is kept. A secret store that fails leaves the store unmarked, to be tried again at
// the next start; the home opens either way.
func moveHomeSecrets(ctx context.Context, db *store.Store, shared, home platform.Secrets, stores Stores, fresh bool, log *slog.Logger) {
	if _, ok, err := db.Setting(ctx, store.SettingHomeSecrets); err != nil || ok {
		return
	}
	if !fresh {
		names, err := homeSecretNames(ctx, db, stores)
		if err == nil {
			err = errors.Join(moveSecrets(shared, home, names.Own, true), moveSecrets(shared, home, names.Shared, false))
		}
		if err != nil {
			log.Warn("home secrets", "err", err.Error())
			return
		}
	}
	if err := db.SetSetting(ctx, store.SettingHomeSecrets, homeSecretsMoved); err != nil {
		log.Warn("home secrets", "err", err.Error())
	}
}

// moveSecrets copies each key's secret from shared to home where home has none, and takes it out
// of shared when own.
func moveSecrets(shared, home platform.Secrets, keys []string, own bool) error {
	var errs []error
	for _, key := range keys {
		if _, ok, err := home.Get(key); err != nil {
			errs = append(errs, err)
			continue
		} else if !ok {
			v, found, err := shared.Get(key)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !found {
				continue
			}
			if err := home.Set(key, v); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if own {
			if err := shared.Remove(key); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// homeSecretNames are the keys of the secrets the home's store names: each account's password and
// refresh token, each calendar subscription's address, each push subscription's method secret, its
// own; the relay device's secret and what a setup remembers, one name in every home; and the
// composition's (its keys, the sealer's).
func homeSecretNames(ctx context.Context, db *store.Store, stores Stores) (SecretNames, error) {
	var names SecretNames
	if stores.Secrets != nil {
		var err error
		if names, err = stores.Secrets(ctx); err != nil {
			return SecretNames{}, err
		}
	}
	list, err := db.Accounts(ctx)
	if err != nil {
		return SecretNames{}, err
	}
	for _, a := range list {
		names.Own = append(names.Own, accounts.PasswordKey(a.ID), accounts.RefreshKey(a.ID))
		issued, ok, err := db.PushIssuedFor(ctx, a.ID)
		if err != nil {
			return SecretNames{}, err
		}
		if ok {
			names.Own = append(names.Own, push.SecretKey(issued.Subscription))
		}
	}
	subs, err := db.Subscriptions(ctx)
	if err != nil {
		return SecretNames{}, err
	}
	for _, s := range subs {
		names.Own = append(names.Own, calendar.SubscriptionKey(s.Key))
	}
	regs, err := db.PushRegistrations(ctx)
	if err != nil {
		return SecretNames{}, err
	}
	for _, r := range regs {
		names.Own = append(names.Own, push.SecretKey(r.Subscription))
	}
	if _, ok, err := db.PushDevice(ctx); err != nil {
		return SecretNames{}, err
	} else if ok {
		names.Shared = append(names.Shared, push.DeviceKey)
	}
	names.Shared = append(names.Shared, setup.MemoryKey)
	if len(names.Own)+len(names.Shared) > maxMovedSecrets {
		return SecretNames{}, errTooManySecrets
	}
	return names, nil
}
