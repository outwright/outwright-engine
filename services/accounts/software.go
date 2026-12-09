// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"net/http"
	"net/url"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/model"
)

// maxSoftware is the longest Server header kept.
const maxSoftware = 512

// davSoftware is what the account's CalDAV or CardDAV server says it runs (its Server header),
// read from one OPTIONS request to the account's address with its credential; empty where the
// side is off, comes over Graph, has no address, or the server says nothing. The text is the
// server's. An error when the server was to be asked and could not be (no credential, no
// answer), none when there is no server to ask.
func (s *Service) davSoftware(ctx context.Context, a model.Account, service DAVService) (string, error) {
	address, off, graph := a.CalDAV, a.CalDAVOff, a.CalendarVia == model.CalendarViaGraph
	if service == CardDAV {
		address, off, graph = a.CardDAV, a.CardDAVOff, a.ContactsVia == model.ContactsViaGraph
	}
	if address == "" || off || graph {
		return "", nil
	}
	at, err := url.Parse(address)
	if err != nil || at.Hostname() == "" {
		return "", nil
	}
	c, err := s.Credentials(ctx, a)
	if err != nil {
		return "", err
	}
	client := dav.Client{HTTP: s.httpClient(), User: a.User, Password: c.Password, Token: c.AccessToken,
		Hosts: DAVHosts(at, a)}
	reply, err := client.Send(ctx, http.MethodOptions, at, nil, nil)
	if err != nil {
		return "", err
	}
	software := reply.Header.Get("Server")
	if len(software) > maxSoftware {
		return "", nil
	}
	return software, nil
}
