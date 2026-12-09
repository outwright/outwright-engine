// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// A search's structured params, which mail.search and mail.files take beside query: what an app
// asks without writing the search language. Each narrows the search as its key would, and one
// given overrides what the query says of the same (unread beside is:read).

// maxSearchPeople is the most addresses a search's people names.
const maxSearchPeople = 16

// The directions a search's people are asked in; neither is mail from or to them.
var directionChoices = []string{"from", "to"}

// searchParams are the structured params; the command line has the query for them.
func searchParams() []protocol.Param {
	return []protocol.Param{
		{Name: "text", Kind: protocol.KindString, CLIHidden: true,
			Help: "Words searched in the subject, the people and the text, never read as keys"},
		{Name: "people", Kind: protocol.KindString, Repeat: true, CLIHidden: true,
			Help: "Mail of any of these addresses, comma-separated: from them, to them, or either (direction)"},
		{Name: "direction", Kind: protocol.KindString, Choices: directionChoices, CLIHidden: true,
			Help: "Only mail from the people, or only to them; either when left out"},
		{Name: "unread", Kind: protocol.KindBool, CLIHidden: true, Help: "Only unread mail, or only read mail"},
		{Name: "flagged", Kind: protocol.KindBool, CLIHidden: true, Help: "Only flagged mail, or only mail not flagged"},
		{Name: "attachment", Kind: protocol.KindBool, CLIHidden: true, Help: "Only mail with files, or only mail without"},
		{Name: "before", Kind: protocol.KindDate, CLIHidden: true, Help: "Only mail from before this day, such as 2026-12-01"},
	}
}

// searchAsk is the structured params as given, carried in a search's cursor so a page asked with
// the cursor alone goes on with them.
type searchAsk struct {
	Text       string   `json:"t,omitempty"`
	People     []string `json:"p,omitempty"`
	Direction  string   `json:"w,omitempty"`
	Unread     string   `json:"u,omitempty"`
	Flagged    string   `json:"f,omitempty"`
	Attachment string   `json:"a,omitempty"`
	Before     string   `json:"b,omitempty"`
}

// askOf is the structured params of a request.
func askOf(params map[string]string) searchAsk {
	a := searchAsk{Text: params["text"], Direction: params["direction"], Unread: params["unread"],
		Flagged: params["flagged"], Attachment: params["attachment"], Before: params["before"]}
	for part := range strings.SplitSeq(params["people"], ",") {
		if part = strings.TrimSpace(part); part != "" {
			a.People = append(a.People, part)
		}
	}
	return a
}

// given is whether any structured param is.
func (a searchAsk) given() bool {
	return a.Text != "" || len(a.People) > 0 || a.Direction != "" || a.Unread != "" || a.Flagged != "" ||
		a.Attachment != "" || a.Before != ""
}

// same is whether b asks what a does.
func (a searchAsk) same(b searchAsk) bool {
	return slices.Equal(a.People, b.People) && a.Text == b.Text && a.Direction == b.Direction && a.Unread == b.Unread &&
		a.Flagged == b.Flagged && a.Attachment == b.Attachment && a.Before == b.Before
}

// query is the search query and a ask together: the query read, then each param given set on it.
// A cursor's ask is checked again here, as it came back from a client.
func (a searchAsk) query(text string) (mailservice.Query, error) {
	q, err := mailservice.ParseQuery(text)
	if err != nil {
		return mailservice.Query{}, commands.Fail(protocol.CodeResolveFailed, "the search can't be read: %v", err)
	}
	if words := strings.TrimSpace(a.Text); words != "" {
		if len(words) > maxQueryText {
			return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "the words are too long", Param: "text"}
		}
		q.Text = strings.TrimSpace(q.Text + " " + words)
	}
	if len(a.People) > maxSearchPeople {
		return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "a search names at most 16 addresses", Param: "people"}
	}
	for _, p := range a.People {
		if !strings.Contains(p, "@") || len(p) > maxQueryText {
			return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed,
				Msg: "people are named by their addresses, such as bo@example.org", Param: "people"}
		}
	}
	q.People = a.People
	switch a.Direction {
	case "":
		q.Direction = mailservice.DirectionAny
	case "from":
		q.Direction = mailservice.DirectionFrom
	case "to":
		q.Direction = mailservice.DirectionTo
	default:
		return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "not from or to", Param: "direction"}
	}
	for _, b := range []struct {
		value, name string
		to          **bool
	}{{a.Unread, "unread", &q.Unread}, {a.Flagged, "flagged", &q.Flagged}, {a.Attachment, "attachment", &q.HasAttachment}} {
		switch b.value {
		case "":
		case protocol.BoolYes, protocol.BoolNo:
			on := b.value == protocol.BoolYes
			*b.to = &on
		default:
			return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "not yes or no", Param: b.name}
		}
	}
	if a.Before != "" {
		day, err := searchDay(a.Before)
		if err != nil {
			return mailservice.Query{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "not a day such as 2026-12-01", Param: "before"}
		}
		q.Before = &day
	}
	return q, nil
}

// maxQueryText is the most bytes of a structured param's text, as of a whole search.
const maxQueryText = 4_096

// searchDay is a before param: a day in the local zone, as before: takes it, or a time.
func searchDay(text string) (time.Time, error) {
	if day, err := time.ParseInLocation(time.DateOnly, text, time.Local); err == nil {
		return day, nil
	}
	return time.Parse(time.RFC3339, text)
}
