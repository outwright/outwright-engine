// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// ServerID is the fields the account's IMAP server names itself with (RFC 2971 ID: name,
// version, …), asked on the account's own connection; empty when the server offers no ID. Its
// values are the server's text.
func (s *Syncer) ServerID(ctx context.Context) (map[string]string, error) {
	var fields map[string]string
	err := s.inTurn(ctx, RoleSync, func(ctx context.Context, c *imap.Client) error {
		var err error
		fields, err = c.ServerID(ctx)
		if err != nil {
			return imapErr(err)
		}
		return nil
	})
	return fields, err
}

// ServerID is the account's IMAP server's ID (Syncer.ServerID); ErrUnknownAccount for an account
// not synced here.
func (c *Coordinator) ServerID(ctx context.Context, account model.AccountID) (map[string]string, error) {
	s, ok := c.Syncer(account)
	if !ok {
		return nil, ErrUnknownAccount
	}
	return s.ServerID(ctx)
}

// ServerID is the account's IMAP server's ID (RFC 2971). JMAP names no server software and the
// syncer keeps no IMAP connection, so the IMAP server is asked on a connection of its own, before
// any sign-in (RFC 2971 allows ID in every state), and the connection is let go; nothing when the
// account names no IMAP server or the server offers no ID before sign-in.
func (s *JMAPSyncer) ServerID(ctx context.Context) (map[string]string, error) {
	a := s.Account()
	if a.IMAP.Host == "" {
		return nil, nil
	}
	at, ok := accounts.Endpoint(a.IMAP)
	if !ok {
		return nil, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: accounts.ErrUnknownSecurity}}
	}
	c, err := imap.Connect(retry.WithAccount(ctx, string(a.ID)), at, s.accounts.TLS)
	if err != nil {
		return nil, imapErr(err)
	}
	defer logOut(c, afterLogoutWait)
	fields, err := c.ServerID(ctx)
	if err != nil {
		return nil, imapErr(err)
	}
	return fields, nil
}
