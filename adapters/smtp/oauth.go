// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// authenticateToken signs in with an OAuth access token: AUTH XOAUTH2 with its initial response
// (RFC 4954), or AUTH OAUTHBEARER (RFC 7628) naming the endpoint's host and port when bearer. A
// refused token comes back as a 334 error challenge; it is answered with an empty line (%x01 for
// OAUTHBEARER, RFC 7628 section 3.2.3), and the server's final reply fails as authentication
// failed unless it is the server's failure of the moment or its setup (authAnswer; no reply is
// the connection's failure). A server not offering the
// mechanism is KindXOAuth2NotOffered, with nothing sent.
func authenticateToken(w wire, features map[string]bool, e lineconn.Endpoint, user string, token model.Secret, bearer bool) error {
	mechanism, ack := "XOAUTH2", ""
	if bearer {
		mechanism, ack = "OAUTHBEARER", "AQ=="
	}
	if !authMethods(keys(features))[mechanism] {
		return fail(KindXOAuth2NotOffered)
	}
	var initial model.Secret
	var ok bool
	if bearer {
		initial, ok = lineconn.OAuthBearer(user, e.Host, e.Port, token)
	} else {
		initial, ok = lineconn.XOAuth2(user, token)
	}
	if !ok {
		return fail(KindAuthenticationFailed)
	}
	if err := w.sendSecret("AUTH " + mechanism + " " + initial.Reveal()); err != nil {
		return err
	}
	rep, err := w.reply()
	if err != nil {
		return err
	}
	switch {
	case rep.code == 235:
		return nil
	case rep.code == 334:
		if err := w.send(ack); err != nil {
			return err
		}
		final, err := w.reply()
		if err != nil {
			// No reply at all: the connection's failure, not a refusal.
			return err
		}
		return authAnswer(final, true)
	}
	return authAnswer(rep, false)
}
