// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
)

// keptSession is an account's JMAP session and what it was signed in to.
type keptSession struct {
	client     *jmap.Client
	host, user string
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
	c, _, err := jmap.Open(ctx, s.JMAPHTTP, host, auth)
	if err != nil {
		return nil, err
	}
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if s.sessions == nil {
		s.sessions = map[model.AccountID]keptSession{}
	}
	s.sessions[a.ID] = keptSession{client: c, host: host, user: a.User}
	return c, nil
}

// ForgetJMAP lets go of the account's JMAP session (its sign-in refused, its password changed, the
// account removed): the next JMAP signs in again, with the credential the account has then.
func (s *Service) ForgetJMAP(id model.AccountID) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	delete(s.sessions, id)
}
