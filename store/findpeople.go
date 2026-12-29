// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"slices"
	"strings"
)

// The roles a search's People are asked in (MailSearch.PeopleRoles), as person_message keeps them.
const (
	PersonSender    = 1
	PersonRecipient = 2
)

// peopleKeys are q's People that are whole addresses, lowercased, each once, at most
// maxSearchTerms.
func (q MailSearch) peopleKeys() []string {
	var keys []string
	for _, v := range q.People {
		v = strings.ToLower(truncate(strings.TrimSpace(v), maxQueryText))
		if wholeAddress(v) && !slices.Contains(keys, v) {
			keys = append(keys, v)
		}
		if len(keys) == maxSearchTerms {
			break
		}
	}
	return keys
}

// peopleRoles are the roles q's People are asked in: both when none is named.
func (q MailSearch) peopleRoles() int {
	if roles := q.PeopleRoles & (PersonSender | PersonRecipient); roles != 0 {
		return roles
	}
	return PersonSender | PersonRecipient
}

// peopleCondition is the condition on message m that it is the mail of one of keys in roles, read
// from the message itself.
func peopleCondition(keys []string, roles int) (string, []any) {
	var parts []string
	var args []any
	in := "(" + placeholders(len(keys)) + ")"
	if roles&PersonSender != 0 {
		parts, args = append(parts, "m.from_key IN "+in), append(args, anys(keys)...)
	}
	if roles&PersonRecipient != 0 {
		for _, list := range []string{"to_json", "cc_json"} {
			parts = append(parts, `EXISTS (SELECT 1 FROM json_each(m.`+list+`) j WHERE lower(json_extract(j.value, '$.email')) IN `+in+`)`)
			args = append(args, anys(keys)...)
		}
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// peopleSource is People as a source, once the people are filled: their mail read through
// person_message by its role, each message checked by its own addresses.
func (s *Store) peopleSource(ctx context.Context, keys []string, roles int) mailSource {
	src := mailSource{rare: true, loose: true, share: 1, path: pathCheck}
	src.matches = func(n int) ([]int64, error) {
		return idColumn(ctx, s.readDB(ctx), `SELECT DISTINCT message FROM person_message WHERE address IN (`+placeholders(len(keys))+`)
			AND role & ? != 0 LIMIT ?`, append(anys(keys), roles, n)...)
	}
	src.check = func(ids []int64) ([]int64, error) {
		cond, args := peopleCondition(keys, roles)
		matched, err := idColumn(ctx, s.readDB(ctx), `SELECT m.id FROM message m WHERE m.id IN (`+placeholders(len(ids))+`) AND `+cond,
			append(int64s(ids), args...)...)
		if err != nil {
			return nil, err
		}
		in := make(map[int64]bool, len(matched))
		for _, id := range matched {
			in[id] = true
		}
		return slices.DeleteFunc(ids, func(id int64) bool { return !in[id] }), nil
	}
	return src
}
