// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// maxMeAddresses is the most addresses read from the mailbox.
const maxMeAddresses = 1000

// MeAddresses is the addresses the signed-in mailbox has: its proxyAddresses of type SMTP (the
// primary "SMTP:" and the others "smtp:"), the type prefix taken off and each once, else its mail
// alone. Reading proxyAddresses needs User.Read; without the consent it is ErrForbidden.
func (c *Client) MeAddresses(ctx context.Context) ([]string, error) {
	u, err := c.url("me", param{"$select", "mail,proxyAddresses"})
	if err != nil {
		return nil, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{})
	if err != nil {
		return nil, err
	}
	found, ok := parseMe(data)
	if !ok {
		return nil, fail(KindMalformed)
	}
	return found, nil
}

// parseMe is the addresses of a GET me answer; false when it is no object.
func parseMe(data []byte) ([]string, bool) {
	var me struct {
		Mail           *string           `json:"mail"`
		ProxyAddresses []json.RawMessage `json:"proxyAddresses"`
	}
	if json.Unmarshal(data, &me) != nil {
		return nil, false
	}
	out := []string{}
	seen := map[string]bool{}
	add := func(a string) {
		a = strings.TrimSpace(a)
		if a == "" || seen[strings.ToLower(a)] || len(out) == maxMeAddresses {
			return
		}
		seen[strings.ToLower(a)] = true
		out = append(out, a)
	}
	for _, raw := range me.ProxyAddresses {
		var entry string
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}
		if kind, address, ok := strings.Cut(entry, ":"); ok && strings.EqualFold(kind, "smtp") {
			add(address)
		}
	}
	if len(out) == 0 && me.Mail != nil {
		add(*me.Mail)
	}
	return out, true
}

// CheckMail is whether the signed-in mailbox's mail can be read: GET me, then GET its Inbox, each
// asking for the id alone. A token without mail's consent, or a mailbox the organization keeps
// from the app, is ErrForbidden.
func (c *Client) CheckMail(ctx context.Context) error {
	for _, path := range []string{"me", "me/mailFolders/inbox"} {
		u, err := c.url(path, param{"$select", "id"})
		if err != nil {
			return err
		}
		if _, err := c.send(ctx, http.MethodGet, u, request{}); err != nil {
			return err
		}
	}
	return nil
}
