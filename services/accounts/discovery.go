// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package accounts holds the owner's mail accounts: finding an address's servers, checking a
// sign-in before anything is kept, the account rows in the store and their secrets in the
// system's secret store, the providers a build carries, and each account's turn to talk to its
// servers.
package accounts

import (
	"context"
	"errors"
	"strings"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// Discovery is the servers found for an address.
type Discovery struct {
	IMAP, SMTP model.Endpoint
	// OutsideDomain: a server is outside the address's domain (another company's host, or
	// somebody who took over the DNS records). The owner is asked before a password goes there.
	OutsideDomain bool
	// Guessed: no SRV record named a server, and the usual names for the domain are a guess.
	Guessed bool
}

// ErrNoDomain is an address without a domain that can be looked up.
var ErrNoDomain = errors.New("accounts: the address has no domain to look up")

// Discover finds an address's mail servers from its domain: SRV records for IMAP over TLS and
// for submission (RFC 6186, RFC 8314), else the usual names. Only the domain is looked up. A
// lookup that fails counts as no record; only an ended ctx is an error.
func Discover(ctx context.Context, r doh.Resolver, email string) (Discovery, error) {
	domain, ok := Domain(email)
	if !ok {
		return Discovery{}, ErrNoDomain
	}
	tls, startTLS := string(lineconn.TLS), string(lineconn.StartTLS)
	lookup := func(name, security string) (model.Endpoint, bool, error) {
		records, err := r.SRV(ctx, name)
		if cerr := ctx.Err(); cerr != nil {
			return model.Endpoint{}, false, cerr
		}
		if err != nil {
			return model.Endpoint{}, false, nil
		}
		e, ok := best(records, security)
		return e, ok, nil
	}
	imap, foundIMAP, err := lookup("_imaps._tcp."+domain, tls)
	if err != nil {
		return Discovery{}, err
	}
	if !foundIMAP {
		imap = model.Endpoint{Host: "imap." + domain, Port: 993, Security: tls}
	}
	smtp, foundSMTP, err := lookup("_submissions._tcp."+domain, tls)
	if err != nil {
		return Discovery{}, err
	}
	if !foundSMTP {
		if smtp, foundSMTP, err = lookup("_submission._tcp."+domain, startTLS); err != nil {
			return Discovery{}, err
		}
	}
	if !foundSMTP {
		smtp = model.Endpoint{Host: "smtp." + domain, Port: 465, Security: tls}
	}
	outside := func(host string) bool { return host != domain && !strings.HasSuffix(host, "."+domain) }
	return Discovery{
		IMAP: imap, SMTP: smtp,
		OutsideDomain: outside(imap.Host) || outside(smtp.Host),
		Guessed:       !foundIMAP || !foundSMTP,
	}, nil
}

// Domain is the lower-case domain after the last "@", when it is a host name of two or more
// labels.
func Domain(email string) (string, bool) {
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return "", false
	}
	domain := strings.TrimSuffix(strings.ToLower(email[at+1:]), ".")
	if !doh.IsHostName(domain, false) || !strings.Contains(domain, ".") {
		return "", false
	}
	return domain, true
}

// best is the record of lowest priority with a usable target and port; "." means not offered.
func best(records []doh.SRV, security string) (model.Endpoint, bool) {
	var chosen model.Endpoint
	var priority uint16
	found := false
	for _, r := range records {
		host := strings.TrimSuffix(strings.ToLower(r.Target), ".")
		if r.Port == 0 || !doh.IsHostName(host, false) {
			continue
		}
		if !found || r.Priority < priority {
			chosen, priority, found = model.Endpoint{Host: host, Port: r.Port, Security: security}, r.Priority, true
		}
	}
	return chosen, found
}
