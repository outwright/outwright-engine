// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"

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
		saslIR := c.has("SASL-IR")
		tag := c.nextTag()
		var col collected
		line := tag + " AUTHENTICATE XOAUTH2"
		if saslIR {
			line += " " + initial.Reveal()
		}
		if err := c.write([]byte(line + "\r\n")); err != nil {
			return err
		}
		done, err := c.responses(tag, true, &col)
		if err == nil && done == nil && !saslIR {
			if err = c.write([]byte(initial.Reveal() + "\r\n")); err == nil {
				done, err = c.responses(tag, true, &col)
			}
		}
		if err == nil && done == nil {
			// The error challenge: an empty response asks the server to end with NO.
			if err = c.write([]byte("\r\n")); err == nil {
				done, err = c.responses(tag, false, &col)
			}
		}
		if err != nil {
			return err
		}
		// The server's words after an AUTHENTICATE may repeat what it was sent; never pass them on.
		if done == nil || done.status != statusOK {
			return &Error{Kind: KindAuthenticationFailed}
		}
		if err := c.refreshCapabilities(done.code, done.hasCode); err != nil {
			return err
		}
		return c.enableResync()
	})
}
