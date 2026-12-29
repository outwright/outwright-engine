// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The daemon's own settings, under these keys; each account's under the account's.
const (
	// SettingFocused is whether the Inbox is sorted into Focused and Other: on until turned off.
	SettingFocused = "focused"
	// SettingDefaultAccount is the account a new message is from when none is named.
	SettingDefaultAccount = "default_account"
	// SettingDefaultSignature is the daemon's own default signature: what an account without one
	// of its own gets. It is this computer's, and a setup never moves it.
	SettingDefaultSignature = "default_signature"
	// SettingSignaturesFilled is whether the accounts without a signature were given the default
	// once, as the first default was set.
	SettingSignaturesFilled = "signatures_filled"
	// SettingNotifications is an account's Notifications switch: off until switched on.
	SettingNotifications = "notifications"
	// SettingSignatureFilled is an account the first default signature filled, having none: when the
	// default is cleared it has none again.
	SettingSignatureFilled = "signature_filled"
	// SettingDoNotDisturb is until when new-mail notices and reminders are silenced (RFC 3339), as
	// the app's bell sets it; empty or none is off.
	SettingDoNotDisturb = "do_not_disturb"
	// SettingFolderPrefix is where an account's top folders go on its server (its personal
	// namespace, RFC 2342, else the place its folders are), as its last folder sync found it.
	SettingFolderPrefix = "folder_prefix"
	// SettingAheadSpent is what fetching ahead took of an account's daily allowance (Gmail's) today:
	// "2006-01-02 n" (the day, and the bytes taken on it), so a restart goes on from it.
	SettingAheadSpent = "ahead_spent"
	// SettingEventSourcePing is the ping, in seconds, an account's JMAP event source is asked for
	// once a stream of it was cut for being quiet (a proxy's limit on a quiet connection); none is
	// the engine's own.
	SettingEventSourcePing = "event_source_ping"
	// SettingUseJMAP is an account's Use JMAP: its mail over JMAP where its server offers it; on until
	// turned off.
	SettingUseJMAP = "use_jmap"
	// SettingJMAPOffered is whether the account's server offers JMAP, as it last answered (a session
	// and an Email/get, else a refusal); none until it has.
	SettingJMAPOffered = "jmap_offered"
	// SettingOAuthOffer is what the daily check of a password account's servers last found: when it
	// ran, and whether they offer a sign-in by OAuth covering every side the account uses.
	SettingOAuthOffer = "oauth_offer"
	// SettingPushIncluded is whether push is included for the owner (the app's offering, Plus), as
	// the app last told it: push renewal sets push up again only where it is; off until told.
	SettingPushIncluded = "push_included"
	// SettingHomeSecrets is whether a home other than the owner's keeps its secrets under its own
	// service: moved there once from the service every home shared, or there from its start.
	SettingHomeSecrets = "home_secrets"
)

// Setting is the daemon's setting under key as its JSON value; ok is false when none is set.
func (s *Store) Setting(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT value FROM setting WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("setting", err)
	}
	return value, true, nil
}

// SetSetting keeps the daemon's setting under key, a JSON value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.exec(ctx, `INSERT INTO setting (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return wrap("set setting", err)
}

// UpdateSetting keeps change's value for the setting under key, given its value now (ok false
// when there is none), read and written in one write transaction: another process's write between
// the two cannot be lost.
func (s *Store) UpdateSetting(ctx context.Context, key string, change func(value string, ok bool) (string, error)) error {
	return s.write(ctx, "update setting", func(tx execer) error {
		var value string
		err := tx.QueryRowContext(ctx, `SELECT value FROM setting WHERE key = ?`, key).Scan(&value)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		next, err := change(value, err == nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO setting (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, next)
		return err
	})
}

// ClearSetting puts the daemon's setting under key back to its default.
func (s *Store) ClearSetting(ctx context.Context, key string) error {
	_, err := s.exec(ctx, `DELETE FROM setting WHERE key = ?`, key)
	return wrap("clear setting", err)
}

// AccountSetting is the account's setting under key as its JSON value; ok is false when none is
// set.
func (s *Store) AccountSetting(ctx context.Context, account model.AccountID, key string) (value string, ok bool, err error) {
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT value FROM account_setting WHERE account = ? AND key = ?`,
		string(account), key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("account setting", err)
	}
	return value, true, nil
}

// SetAccountSetting keeps the account's setting under key, a JSON value; an account not held is
// ErrNoSuchAccount. The setting goes when the account does.
func (s *Store) SetAccountSetting(ctx context.Context, account model.AccountID, key, value string) error {
	return s.write(ctx, "set account setting", func(tx execer) error {
		if err := accountExists(ctx, tx, account); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO account_setting (account, key, value) VALUES (?, ?, ?)
			ON CONFLICT (account, key) DO UPDATE SET value = excluded.value`, string(account), key, value)
		return err
	})
}

// ClearAccountSetting puts the account's setting under key back to its default.
func (s *Store) ClearAccountSetting(ctx context.Context, account model.AccountID, key string) error {
	_, err := s.exec(ctx, `DELETE FROM account_setting WHERE account = ? AND key = ?`, string(account), key)
	return wrap("clear account setting", err)
}

func accountExists(ctx context.Context, tx execer, account model.AccountID) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM account WHERE id = ?`, string(account)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchAccount
	}
	return err
}

// boolSetting reads a JSON boolean, deflt when none is set or what is kept is not one.
func boolSetting(value string, ok bool, err error, deflt bool) (bool, error) {
	if err != nil || !ok {
		return deflt, err
	}
	var on bool
	if json.Unmarshal([]byte(value), &on) != nil {
		return deflt, nil
	}
	return on, nil
}

// stringSetting reads a JSON string, "" when none is set or what is kept is not one.
func stringSetting(value string, ok bool, err error) (string, error) {
	if err != nil || !ok {
		return "", err
	}
	var text string
	if json.Unmarshal([]byte(value), &text) != nil {
		return "", nil
	}
	return text, nil
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// DoNotDisturb is until when notices are silenced; the zero time when it is off (never set,
// cleared, or not a time).
func (s *Store) DoNotDisturb(ctx context.Context) (time.Time, error) {
	text, err := stringSetting(s.Setting(ctx, SettingDoNotDisturb))
	if err != nil || text == "" {
		return time.Time{}, err
	}
	until, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, nil
	}
	return until, nil
}

// SetDoNotDisturb silences notices until until; the zero time turns it off.
func (s *Store) SetDoNotDisturb(ctx context.Context, until time.Time) error {
	if until.IsZero() {
		return s.ClearSetting(ctx, SettingDoNotDisturb)
	}
	return s.SetSetting(ctx, SettingDoNotDisturb, jsonOf(until.UTC().Format(time.RFC3339)))
}

// Focused is whether the Inbox is sorted into Focused and Other.
func (s *Store) Focused(ctx context.Context) (bool, error) {
	v, ok, err := s.Setting(ctx, SettingFocused)
	return boolSetting(v, ok, err, true)
}

// SetFocused turns Focused on or off.
func (s *Store) SetFocused(ctx context.Context, on bool) error {
	return s.SetSetting(ctx, SettingFocused, jsonOf(on))
}

// DefaultAccount is the account a new message is from when none is named; "" when none is set or
// it is no longer held.
func (s *Store) DefaultAccount(ctx context.Context) (model.AccountID, error) {
	id, err := stringSetting(s.Setting(ctx, SettingDefaultAccount))
	if err != nil {
		return "", err
	}
	if id != "" {
		if _, err := s.Account(ctx, model.AccountID(id)); errors.Is(err, ErrNoSuchAccount) {
			id = ""
		} else if err != nil {
			return "", err
		}
	}
	// One turned off on this device is no one's default here: the first account that is on is,
	// when the first account is off.
	off, err := s.OffAccounts(ctx)
	if err != nil || len(off) == 0 || (id != "" && !off[model.AccountID(id)]) {
		return model.AccountID(id), err
	}
	all, err := s.Accounts(ctx)
	if err != nil {
		return "", err
	}
	if len(all) > 0 && !off[all[0].ID] && id == "" {
		return "", nil
	}
	for _, a := range all {
		if !off[a.ID] {
			return a.ID, nil
		}
	}
	return "", nil
}

// SetDefaultAccount makes a held account the default; "" sets none (the first account).
func (s *Store) SetDefaultAccount(ctx context.Context, id model.AccountID) error {
	if id == "" {
		return s.ClearSetting(ctx, SettingDefaultAccount)
	}
	if _, err := s.Account(ctx, id); err != nil {
		return err
	}
	return s.SetSetting(ctx, SettingDefaultAccount, jsonOf(string(id)))
}

// DefaultSignature is the daemon's own default signature, "" until one is set.
func (s *Store) DefaultSignature(ctx context.Context) (string, error) {
	return stringSetting(s.Setting(ctx, SettingDefaultSignature))
}

// SetDefaultSignature keeps the daemon's own default signature.
func (s *Store) SetDefaultSignature(ctx context.Context, text string) error {
	return s.SetSetting(ctx, SettingDefaultSignature, jsonOf(text))
}

// PushIncludedTold is whether push is included for the owner, as the app last told it, and
// whether it ever told it (included is false until then).
func (s *Store) PushIncludedTold(ctx context.Context) (included, told bool, err error) {
	v, ok, err := s.Setting(ctx, SettingPushIncluded)
	if err != nil || !ok {
		return false, false, err
	}
	included, err = boolSetting(v, ok, err, false)
	return included, true, err
}

// SetPushIncluded keeps whether push is included for the owner.
func (s *Store) SetPushIncluded(ctx context.Context, included bool) error {
	return s.SetSetting(ctx, SettingPushIncluded, jsonOf(included))
}

// Notifies is the account's Notifications switch, off until switched on.
func (s *Store) Notifies(ctx context.Context, id model.AccountID) (bool, error) {
	v, ok, err := s.AccountSetting(ctx, id, SettingNotifications)
	return boolSetting(v, ok, err, false)
}

// SetNotifies switches the account's Notifications on or off.
// Switching on puts the notices' mark at the Inbox's newest message, so nothing already there is
// announced; off forgets it.
func (s *Store) SetNotifies(ctx context.Context, id model.AccountID, on bool) error {
	if err := s.SetAccountSetting(ctx, id, SettingNotifications, jsonOf(on)); err != nil {
		return err
	}
	if on {
		return s.MarkNewest(ctx, id, MarkNotices, time.Now())
	}
	return s.ForgetMark(ctx, id, MarkNotices)
}

// The sync window and the bodies fetched ahead, the daemon's own settings.
const (
	// SettingSyncWindowDays is how many days back each folder's mail is kept in step.
	SettingSyncWindowDays = "sync_window_days"
	// SettingFetchAhead is whether the window's bodies are fetched ahead, before they are opened.
	SettingFetchAhead = "fetch_ahead"
	// SettingFetchAheadMetered is whether they are fetched ahead on a metered connection too.
	SettingFetchAheadMetered = "fetch_ahead_metered"
	// SettingFetchAheadMessageMB is the largest message fetched ahead, in MB; a larger one is
	// fetched when opened.
	SettingFetchAheadMessageMB = "fetch_ahead_message_mb"
	// SettingFetchAheadTotalMB is what the bodies held may come to, in MB, before none more is
	// fetched ahead.
	SettingFetchAheadTotalMB = "fetch_ahead_total_mb"
)

// The defaults and bounds of the sync window and the bodies fetched ahead (model's).
const (
	DefaultSyncWindowDays      = model.DefaultSyncWindowDays
	DefaultFetchAheadMessageMB = model.DefaultFetchAheadMessageMB
	DefaultFetchAheadTotalMB   = model.DefaultFetchAheadTotalMB
	MaxSyncWindowDays          = model.MaxSyncWindowDays
	MaxFetchAheadMessageMB     = model.MaxFetchAheadMessageMB
	MaxFetchAheadTotalMB       = model.MaxFetchAheadTotalMB
)

// ErrSettingOutOfRange is a number setting given a value outside its bounds.
var ErrSettingOutOfRange = errors.New("store: the value is out of the setting's range")

// FetchAhead is how the window's bodies are fetched ahead.
type FetchAhead = model.FetchAhead

// numberSetting reads a JSON whole number within 1…most, deflt when none is set or what is kept is
// not one.
func numberSetting(value string, ok bool, err error, deflt, most int) (int, error) {
	if err != nil || !ok {
		return deflt, err
	}
	var n int
	if json.Unmarshal([]byte(value), &n) != nil || n < 1 || n > most {
		return deflt, nil
	}
	return n, nil
}

func (s *Store) setNumber(ctx context.Context, key string, n, most int) error {
	if n < 1 || n > most {
		return ErrSettingOutOfRange
	}
	return s.setAhead(ctx, key, jsonOf(n))
}

// setAhead keeps a setting of how mail is fetched ahead, and, when it changed, lets every message
// marked unfit be tried again, in one write; the same value again changes nothing.
func (s *Store) setAhead(ctx context.Context, key, value string) error {
	return s.write(ctx, "set "+key, func(tx execer) error {
		var was string
		err := tx.QueryRowContext(ctx, `SELECT value FROM setting WHERE key = ?`, key).Scan(&was)
		if err == nil && was == value {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO setting (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE message SET unfit_until = 0, dropped = 0 WHERE unfit_until != 0 OR dropped != 0`)
		return err
	})
}

// accountOrDevice is the account's own value of key, else the device's (what every account had
// before the setting was each account's own, L184); ok is false when neither is set.
func (s *Store) accountOrDevice(ctx context.Context, account model.AccountID, key string) (string, bool, error) {
	v, ok, err := s.AccountSetting(ctx, account, key)
	if err != nil || ok {
		return v, ok, err
	}
	return s.Setting(ctx, key)
}

// SyncWindowDays is how many days back the account's folders are kept in step.
func (s *Store) SyncWindowDays(ctx context.Context, account model.AccountID) (int, error) {
	v, ok, err := s.accountOrDevice(ctx, account, SettingSyncWindowDays)
	return numberSetting(v, ok, err, DefaultSyncWindowDays, MaxSyncWindowDays)
}

// SetSyncWindowDays sets the account's sync window, 1 to MaxSyncWindowDays days.
func (s *Store) SetSyncWindowDays(ctx context.Context, account model.AccountID, days int) error {
	return s.setAccountNumber(ctx, account, SettingSyncWindowDays, days, MaxSyncWindowDays)
}

// SetDeviceSyncWindowDays sets the window of every account that has none of its own.
func (s *Store) SetDeviceSyncWindowDays(ctx context.Context, days int) error {
	return s.setNumber(ctx, SettingSyncWindowDays, days, MaxSyncWindowDays)
}

// FetchAhead is how the account's bodies are fetched ahead now; TotalMB is the device's.
func (s *Store) FetchAhead(ctx context.Context, account model.AccountID) (FetchAhead, error) {
	var f FetchAhead
	v, ok, err := s.accountOrDevice(ctx, account, SettingFetchAhead)
	if f.On, err = boolSetting(v, ok, err, true); err != nil {
		return FetchAhead{}, err
	}
	v, ok, err = s.accountOrDevice(ctx, account, SettingFetchAheadMetered)
	if f.OnMetered, err = boolSetting(v, ok, err, true); err != nil {
		return FetchAhead{}, err
	}
	v, ok, err = s.accountOrDevice(ctx, account, SettingFetchAheadMessageMB)
	if f.MessageMB, err = numberSetting(v, ok, err, DefaultFetchAheadMessageMB, MaxFetchAheadMessageMB); err != nil {
		return FetchAhead{}, err
	}
	v, ok, err = s.Setting(ctx, SettingFetchAheadTotalMB)
	if f.TotalMB, err = numberSetting(v, ok, err, DefaultFetchAheadTotalMB, MaxFetchAheadTotalMB); err != nil {
		return FetchAhead{}, err
	}
	return f, nil
}

// SetFetchAheadOn turns fetching ahead on or off for the account.
func (s *Store) SetFetchAheadOn(ctx context.Context, account model.AccountID, on bool) error {
	return s.setAccountAhead(ctx, account, SettingFetchAhead, jsonOf(on))
}

// SetDeviceFetchAheadOn turns fetching ahead on or off for every account that has no choice of its own.
func (s *Store) SetDeviceFetchAheadOn(ctx context.Context, on bool) error {
	return s.setAhead(ctx, SettingFetchAhead, jsonOf(on))
}

// SetFetchAheadOnMetered lets the account's bodies be fetched ahead on a metered connection, or not.
func (s *Store) SetFetchAheadOnMetered(ctx context.Context, account model.AccountID, on bool) error {
	return s.setAccountAhead(ctx, account, SettingFetchAheadMetered, jsonOf(on))
}

// SetDeviceFetchAheadOnMetered is SetFetchAheadOnMetered for every account that has no choice of its own.
func (s *Store) SetDeviceFetchAheadOnMetered(ctx context.Context, on bool) error {
	return s.setAhead(ctx, SettingFetchAheadMetered, jsonOf(on))
}

// SetFetchAheadMessageMB sets the account's largest message fetched ahead, 1 to MaxFetchAheadMessageMB MB.
func (s *Store) SetFetchAheadMessageMB(ctx context.Context, account model.AccountID, mb int) error {
	return s.setAccountNumber(ctx, account, SettingFetchAheadMessageMB, mb, MaxFetchAheadMessageMB)
}

// SetDeviceFetchAheadMessageMB is SetFetchAheadMessageMB for every account that has none of its own.
func (s *Store) SetDeviceFetchAheadMessageMB(ctx context.Context, mb int) error {
	return s.setNumber(ctx, SettingFetchAheadMessageMB, mb, MaxFetchAheadMessageMB)
}

func (s *Store) setAccountNumber(ctx context.Context, account model.AccountID, key string, n, most int) error {
	if n < 1 || n > most {
		return ErrSettingOutOfRange
	}
	return s.setAccountAhead(ctx, account, key, jsonOf(n))
}

// setAccountAhead keeps the account's own setting of how its mail is fetched ahead, and, when what
// the account had (its own, else the device's) changed, lets its messages marked unfit be tried
// again, in one write; the same value again changes nothing. An account not held is
// ErrNoSuchAccount.
func (s *Store) setAccountAhead(ctx context.Context, account model.AccountID, key, value string) error {
	return s.write(ctx, "set "+key, func(tx execer) error {
		if err := accountExists(ctx, tx, account); err != nil {
			return err
		}
		// What the account had: its own value, else the device's; NULL when neither is set.
		var was sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(
			(SELECT value FROM account_setting WHERE account = ? AND key = ?),
			(SELECT value FROM setting WHERE key = ?))`, string(account), key, key).Scan(&was); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_setting (account, key, value) VALUES (?, ?, ?)
			ON CONFLICT (account, key) DO UPDATE SET value = excluded.value`, string(account), key, value); err != nil {
			return err
		}
		if was.Valid && was.String == value {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE message SET unfit_until = 0, dropped = 0
			WHERE account = ? AND (unfit_until != 0 OR dropped != 0)`, string(account))
		return err
	})
}

// SetFetchAheadTotalMB sets what the bodies held may come to, 1 to MaxFetchAheadTotalMB MB.
func (s *Store) SetFetchAheadTotalMB(ctx context.Context, mb int) error {
	return s.setNumber(ctx, SettingFetchAheadTotalMB, mb, MaxFetchAheadTotalMB)
}
