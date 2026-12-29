// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package doh looks up SRV and MX records over DNS over HTTPS, the JSON API. Only the name asked
// about and the record type are sent: no cookie, nothing cached, a generic agent and no language.
// Any failure is an empty answer; only a context that ended is an error.
package doh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/model"
)

// SRV is a service record (RFC 2782): the target as given (with its final dot), its port and
// priority (lower first).
type SRV struct {
	Target   string
	Port     uint16
	Priority uint16
}

// MX is a mail exchanger (RFC 5321): its host, lower-case without the final dot, and its
// preference (lower first).
type MX struct {
	Host       string
	Preference uint16
}

// CNAMEResolver looks up a host's canonical name. It is apart from Resolver, whose lookups fail as
// empty answers: here a lookup that failed is an error, so "no CNAME" can be told from "could not
// find out".
type CNAMEResolver interface {
	// CNAME is the name host is an alias of, lower-case without the final dot; found is false for a
	// host with none (or that does not exist). An error is a lookup that failed.
	CNAME(ctx context.Context, host string) (name string, found bool, err error)
}

// Resolver looks up records. An empty answer is none, or a lookup that failed.
type Resolver interface {
	// SRV is the service records under name.
	SRV(ctx context.Context, name string) ([]SRV, error)
	// MX is the domain's mail exchangers; empty for none, a null MX (RFC 7505) or any failure.
	MX(ctx context.Context, domain string) ([]MX, error)
}

const (
	cloudflare = "https://cloudflare-dns.com/dns-query"
	// maxBytes is the largest answer read; a longer one is no answer.
	maxBytes = 64 << 10
	// maxRecords is how many of an answer's records are looked at.
	maxRecords = 32
	// maxData is how much of one record's data is read.
	maxData = 512
	timeout = 10 * time.Second
)

// Cloudflare is Cloudflare's DNS over HTTPS. client is the HTTP client to ask with (nil for a
// fresh one); its cookie jar is never used and no redirect is followed.
func Cloudflare(client *http.Client) Resolver { return newResolver(client, cloudflare) }

type resolver struct {
	client   *http.Client
	endpoint string
	// limits are the bounds on an answer; tests narrow them to cross one with little data.
	limits limits
}

// limits are an answer's bounds: its size and how many of its records are looked at.
type limits struct{ bytes, records int }

var usual = limits{bytes: maxBytes, records: maxRecords}

func newResolver(client *http.Client, endpoint string) *resolver {
	c := httpx.NoRedirects(client)
	c.Jar = nil
	if c.Timeout == 0 {
		c.Timeout = timeout
	}
	return &resolver{client: c, endpoint: endpoint, limits: usual}
}

func (r *resolver) SRV(ctx context.Context, name string) ([]SRV, error) {
	body, err := r.answer(ctx, name, "SRV")
	return parseSRVWithin(body, r.limits), err
}

func (r *resolver) MX(ctx context.Context, domain string) ([]MX, error) {
	body, err := r.answer(ctx, domain, "MX")
	return parseMXWithin(body, r.limits), err
}

// answer is the JSON answer for name and type; nil on any failure, with an error only when ctx
// ended.
func (r *resolver) answer(ctx context.Context, name, kind string) ([]byte, error) {
	body, _, err := r.fetch(ctx, name, kind)
	return body, err
}

var errLookup = errors.New("doh: the lookup failed")

// CNAME is host's canonical name (RFC 1035, type 5). NXDOMAIN, or an answer without a CNAME, is
// none; a request that failed, an answer too long or not JSON, or a DNS error other than NXDOMAIN
// is an error.
func (r *resolver) CNAME(ctx context.Context, host string) (string, bool, error) {
	body, failed, err := r.fetch(ctx, host, "CNAME")
	if err != nil {
		return "", false, err
	}
	if failed || len(body) == 0 || len(body) > r.limits.bytes {
		return "", false, errLookup
	}
	var answer reply
	if json.Unmarshal(body, &answer) != nil || answer.Status == nil {
		return "", false, errLookup
	}
	switch *answer.Status {
	case 3:
		return "", false, nil
	case 0:
	default:
		return "", false, errLookup
	}
	for _, f := range records(body, 5, r.limits) {
		if len(f) != 1 {
			continue
		}
		if name := strings.ToLower(strings.TrimSuffix(f[0], ".")); name != "" {
			return name, true, nil
		}
	}
	return "", false, nil
}

// fetch is the JSON answer for name and type. failed: the answer could not be had (a request that
// did not complete, a status other than 200, too long, a name not a host); the error is only a
// context that ended.
func (r *resolver) fetch(ctx context.Context, name, kind string) (body []byte, failed bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if !IsHostName(name, true) {
		return nil, true, nil
	}
	u, err := url.Parse(r.endpoint)
	if err != nil {
		return nil, true, nil
	}
	u.RawQuery = url.Values{"name": {name}, "type": {kind}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, true, nil
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header.Set("User-Agent", "Outwright")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, true, ctx.Err()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, true, nil
	}
	body, err = httpx.ReadCapped(resp, int64(r.limits.bytes))
	if err != nil {
		return nil, true, ctx.Err()
	}
	return body, false, nil
}

// reply is the JSON answer, the parts read.
type reply struct {
	Status *int `json:"Status"`
	Answer []struct {
		Type *int    `json:"type"`
		Data *string `json:"data"`
	} `json:"Answer"`
}

// records is the data of the answer's records of type kind, bounded, split at spaces.
func records(answer []byte, kind int, lim limits) [][]string {
	if len(answer) == 0 || len(answer) > lim.bytes {
		return nil
	}
	var r reply
	if json.Unmarshal(answer, &r) != nil || r.Status == nil || *r.Status != 0 {
		return nil
	}
	var out [][]string
	for i, a := range r.Answer {
		if i == lim.records {
			break
		}
		if a.Type == nil || *a.Type != kind || a.Data == nil {
			continue
		}
		data := *a.Data
		if len(data) > maxData {
			data = data[:maxData]
		}
		var fields []string
		for f := range strings.SplitSeq(data, " ") {
			if f != "" {
				fields = append(fields, f)
			}
		}
		out = append(out, fields)
	}
	return out
}

// parseSRV is an answer's SRV records: `priority weight port target`.
func parseSRV(answer []byte) []SRV { return parseSRVWithin(answer, usual) }

// parseSRVWithin is parseSRV within lim.
func parseSRVWithin(answer []byte, lim limits) []SRV {
	var out []SRV
	for _, f := range records(answer, 33, lim) {
		if len(f) != 4 {
			continue
		}
		priority, err1 := strconv.ParseUint(f[0], 10, 16)
		_, err2 := strconv.ParseUint(f[1], 10, 16)
		port, err3 := strconv.ParseUint(f[2], 10, 16)
		if errors.Join(err1, err2, err3) != nil {
			continue
		}
		out = append(out, SRV{Target: f[3], Port: uint16(port), Priority: uint16(priority)})
	}
	return out
}

// parseMX is an answer's mail exchangers: `preference exchange`; a null MX's "." is none.
func parseMX(answer []byte) []MX { return parseMXWithin(answer, usual) }

// parseMXWithin is parseMX within lim.
func parseMXWithin(answer []byte, lim limits) []MX {
	var out []MX
	for _, f := range records(answer, 15, lim) {
		if len(f) != 2 {
			continue
		}
		preference, err := strconv.ParseUint(f[0], 10, 16)
		if err != nil {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(f[1], "."))
		if host != "" {
			out = append(out, MX{Host: host, Preference: uint16(preference)})
		}
	}
	return out
}

// IsHostName is whether name is a host name (model.IsHostName).
func IsHostName(name string, allowUnderscore bool) bool {
	return model.IsHostName(name, allowUnderscore)
}
