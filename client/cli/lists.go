// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// maxPages bounds how many pages one list follows, so an answer whose cursor never ends cannot
// keep the command running.
const maxPages = 10_000

// counted is an answer's count at its start ("20 contacts."), and what it says of pages after.
var counted = regexp.MustCompile(`^(\d+) `)

// listFields are the answers' lists, in the order one is taken when an answer holds several (a
// server search's messages beside the accounts it timed out on).
var listFields = []string{"messages", "contacts", "events", "folders", "calendars", "books", "accounts", "entries", "items",
	"conflicts", "results"}

// listField is the answer's own list: the first of listFields it holds, else its only list; ""
// when it holds none, or several unknown ones.
func listField(whole map[string]json.RawMessage) string {
	isList := func(v json.RawMessage) bool {
		var list []json.RawMessage
		return json.Unmarshal(v, &list) == nil
	}
	for _, k := range listFields {
		if v, ok := whole[k]; ok && isList(v) {
			return k
		}
	}
	field := ""
	for k, v := range whole {
		if isList(v) {
			if field != "" {
				return ""
			}
			field = k
		}
	}
	return field
}

// newer is whether a row is dated since (a zero since: every row): a row without a date is.
func newer(row json.RawMessage, since time.Time) bool {
	var r struct {
		Date time.Time `json:"date"`
	}
	return since.IsZero() || json.Unmarshal(row, &r) != nil || r.Date.IsZero() || !r.Date.Before(since)
}

// wholeListSince is the answer with every page after it, as a command line prints a list: each
// page's list joined to the first's, the count the whole one's, nothing said of pages left; limit
// (the person's --limit, 0 for none) stops it once that many rows are in, cut to them. Rows are
// newest first, dated since or later (a zero since: every row): no page is asked for once a row
// is older.
func wholeListSince(ctx context.Context, conn Conn, req protocol.CommandRequest, end protocol.Event, limit int, since time.Time) (protocol.Event, error) {
	end.Answer = strings.TrimSpace(strings.Replace(end.Answer, "More remain.", "", 1))
	var whole map[string]json.RawMessage
	field := ""
	if end.Type == protocol.TypeResult && json.Unmarshal(end.Payload, &whole) == nil {
		field = listField(whole)
	}
	if field == "" {
		end.Next = ""
		return end, nil
	}
	var all []json.RawMessage
	_ = json.Unmarshal(whole[field], &all)
	page := end
	older := func() bool { return len(all) > 0 && !newer(all[len(all)-1], since) }
	for n := 1; page.Next != "" && (limit == 0 || len(all) < limit) && !older() && n < maxPages; n++ {
		req.Cursor = page.Next
		var err error
		if page, err = conn.Run(ctx, req, nil); err != nil {
			return protocol.Event{}, err
		}
		if page.Type != protocol.TypeResult {
			return page, nil
		}
		var more map[string]json.RawMessage
		var list []json.RawMessage
		if json.Unmarshal(page.Payload, &more) != nil || json.Unmarshal(more[field], &list) != nil {
			break
		}
		all = append(all, list...)
	}
	all = slices.DeleteFunc(all, func(row json.RawMessage) bool { return !newer(row, since) })
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	joined, err := json.Marshal(all)
	if err != nil {
		return protocol.Event{}, err
	}
	whole[field] = joined
	if end.Payload, err = json.Marshal(whole); err != nil {
		return protocol.Event{}, err
	}
	end.Answer, end.Next = recount(end.Answer, len(all)), ""
	return end, nil
}

// recount is an answer that starts with a page's count ("20 contacts.", "1 message.") counting n
// instead, its noun plural or not by n.
func recount(answer string, n int) string {
	m := counted.FindStringSubmatch(answer)
	if m == nil {
		return answer
	}
	rest := answer[len(m[0]):]
	noun, tail, _ := strings.Cut(rest, ".")
	noun = strings.TrimSpace(noun)
	if m[1] == "1" && n != 1 && !strings.Contains(noun, " ") {
		if strings.HasSuffix(noun, "y") {
			noun = strings.TrimSuffix(noun, "y") + "ies"
		} else {
			noun += "s"
		}
	}
	return strings.TrimSpace(strconv.Itoa(n) + " " + noun + "." + tail)
}
