// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
)

// keptSession is an account's JMAP session and what it was signed in to.
type keptSession struct {
	client     *jmap.Client
	host, user string
	// token is the access token the session signed in with; zero for a password.
	token model.Secret
}

// JMAP is the account's JMAP session (its API, limits, account and URLs), signed in with its
// credential: Basic for a password, Bearer for a token. It is kept per account, for every service
// that speaks JMAP (mail, vacation replies, masked addresses), until ForgetJMAP, the account's
// server or user changes, or the server's answers say the session changed (jmap.Client.Stale).
func (s *Service) JMAP(ctx context.Context, a model.Account) (*jmap.Client, error) {
	host := a.IMAP.Host
	if s.JMAPHost != nil {
		host = s.JMAPHost(a)
	}
	s.sessionsMu.Lock()
	kept, ok := s.sessions[a.ID]
	s.sessionsMu.Unlock()
	if ok && kept.host == host && kept.user == a.User && !kept.client.Stale() {
		return kept.client, nil
	}
	cred, err := s.Credentials(ctx, a)
	if err != nil {
		return nil, err
	}
	auth := jmap.Auth{User: a.User, Password: cred.Password, Token: cred.AccessToken}
	// Its server's asks to wait are logged with the account.
	c, _, err := jmap.Open(retry.WithAccount(ctx, string(a.ID)), s.JMAPHTTP, host, auth)
	if err != nil {
		if errors.Is(err, jmap.ErrAuth) && !cred.AccessToken.IsZero() {
			// The token refused is dropped, so the next sign-in renews it; JMAPRefused says whether
			// that is worth a try, as for a kept session's.
			worth := s.invalidate(a, cred.AccessToken)
			s.sessionsMu.Lock()
			if s.openRefused == nil {
				s.openRefused = map[model.AccountID]bool{}
			}
			s.openRefused[a.ID] = worth
			s.sessionsMu.Unlock()
		}
		return nil, err
	}
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	delete(s.openRefused, a.ID)
	if s.sessions == nil {
		s.sessions = map[model.AccountID]keptSession{}
	}
	s.sessions[a.ID] = keptSession{client: c, host: host, user: a.User, token: cred.AccessToken}
	return c, nil
}

// ForgetJMAP lets go of the account's JMAP session (its sign-in refused, its password changed, the
// account removed): the next JMAP signs in again, with the credential the account has then.
func (s *Service) ForgetJMAP(id model.AccountID) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	delete(s.sessions, id)
	delete(s.openRefused, id)
}

// JMAPRefused lets go of the account's JMAP session, its sign-in refused (a 401), and tells the
// account's provider the token it signed in with was refused, as Graph's and SMTP's are: whether a
// renewed one is worth a try. With no session kept, it is a token refused as the session was opened
// (JMAP dropped it then), whose answer it gives once. A session signed in with a password has none.
func (s *Service) JMAPRefused(a model.Account) bool {
	s.sessionsMu.Lock()
	kept, ok := s.sessions[a.ID]
	delete(s.sessions, a.ID)
	worth, refusedAtOpen := s.openRefused[a.ID]
	delete(s.openRefused, a.ID)
	s.sessionsMu.Unlock()
	if !ok {
		return refusedAtOpen && worth
	}
	if kept.token.IsZero() {
		return false
	}
	return s.invalidate(a, kept.token)
}
