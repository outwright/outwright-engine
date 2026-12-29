// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// An account's password or refresh token is kept bound to the servers it was given for: a record
// of the secret with every host the account sends it to (IMAP, SMTP, CalDAV and CardDAV; JMAP is
// asked on the IMAP host), under PasswordKey or RefreshKey. It is given only to the account while
// it names those hosts, so a store whose servers were changed behind the engine's back (a copy
// with another host written in) gets no secret to send there: the account asks for its password,
// or for a sign-in, as for one never kept.
//
// Version 1 named the IMAP and SMTP hosts only: its CalDAV and CardDAV hosts are bound on first
// use, as a bare secret's are. A version 2 record kept while the account had no CalDAV (or
// CardDAV) address binds one found later on first use only where the engine itself would put one
// without asking (the account's domain or its mail hosts, as discovery does); the owner's own
// change of an address takes the secret along (Service.CarrySecrets).

// boundVersion is the record's version; a record of a later one is not read.
const boundVersion = 2

// maxBoundRecord caps a record read: a secret and four host names, with room to spare.
const maxBoundRecord = 64 << 10

// boundSecret is the record kept.
type boundSecret struct {
	V       int    `json:"v"`
	Secret  string `json:"secret"`
	IMAP    string `json:"imap"`
	SMTP    string `json:"smtp"`
	CalDAV  string `json:"caldav,omitempty"`
	CardDAV string `json:"carddav,omitempty"`
}

// ReadSecret is the secret under key when it was kept for the account's servers as they are now;
// ok is false, with no error, when there is none or it was kept for other servers. A secret kept
// before secrets were bound (the bare value) is bound to the account's servers now, and kept so.
func ReadSecret(secrets platform.Secrets, key string, a model.Account) (model.Secret, bool, error) {
	held, ok, err := secrets.Get(key)
	if err != nil || !ok || held.IsZero() {
		return model.Secret{}, false, err
	}
	record, isRecord := readBound(held.Reveal())
	if !isRecord {
		// Kept before binding: bound now, to the servers the account names. A rewrite that fails
		// is tried again on the next read; the secret is still the account's.
		_ = KeepSecret(secrets, key, a, held)
		return held, true, nil
	}
	if record.V > boundVersion || record.Secret == "" || !sameHost(record.IMAP, a.IMAP.Host) || !sameHost(record.SMTP, a.SMTP.Host) {
		return model.Secret{}, false, nil
	}
	secret := model.NewSecret(record.Secret)
	bind := false
	for _, side := range [...]struct{ bound, now string }{{record.CalDAV, davHost(a.CalDAV)}, {record.CardDAV, davHost(a.CardDAV)}} {
		switch {
		case side.now == "":
			// Nothing is sent over this side: what the record names stays.
		case side.bound == "" && record.V < 2:
			bind = true
		case side.bound == "":
			domain, _ := Domain(a.Email)
			if !davTrusted(side.now, domain, a) {
				return model.Secret{}, false, nil
			}
			bind = true
		case !sameHost(side.bound, side.now):
			return model.Secret{}, false, nil
		}
	}
	if bind {
		// A rewrite that fails is tried again on the next read.
		_ = KeepSecret(secrets, key, a, secret)
	}
	return secret, true, nil
}

// neverKept is whether nothing at all is held under key: not a secret kept for other servers, and
// not a store that could not be read.
func neverKept(secrets platform.Secrets, key string) bool {
	_, held, err := secrets.Get(key)
	return err == nil && !held
}

// KeepSecret keeps v under key, bound to the account's servers as they are now.
func KeepSecret(secrets platform.Secrets, key string, a model.Account, v model.Secret) error {
	record, err := json.Marshal(boundSecret{V: boundVersion, Secret: v.Reveal(), IMAP: a.IMAP.Host, SMTP: a.SMTP.Host,
		CalDAV: davHost(a.CalDAV), CardDAV: davHost(a.CardDAV)})
	if err != nil {
		return fmt.Errorf("accounts: binding the secret: %w", err)
	}
	return secrets.Set(key, model.NewSecret(string(record)))
}

// readBound is the record in a kept value; false for a value that is none (a bare secret).
func readBound(value string) (boundSecret, bool) {
	if len(value) > maxBoundRecord || !strings.HasPrefix(value, "{") {
		return boundSecret{}, false
	}
	var record boundSecret
	if err := json.Unmarshal([]byte(value), &record); err != nil || record.V < 1 {
		return boundSecret{}, false
	}
	return record, true
}

// davHost is the host of a CalDAV or CardDAV address, "" for none or one that does not read
// (nothing is sent there).
func davHost(address string) string {
	if address == "" {
		return ""
	}
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// CarrySecrets takes the account's password and refresh token along from its servers as they were
// (was) to those it names now: the owner's own change (a CalDAV or CardDAV address given or
// confirmed). A secret not given for was is left as it is; with the same hosts, nothing is done.
func (s *Service) CarrySecrets(was, now model.Account) error {
	if sameServers(was, now) && sameDAVHosts(was, now) {
		return nil
	}
	var errs []error
	for _, key := range []string{PasswordKey(was.ID), RefreshKey(was.ID)} {
		v, ok, err := ReadSecret(s.Secrets, key, was)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			errs = append(errs, KeepSecret(s.Secrets, key, now, v))
		}
	}
	return errors.Join(errs...)
}

// sameHost is whether two host names are one: a host name is the same in any case (RFC 4343).
func sameHost(a, b string) bool { return strings.EqualFold(a, b) }
