// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"context"
	"slices"
	"sync"

	"github.com/outwright/outwright-engine/adapters/doh"
)

// DoH is a doh.Resolver with the records a test sets, which remembers every name it was asked.
// Its zero value answers nothing.
type DoH struct {
	mu    sync.Mutex
	srv   map[string][]doh.SRV
	mx    map[string][]doh.MX
	cname map[string]string
	asked []string
	// Err fails every lookup with this error, as a resolver that cannot be reached.
	Err error
}

var (
	_ doh.Resolver      = (*DoH)(nil)
	_ doh.CNAMEResolver = (*DoH)(nil)
)

// SetCNAME makes target the canonical name host is an alias of.
func (d *DoH) SetCNAME(host, target string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cname == nil {
		d.cname = map[string]string{}
	}
	d.cname[host] = target
}

// CNAME is the target set for host; none (found false) for any other.
func (d *DoH) CNAME(ctx context.Context, host string) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, host)
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if d.Err != nil {
		return "", false, d.Err
	}
	target, ok := d.cname[host]
	return target, ok, nil
}

// SetSRV makes records the answer for name.
func (d *DoH) SetSRV(name string, records ...doh.SRV) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.srv == nil {
		d.srv = map[string][]doh.SRV{}
	}
	d.srv[name] = records
}

// SetMX makes records the domain's mail exchangers.
func (d *DoH) SetMX(domain string, records ...doh.MX) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.mx == nil {
		d.mx = map[string][]doh.MX{}
	}
	d.mx[domain] = records
}

// Asked is every name looked up, in order.
func (d *DoH) Asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.asked)
}

// SRV is the records set for name.
func (d *DoH) SRV(ctx context.Context, name string) ([]doh.SRV, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, name)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Err != nil {
		return nil, d.Err
	}
	return slices.Clone(d.srv[name]), nil
}

// MX is the mail exchangers set for domain.
func (d *DoH) MX(ctx context.Context, domain string) ([]doh.MX, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, domain)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Err != nil {
		return nil, d.Err
	}
	return slices.Clone(d.mx[domain]), nil
}
