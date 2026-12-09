// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// authenticateToken signs in with an OAuth access token: AUTH XOAUTH2 with its initial response
// (RFC 4954). A refused token comes back as a 334 error challenge; it is answered with an empty
// line, and the server's final reply, whatever it is, fails as authentication failed (no reply
// is the connection's failure).
func authenticateToken(w wire, features map[string]bool, user string, token model.Secret) error {
	if !authMethods(keys(features))["XOAUTH2"] {
		return fail(KindXOAuth2NotOffered)
	}
	initial, ok := lineconn.XOAuth2(user, token)
	if !ok {
		return fail(KindAuthenticationFailed)
	}
	if err := w.sendSecret("AUTH XOAUTH2 " + initial.Reveal()); err != nil {
		return err
	}
	rep, err := readReply(w.c)
	if err != nil {
		return err
	}
	switch {
	case rep.code == 235:
		return nil
	case rep.code == 334:
		if err := w.send(""); err != nil {
			return err
		}
		final, err := readReply(w.c)
		if err != nil {
			// No reply at all: the connection's failure, not a refusal.
			return err
		}
		return authFailed(final)
	case authFailure(rep.code):
		return authFailed(rep)
	}
	// The server's words after a token may repeat it; never pass them on.
	return &Error{Kind: KindRejected, Code: rep.code}
}
