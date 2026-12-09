// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Which protocol an account's mail comes over: a provider says whether JMAP may be tried (the
// owner's own server may; Gmail offers none), the server answers whether it offers it, and the
// owner's Use JMAP setting says whether it is used.

// JMAPTrier is a provider whose accounts' servers may offer JMAP: they are asked. A provider that
// is no JMAPTrier is never asked.
type JMAPTrier interface {
	TriesJMAP() bool
}

// TriesJMAP is true: a standard account's server may offer JMAP.
func (Standard) TriesJMAP() bool { return true }

// MayTryJMAP is whether the account's server is asked whether it offers JMAP: its provider says it
// may, its mail does not come over Graph, and its server is not on loopback with no JMAP server
// named (whatever answers there would be sent the account's password).
func (s *Service) MayTryJMAP(a model.Account) bool {
	if a.MailVia == model.MailViaGraph || s.Providers == nil || s.JMAPHost == nil && IsLoopback(a.IMAP.Host) {
		return false
	}
	p, ok := s.Providers.Provider(a.Provider)
	if !ok {
		return false
	}
	t, ok := p.(JMAPTrier)
	return ok && t.TriesJMAP()
}

// IsLoopback is whether host names this computer: localhost, ::1 or any of 127.0.0.0/8.
func IsLoopback(host string) bool { return httpx.IsLoopback(host) }

// ProbeJMAP asks the account's server whether it offers JMAP for its mail: a session read with
// the account's credential and an Email/get answered is an offer, a session refused as not there (a
// 404) or without mail is none; either is kept (JMAPOffered). Anything else (the server out of
// reach, timing out, refusing the sign-in) tells nothing, keeps nothing and is the error.
func (s *Service) ProbeJMAP(ctx context.Context, a model.Account) (bool, error) {
	if !s.MayTryJMAP(a) {
		return false, nil
	}
	offered, err := s.askJMAP(ctx, a)
	if err != nil {
		return false, err
	}
	if err := s.Store.SetAccountSetting(ctx, a.ID, store.SettingJMAPOffered, boolJSON(offered)); err != nil &&
		!errors.Is(err, store.ErrNoSuchAccount) {
		return false, err
	}
	return offered, nil
}

// askJMAP is ProbeJMAP's question, nothing kept.
func (s *Service) askJMAP(ctx context.Context, a model.Account) (bool, error) {
	c, err := s.JMAP(ctx, a)
	if err != nil {
		if JMAPRefused(err) {
			return false, nil
		}
		if errors.Is(err, jmap.ErrAuth) {
			s.ForgetJMAP(a.ID)
		}
		return false, err
	}
	if !c.Session().HasMail() {
		return false, nil
	}
	if _, err := c.EmailState(ctx); err != nil {
		if JMAPRefused(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// JMAPRefused is whether err is a server's refusal of JMAP for good: not there (a 404), or no mail
// in the session. A failure to reach it, a timeout or a busy server is none.
func JMAPRefused(err error) bool {
	var h *jmap.HTTPError
	return errors.Is(err, jmap.ErrNotFound) || errors.As(err, &h) && h.Status == 404
}

// JMAPOffered is whether the account's server offered JMAP when last asked; false before it was.
func (s *Service) JMAPOffered(ctx context.Context, id model.AccountID) (bool, error) {
	return s.boolSetting(ctx, id, store.SettingJMAPOffered, false)
}

// SetJMAPOffered keeps whether the account's server offers JMAP: false once it refused it for good
// on several syncs in a row.
func (s *Service) SetJMAPOffered(ctx context.Context, id model.AccountID, offered bool) error {
	return s.Store.SetAccountSetting(ctx, id, store.SettingJMAPOffered, boolJSON(offered))
}

// UseJMAP is the account's Use JMAP setting: on until the owner turns it off.
func (s *Service) UseJMAP(ctx context.Context, id model.AccountID) (bool, error) {
	return s.boolSetting(ctx, id, store.SettingUseJMAP, true)
}

// SetUseJMAP keeps the account's Use JMAP setting.
func (s *Service) SetUseJMAP(ctx context.Context, id model.AccountID, on bool) error {
	return s.Store.SetAccountSetting(ctx, id, store.SettingUseJMAP, boolJSON(on))
}

// boolSetting is the account's yes-or-no setting under key, byDefault when none (or none that
// reads) is kept.
func (s *Service) boolSetting(ctx context.Context, id model.AccountID, key string, byDefault bool) (bool, error) {
	v, ok, err := s.Store.AccountSetting(ctx, id, key)
	switch {
	case err != nil:
		return byDefault, err
	case !ok:
		return byDefault, nil
	case v == "true":
		return true, nil
	case v == "false":
		return false, nil
	}
	return byDefault, nil
}

func boolJSON(on bool) string {
	if on {
		return "true"
	}
	return "false"
}
