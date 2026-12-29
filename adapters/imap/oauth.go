// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// AuthenticateXOAuth2 signs in with an OAuth access token: AUTHENTICATE XOAUTH2 (RFC 3501
// section 6.2.2, SASL-IR by RFC 4959). With SASL-IR the initial response goes on the command
// line, else after the server's `+`. A refused token comes back as a `+` with an error
// challenge; it is answered with an empty line, the server ends the command, and this fails
// with KindAuthenticationFailed. A token with a control character is refused unsent.
func (c *Client) AuthenticateXOAuth2(ctx context.Context, user string, token model.Secret) error {
	return c.perform(ctx, func() error {
		initial, ok := lineconn.XOAuth2(user, token)
		if !ok {
			return &Error{Kind: KindAuthenticationFailed}
		}
		if !c.has("AUTH=XOAUTH2") {
			return &Error{Kind: KindExtensionMissing}
		}
		_, err := c.authenticateToken("XOAUTH2", initial, "")
		return err
	})
}

// AuthenticateOAuthBearer signs in with an OAuth access token: AUTHENTICATE OAUTHBEARER (RFC
// 7628), naming the host and port connected to, SASL-IR as for XOAUTH2. A refused token's error
// challenge is answered with %x01 (RFC 7628 section 3.2.3), the server ends the command, and this
// fails with KindAuthenticationFailed. A token, user or host with a control character is refused
// unsent.
func (c *Client) AuthenticateOAuthBearer(ctx context.Context, user, host string, port uint16, token model.Secret) error {
	return c.perform(ctx, func() error {
		initial, ok := lineconn.OAuthBearer(user, host, port, token)
		if !ok {
			return &Error{Kind: KindAuthenticationFailed}
		}
		if !c.has("AUTH=OAUTHBEARER") {
			return &Error{Kind: KindExtensionMissing}
		}
		_, err := c.authenticateToken("OAUTHBEARER", initial, bearerAck)
		return err
	})
}

// ProbeOAuthBearer asks a server that offers OAUTHBEARER for its failure answer (RFC 7628
// section 3.2.2) by signing in with a meaningless token, and answers that answer's JSON, decoded
// and bounded; that JSON may name the server's `openid-configuration`. ok is false when the
// server does not offer OAUTHBEARER (nothing is sent), or gives no such answer.
func (c *Client) ProbeOAuthBearer(ctx context.Context, host string, port uint16) (failure []byte, ok bool) {
	_ = c.perform(ctx, func() error {
		if !c.has("AUTH=OAUTHBEARER") {
			return nil
		}
		initial, valid := lineconn.OAuthBearer("", host, port, model.NewSecret(probeToken))
		if !valid {
			return nil
		}
		challenge, err := c.authenticateToken("OAUTHBEARER", initial, bearerAck)
		if err != nil {
			failure, ok = oauthBearerFailure(challenge)
		}
		return err
	})
	return failure, ok
}

// probeToken is a syntactically valid bearer token (RFC 6750 section 2.1) no server issued.
const probeToken = "outwright-probe"

// bearerAck is the response to an OAUTHBEARER error challenge: %x01, base64 (RFC 7628 section 3.2.3).
const bearerAck = "AQ=="

// maxOAuthBearerFailure bounds a failure answer's decoded JSON.
const maxOAuthBearerFailure = 8 << 10

// authenticateToken runs AUTHENTICATE with a token's initial response: on the command line with
// SASL-IR, else after the server's `+`. An error challenge is answered with ack and its text
// returned; the command then ends as KindAuthenticationFailed.
func (c *Client) authenticateToken(mechanism string, initial model.Secret, ack string) (challenge string, err error) {
	saslIR := c.has("SASL-IR")
	tag := c.nextTag()
	var col collected
	var done *completion
	defer c.timed([]argument{word("AUTHENTICATE")}, time.Now(), &done, &err)
	line := tag + " AUTHENTICATE " + mechanism
	if saslIR {
		line += " " + initial.Reveal()
	}
	if err = c.write([]byte(line + "\r\n")); err != nil {
		return "", err
	}
	done, err = c.responses(tag, true, &col)
	if err == nil && done == nil && !saslIR {
		if err = c.write([]byte(initial.Reveal() + "\r\n")); err == nil {
			done, err = c.responses(tag, true, &col)
		}
	}
	if err == nil && done == nil {
		// The error challenge: the ack asks the server to end with NO.
		challenge = col.challenge
		if err = c.write([]byte(ack + "\r\n")); err == nil {
			done, err = c.responses(tag, false, &col)
		}
	}
	if err != nil {
		return "", err
	}
	// The server's words after an AUTHENTICATE may repeat what it was sent; never pass them on.
	if done == nil || done.status != statusOK {
		return challenge, signInFailure(done)
	}
	if err = c.refreshCapabilities(done.code, done.hasCode); err != nil {
		return "", err
	}
	err = c.enableResync()
	return "", err
}

// oauthBearerFailure is the JSON of a base64 OAUTHBEARER error challenge, or false when it is
// not valid JSON within maxOAuthBearerFailure.
func oauthBearerFailure(text string) ([]byte, bool) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > base64.StdEncoding.EncodedLen(maxOAuthBearerFailure) {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(data) > maxOAuthBearerFailure || !json.Valid(data) {
		return nil, false
	}
	return data, true
}
