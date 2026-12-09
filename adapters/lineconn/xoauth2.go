// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"encoding/base64"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// XOAuth2 is the SASL XOAUTH2 initial response IMAP and SMTP send for an OAuth access token:
// base64 of "user=<address>^Aauth=Bearer <token>^A^A", kept a Secret up to the write. It refuses an empty token or one with a
// control character, which would break the framing; control characters are taken out of user.
func XOAuth2(user string, token model.Secret) (model.Secret, bool) {
	t := token.Reveal()
	if t == "" || strings.ContainsFunc(t, isControl) {
		return model.Secret{}, false
	}
	name := strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, user)
	return model.NewSecret(base64.StdEncoding.EncodeToString([]byte("user=" + name + "\x01auth=Bearer " + t + "\x01\x01"))), true
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }
