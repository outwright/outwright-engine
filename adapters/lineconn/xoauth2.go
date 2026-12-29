// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"encoding/base64"
	"strconv"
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

// OAuthBearer is the SASL OAUTHBEARER initial response (RFC 7628 section 3.1): base64 of
// "n,a=<user>,^Ahost=<host>^Aport=<port>^Aauth=Bearer <token>^A^A" ("n,," when user is ""), the
// user's comma and equals sign escaped (RFC 5801 section 4), kept a Secret up to the write. It
// refuses an empty token, and a control character in any part, which would break the framing.
func OAuthBearer(user, host string, port uint16, token model.Secret) (model.Secret, bool) {
	t := token.Reveal()
	if t == "" || strings.ContainsFunc(t, isControl) || strings.ContainsFunc(user, isControl) ||
		strings.ContainsFunc(host, isControl) {
		return model.Secret{}, false
	}
	header := "n,,"
	if user != "" {
		header = "n,a=" + strings.NewReplacer("=", "=3D", ",", "=2C").Replace(user) + ","
	}
	text := header + "\x01host=" + host + "\x01port=" + strconv.FormatUint(uint64(port), 10) + "\x01auth=Bearer " + t + "\x01\x01"
	return model.NewSecret(base64.StdEncoding.EncodeToString([]byte(text))), true
}
