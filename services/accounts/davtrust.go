// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"net/url"
	"slices"

	"github.com/outwright/outwright-engine/model"
)

// DAVHosts are where the account's password may go over CalDAV and CardDAV: the DAV address's own
// host and the account's mail hosts, never a host a redirect names. One rule for sync and for the
// check when an account is added (DAVTrust.swift). An account that signs in in the browser has a
// token its provider gave for the provider's own services, which names no DAV host: none.
func DAVHosts(context *url.URL, a model.Account) []string {
	if a.Auth == model.AuthOAuth {
		return nil
	}
	hosts := []string{normalizeHost(a.IMAP.Host)}
	for _, h := range []string{a.SMTP.Host, context.Hostname()} {
		if h = normalizeHost(h); h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return slices.DeleteFunc(hosts, func(h string) bool { return h == "" })
}

// davTrusted is whether host is on the address's domain or below it, or one of the account's own
// mail hosts: the owner need not be asked before a password goes there.
func davTrusted(host, domain string, a model.Account) bool {
	host = normalizeHost(host)
	if host == domain || hasSuffixLabel(host, domain) {
		return true
	}
	return host == normalizeHost(a.IMAP.Host) || host == normalizeHost(a.SMTP.Host)
}

func hasSuffixLabel(host, domain string) bool {
	return len(host) > len(domain)+1 && host[len(host)-len(domain)-1:] == "."+domain
}
