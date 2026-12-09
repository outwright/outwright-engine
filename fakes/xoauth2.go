// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"encoding/base64"
	"strings"
)

// TokenAttempt is one XOAUTH2 sign-in a fake IMAP or SMTP server received.
type TokenAttempt struct {
	User     string
	Accepted bool
	// InitialResponse is whether the response came with the command (SASL-IR), not after a
	// continuation.
	InitialResponse bool
}

// XOAuth2ErrorChallenge is the base64 JSON error challenge Microsoft-style servers send for a
// refused token.
var XOAuth2ErrorChallenge = base64.StdEncoding.EncodeToString(
	[]byte(`{"status":"401","schemes":"Bearer","scope":"https://outlook.office.com/"}`))

// DecodeXOAuth2 reads the user and token in a base64 XOAUTH2 initial response; ok is false when
// it is not one.
func DecodeXOAuth2(b64 string) (user, token string, ok bool) {
	data, err := base64.StdEncoding.DecodeString(strings.Trim(b64, " \t"))
	if err != nil {
		return "", "", false
	}
	fields := strings.Split(string(data), "\x01")
	if len(fields) != 4 || fields[2] != "" || fields[3] != "" ||
		!strings.HasPrefix(fields[0], "user=") || !strings.HasPrefix(fields[1], "auth=Bearer ") {
		return "", "", false
	}
	return strings.TrimPrefix(fields[0], "user="), strings.TrimPrefix(fields[1], "auth=Bearer "), true
}
