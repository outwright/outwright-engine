// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"time"
)

// EmailUpdate is a change to an Email, as a patch (RFC 8620 §5.3): each keyword set (true) or
// cleared (false), each mailbox it is put in (true) or taken out of (false); the others stay.
type EmailUpdate struct {
	Keywords, Mailboxes map[string]bool
}

func (u EmailUpdate) patch() map[string]any {
	out := map[string]any{}
	for prefix, m := range map[string]map[string]bool{"keywords/": u.Keywords, "mailboxIds/": u.Mailboxes} {
		for name, on := range m {
			if on {
				out[prefix+name] = true
			} else {
				out[prefix+name] = nil
			}
		}
	}
	return out
}

// SetEmails changes Emails and destroys others in one Email/set.
func (c *Client) SetEmails(ctx context.Context, update map[string]EmailUpdate, destroy []string) (SetResult, error) {
	fields := map[string]any{}
	if len(update) > 0 {
		patches := map[string]any{}
		for id, u := range update {
			patches[id] = u.patch()
		}
		fields["update"] = patches
	}
	if len(destroy) > 0 {
		fields["destroy"] = destroy
	}
	return c.setMethod(ctx, "Email/set", fields)
}

// Import makes an email of the blob in the mailboxes with the keywords (Email/import); its id.
func (c *Client) Import(ctx context.Context, blobID string, mailboxes, keywords []string, received time.Time) (string, error) {
	one := importOf(blobID, mailboxes, keywords)
	if !received.IsZero() {
		one["receivedAt"] = received.UTC().Format(time.RFC3339)
	}
	return c.imported(ctx, map[string]any{"emails": map[string]any{"i": one}})
}

// ImportInState is Import made only while the Email state is still state (ifInState, RFC 8621
// §4.8): otherwise ErrStateMismatch, with nothing added.
func (c *Client) ImportInState(ctx context.Context, state, blobID string, mailboxes, keywords []string) (string, error) {
	id, err := c.imported(ctx, map[string]any{"ifInState": state,
		"emails": map[string]any{"i": importOf(blobID, mailboxes, keywords)}})
	var m *MethodError
	if errors.As(err, &m) && m.Type == "stateMismatch" {
		return "", ErrStateMismatch
	}
	return id, err
}

// importOf is one email of an Email/import.
func importOf(blobID string, mailboxes, keywords []string) map[string]any {
	boxes, kws := map[string]bool{}, map[string]bool{}
	for _, m := range mailboxes {
		boxes[m] = true
	}
	for _, k := range keywords {
		kws[k] = true
	}
	return map[string]any{"blobId": blobID, "mailboxIds": boxes, "keywords": kws}
}

// imported is the id of the one email an Email/import of the arguments makes.
func (c *Client) imported(ctx context.Context, args map[string]any) (string, error) {
	responses, err := c.call(ctx, []invocation{{name: "Email/import", id: "0", args: c.args(args)}})
	if err != nil {
		return "", err
	}
	raw, err := result(responses, "0", "Email/import")
	if err != nil {
		return "", err
	}
	r, err := readSetResult(raw)
	if err != nil {
		return "", err
	}
	if id, ok := r.Created["i"]; ok {
		return id, nil
	}
	return "", &MethodError{Type: r.NotCreated["i"]}
}
