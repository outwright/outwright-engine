// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// TokenAttempt is one XOAUTH2 or OAUTHBEARER sign-in a fake IMAP or SMTP server received.
type TokenAttempt struct {
	User     string
	Accepted bool
	// Host and Port are what an OAUTHBEARER response named (RFC 7628 section 3.1); "" for XOAUTH2.
	Host, Port string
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

// OAuthBearerChallenge is the base64 JSON error challenge (RFC 7628 section 3.2.2) a fake sends
// for a refused OAUTHBEARER token, naming openIDConfiguration when it is not "".
func OAuthBearerChallenge(openIDConfiguration string) string {
	answer := map[string]string{"status": "invalid_token", "scope": "urn:ietf:params:oauth:scope:mail"}
	if openIDConfiguration != "" {
		answer["openid-configuration"] = openIDConfiguration
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(data)
}

// DecodeOAuthBearer reads a base64 OAUTHBEARER initial response (RFC 7628 section 3.1): the
// authorization identity of its GS2 header, its host and port, and its token; ok is false when it
// is not one.
func DecodeOAuthBearer(b64 string) (user, host, port, token string, ok bool) {
	data, err := base64.StdEncoding.DecodeString(strings.Trim(b64, " \t"))
	if err != nil {
		return "", "", "", "", false
	}
	text, ended := strings.CutSuffix(string(data), "\x01\x01")
	if !ended {
		return "", "", "", "", false
	}
	fields := strings.Split(text, "\x01")
	header, found := strings.CutPrefix(fields[0], "n,")
	if !found || !strings.HasSuffix(header, ",") {
		return "", "", "", "", false
	}
	header = strings.TrimSuffix(header, ",")
	if header != "" {
		name, isName := strings.CutPrefix(header, "a=")
		if !isName {
			return "", "", "", "", false
		}
		user = strings.NewReplacer("=2C", ",", "=3D", "=").Replace(name)
	}
	for _, f := range fields[1:] {
		key, value, _ := strings.Cut(f, "=")
		switch key {
		case "host":
			host = value
		case "port":
			port = value
		case "auth":
			t, bearer := strings.CutPrefix(value, "Bearer ")
			if !bearer {
				return "", "", "", "", false
			}
			token = t
		}
	}
	return user, host, port, token, token != ""
}
