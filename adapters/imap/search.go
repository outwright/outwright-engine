// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// Search is what a SEARCH asks for: each criterion given ("", nil or empty is not given) must
// hold.
type Search struct {
	To, Cc string
	// From, Subject and Text are each a string the From header, the subject or the whole
	// message contains.
	From, Subject, Text []string
	// Since and Before are days the mail was sent on or after, and before (its Date header).
	Since, Before *time.Time
	// Seen and Flagged, when given, keep only mail that is or is not so.
	Seen, Flagged *bool
}

// Search is the UIDs in the selected folder matching every criterion given (header and text
// contain, sent since or before a day, seen or flagged or not); none given asks nothing and
// finds nothing.
func (c *Client) Search(ctx context.Context, s Search) ([]uint32, error) {
	var uids []uint32
	err := c.perform(ctx, func() (err error) {
		var keys []argument
		ascii := true
		given := []struct{ key, value string }{{"TO", s.To}, {"CC", s.Cc}}
		for _, v := range s.From {
			given = append(given, struct{ key, value string }{"FROM", v})
		}
		for _, v := range s.Subject {
			given = append(given, struct{ key, value string }{"SUBJECT", v})
		}
		for _, v := range s.Text {
			given = append(given, struct{ key, value string }{"TEXT", v})
		}
		for _, g := range given {
			clean := lineconn.Clean(g.value)
			if clean == "" {
				continue
			}
			keys = append(keys, word(g.key), str(clean))
			ascii = ascii && isASCII(clean)
		}
		if s.Since != nil {
			keys = append(keys, word("SENTSINCE"), word(searchDate(*s.Since)))
		}
		if s.Before != nil {
			keys = append(keys, word("SENTBEFORE"), word(searchDate(*s.Before)))
		}
		for _, f := range []struct {
			on      *bool
			is, not string
		}{{s.Seen, "SEEN", "UNSEEN"}, {s.Flagged, "FLAGGED", "UNFLAGGED"}} {
			switch {
			case f.on == nil:
			case *f.on:
				keys = append(keys, word(f.is))
			default:
				keys = append(keys, word(f.not))
			}
		}
		if len(keys) == 0 {
			return nil
		}
		if !ascii {
			keys = append([]argument{word("CHARSET UTF-8")}, keys...)
		}
		uids, err = c.search(keys...)
		return err
	})
	return uids, err
}
