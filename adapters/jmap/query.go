// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Query is an Email/query (RFC 8621 §4.4), newest first, from Position, at most Limit ids: every
// condition given must hold.
type Query struct {
	// InMailboxes: in any of them; OtherThan: in a mailbox besides these.
	InMailboxes, OtherThan []string
	// After and Before: received at or after, before.
	After, Before time.Time
	// Text and Subject: each found in the email's text (its addresses, subject and body) or its
	// subject.
	Text, Subject []string
	// People: any of them in the fields PeopleIn names ("from", "to", "cc"; all three for none).
	People, PeopleIn []string
	// Seen and Flagged: with or without $seen or $flagged.
	Seen, Flagged *bool
	// Keyword: with this keyword; none when "".
	Keyword string
	// Header: a header field (its name) whose value holds the text (RFC 8621 §4.4.1); none when
	// HeaderName is "".
	HeaderName, HeaderValue string
	Position, Limit         int
}

// filter is the query's FilterOperator: AND of its conditions, OR where any of several will do.
func (q Query) filter() map[string]any {
	var all []any
	anyOf := func(key string, values []string) {
		var or []any
		for _, v := range values {
			or = append(or, map[string]any{key: v})
		}
		switch len(or) {
		case 0:
		case 1:
			all = append(all, or[0])
		default:
			all = append(all, map[string]any{"operator": "OR", "conditions": or})
		}
	}
	anyOf("inMailbox", q.InMailboxes)
	if len(q.OtherThan) > 0 {
		all = append(all, map[string]any{"inMailboxOtherThan": q.OtherThan})
	}
	if !q.After.IsZero() {
		all = append(all, map[string]any{"after": q.After.UTC().Format(time.RFC3339)})
	}
	if !q.Before.IsZero() {
		all = append(all, map[string]any{"before": q.Before.UTC().Format(time.RFC3339)})
	}
	for _, w := range q.Text {
		all = append(all, map[string]any{"text": w})
	}
	for _, w := range q.Subject {
		all = append(all, map[string]any{"subject": w})
	}
	if len(q.People) > 0 {
		fields := q.PeopleIn
		if len(fields) == 0 {
			fields = []string{"from", "to", "cc"}
		}
		var or []any
		for _, p := range q.People {
			for _, f := range fields {
				or = append(or, map[string]any{f: p})
			}
		}
		all = append(all, map[string]any{"operator": "OR", "conditions": or})
	}
	keyword := func(on *bool, name string) {
		switch {
		case on == nil:
		case *on:
			all = append(all, map[string]any{"hasKeyword": name})
		default:
			all = append(all, map[string]any{"notKeyword": name})
		}
	}
	keyword(q.Seen, "$seen")
	keyword(q.Flagged, "$flagged")
	if q.Keyword != "" {
		on := true
		keyword(&on, q.Keyword)
	}
	if q.HeaderName != "" {
		all = append(all, map[string]any{"header": []string{q.HeaderName, q.HeaderValue}})
	}
	if len(all) == 0 {
		return nil
	}
	return map[string]any{"operator": "AND", "conditions": all}
}

func (q Query) fields() map[string]any {
	f := map[string]any{"sort": []any{map[string]any{"property": "receivedAt", "isAscending": false}},
		"position": max(q.Position, 0), "limit": min(max(q.Limit, 1), maxListed)}
	if filter := q.filter(); filter != nil {
		f["filter"] = filter
	}
	return f
}

// QueryWindow is the ids of what the query finds, newest first, at most most: page after page,
// since a server may answer fewer than asked (its own limit, RFC 8620 §5.5); with the Email state
// taken before the first page (an Email/get of no ids in the same request: changes since it cover
// whatever the pages missed), and whether more was left than came. Each page follows on from the
// last id had (anchor, anchorOffset 1), so an Email that goes or comes between pages moves no
// other out of the window; an anchor gone meanwhile (anchorNotFound) is taken from the ids before
// it, and past anchorTries of them the page is asked by position. At most maxWindowRequests are
// made; what they did not give counts as more left.
func (c *Client) QueryWindow(ctx context.Context, q Query, most int) ([]string, string, bool, error) {
	most = max(most, 1)
	asked := min(most, maxListed)
	first := q.fields()
	first["limit"], first["position"], first["calculateTotal"] = asked, 0, true
	responses, err := c.call(ctx, []invocation{
		{name: "Email/get", id: "0", args: c.args(map[string]any{"ids": []string{}, "properties": []string{"id"}})},
		{name: "Email/query", id: "1", args: c.args(first)},
	})
	if err != nil {
		return nil, "", false, err
	}
	raw, err := result(responses, "0", "Email/get")
	if err != nil {
		return nil, "", false, err
	}
	_, _, state, err := readEmails(raw)
	if err != nil {
		return nil, "", false, err
	}
	raw, err = result(responses, "1", "Email/query")
	if err != nil {
		return nil, "", false, err
	}
	page, err := readQuery(raw)
	if err != nil {
		return nil, "", false, err
	}
	var ids []string
	seen := map[string]bool{}
	for requests := 1; ; requests++ {
		gotten := len(ids)
		for _, id := range page.ids {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(ids) >= most {
			return ids[:most], state, len(ids) > most || page.more(asked), nil
		}
		if !page.more(asked) {
			return ids, state, false, nil
		}
		if len(ids) == gotten || requests >= maxWindowRequests {
			// A page that brought nothing new, or the requests spent: the rest is left.
			return ids, state, true, nil
		}
		asked = min(most-len(ids), maxListed)
		if page, err = c.queryAfter(ctx, q, ids, asked); err != nil {
			return nil, "", false, err
		}
	}
}

// anchorTries is how many of the ids had a page may follow on from when the last is gone.
const anchorTries = 4

// queryAfter is the page of the query after the ids had, at most asked: following on from the
// last of them still found (anchor), else by position.
func (c *Client) queryAfter(ctx context.Context, q Query, had []string, asked int) (queryPage, error) {
	for i := len(had) - 1; i >= 0 && i >= len(had)-anchorTries; i-- {
		next := q.fields()
		delete(next, "position")
		next["anchor"], next["anchorOffset"], next["limit"], next["calculateTotal"] = had[i], 1, asked, true
		page, err := c.queryPage(ctx, next)
		var me *MethodError
		if errors.As(err, &me) && me.Type == "anchorNotFound" {
			continue
		}
		return page, err
	}
	next := q.fields()
	next["limit"], next["position"], next["calculateTotal"] = asked, len(had), true
	return c.queryPage(ctx, next)
}

// queryPage is one Email/query of fields.
func (c *Client) queryPage(ctx context.Context, fields map[string]any) (queryPage, error) {
	responses, err := c.call(ctx, []invocation{{name: "Email/query", id: "0", args: c.args(fields)}})
	if err != nil {
		return queryPage{}, err
	}
	raw, err := result(responses, "0", "Email/query")
	if err != nil {
		return queryPage{}, err
	}
	return readQuery(raw)
}

// QueryEmails is Email/query and Email/get of what it found, by back-reference, in one request;
// and whether the query found more than came (the server's limit, or the one asked).
func (c *Client) QueryEmails(ctx context.Context, q Query, o GetOptions) ([]Email, bool, error) {
	get := o.fields(nil)
	delete(get, "ids")
	get["#ids"] = map[string]any{"resultOf": "0", "name": "Email/query", "path": "/ids"}
	query := q.fields()
	query["calculateTotal"] = true
	// The Email/get takes every id the query finds: no more than the server takes in one get, nor
	// than a request's budget brings.
	if asked, ok := query["limit"].(int); ok {
		per := min(c.session.Limits.MaxObjectsInGet, maxGetBatch, requestBudget/max(o.expectedBytes(), 1))
		query["limit"] = max(1, min(asked, per))
	}
	responses, err := c.call(ctx, []invocation{
		{name: "Email/query", id: "0", args: c.args(query)},
		{name: "Email/get", id: "1", args: c.args(get)},
	})
	if err != nil {
		return nil, false, err
	}
	raw, err := result(responses, "0", "Email/query")
	if err != nil {
		return nil, false, err
	}
	page, err := readQuery(raw)
	if err != nil {
		return nil, false, err
	}
	raw, err = result(responses, "1", "Email/get")
	if err != nil {
		return nil, false, err
	}
	list, _, _, err := readEmails(raw)
	asked, _ := query["limit"].(int)
	return list, page.more(asked), err
}

// queryPage is an Email/query answer: its ids, its position, the server's limit when it cut the
// one asked (0 when it did not say), and the total when given (-1 when not).
type queryPage struct {
	ids                    []string
	position, limit, total int
}

// more is whether the query found more past the page's ids, the page asked for asked: by the total
// when given (past the page's position and ids), else by the page being as long as the limit that
// cut it.
func (p queryPage) more(asked int) bool {
	switch {
	case len(p.ids) == 0:
		return false
	case p.total >= 0:
		return p.position+len(p.ids) < p.total
	case p.limit > 0:
		return len(p.ids) >= p.limit
	}
	return len(p.ids) >= asked
}

func readQuery(raw json.RawMessage) (queryPage, error) {
	var r struct {
		IDs      []string `json:"ids"`
		Position int      `json:"position"`
		Limit    *int     `json:"limit"`
		Total    *int     `json:"total"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return queryPage{}, ErrMalformed
	}
	p := queryPage{ids: []string{}, position: max(r.Position, 0), total: -1}
	if r.Limit != nil && *r.Limit > 0 {
		p.limit = *r.Limit
	}
	if r.Total != nil && *r.Total >= 0 {
		p.total = *r.Total
	}
	for _, id := range r.IDs {
		if validID(id) && len(p.ids) < maxListed {
			p.ids = append(p.ids, id)
		}
	}
	return p, nil
}
