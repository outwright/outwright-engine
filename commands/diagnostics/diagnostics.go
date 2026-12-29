// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/diagnostics"
)

// Source is the journal the commands read: *diagnostics.Journal.
type Source interface {
	// Entries is the entries kept, newest first: those before the entry before (0: from the
	// newest), at most limit.
	Entries(ctx context.Context, before int64, limit int) ([]diagnostics.Entry, error)
	// Export is the anonymised report.
	Export(ctx context.Context) ([]byte, error)
}

const (
	group        = "Diagnostics"
	defaultLimit = 100
	maxLimit     = 1_000
	cursorPrefix = "v1."
)

// Entry is one entry of diagnostics.journal: when, whose, what (mail, calendar, contacts or send),
// its failure's code ("" when it worked) and class (model.FailureClass), and whether that failure is
// worth another try (its class passing; kept for clients that read no class).
type Entry struct {
	Time      string `json:"time"`
	Account   string `json:"account"`
	Area      string `json:"area"`
	Code      string `json:"code"`
	Class     string `json:"class,omitempty"`
	Retryable bool   `json:"retryable"`
}

// JournalAnswer is diagnostics.journal's answer, newest first.
type JournalAnswer struct {
	Entries []Entry `json:"entries"`
}

// ExportAnswer is diagnostics.export's answer: the report as base64.
type ExportAnswer struct {
	Archive string `json:"archive"`
}

// Limits are the page sizes of diagnostics.journal: a page without a limit shows Default entries and
// no page shows more than Max. Zero is the default of each (100 and 1,000).
type Limits struct{ Default, Max int }

// Commands is diagnostics.journal and diagnostics.export on the journal (nil: they fail).
func Commands(src Source) []commands.Spec { return CommandsWith(src, Limits{}) }

// CommandsWith is Commands with page sizes of its own.
func CommandsWith(src Source, limits Limits) []commands.Spec {
	if limits.Default <= 0 {
		limits.Default = defaultLimit
	}
	if limits.Max <= 0 {
		limits.Max = maxLimit
	}
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "diagnostics.journal", Title: "Read the diagnostics journal", Group: group,
				Summary: "Show the log of your accounts' recent syncs and sends, newest first, and what went wrong.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(limits.Default),
					Help: "How many entries a page shows, up to " + strconv.Itoa(limits.Max)}},
				Trusted: []string{"time", "account", "area", "code", "class", "retryable"},
			},
			Run: func(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				return journal(ctx, src, req, limits.Max)
			},
		},
		{
			Command: protocol.Command{
				Name: "diagnostics.export", CLIPath: "diagnostics export", CLICommon: true, Title: "Export diagnostics", Group: group,
				Summary: "Save a diagnostics report to send with a question to support. " +
					"It holds what failed and when, with accounts by number: no address, server or message.",
				Class: protocol.ClassRead, Read: true,
				Trusted: []string{"archive"},
				CLIFile: &protocol.CLIFile{Field: "archive", Name: "outwright-diagnostics.txt"},
			},
			Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
				if src == nil {
					return commands.Result{}, errNoJournal
				}
				data, err := src.Export(ctx)
				if err != nil {
					return commands.Result{}, err
				}
				return commands.Result{Payload: ExportAnswer{Archive: base64.StdEncoding.EncodeToString(data)},
					Answer: "Made the diagnostics report."}, nil
			},
		},
	}
}

// errNoJournal is a daemon composed without a journal: the command's <name>_failed.
var errNoJournal = errors.New("this version of Outwright keeps no diagnostics log")

// journalCursor is where the next page starts: before the entry Before, Limit at a time.
type journalCursor struct {
	Before int64 `json:"b"`
	Limit  int   `json:"n"`
}

func (c journalCursor) String() string { return commands.EncodeCursor(cursorPrefix, c) }

func readCursor(s string) (journalCursor, error) {
	var c journalCursor
	if !commands.DecodeCursor(cursorPrefix, s, &c) || c.Before <= 0 {
		return journalCursor{}, commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this log gave; ask for it again")
	}
	return c, nil
}

func journal(ctx context.Context, src Source, req commands.Request, most int) (commands.Result, error) {
	if src == nil {
		return commands.Result{}, errNoJournal
	}
	var cur journalCursor
	if req.Cursor != "" {
		var err error
		if cur, err = readCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
	} else {
		cur.Limit, _ = strconv.Atoi(req.Params["limit"])
	}
	cur.Limit = max(1, min(cur.Limit, most))
	// One more than the page, to tell whether more remain.
	list, err := src.Entries(ctx, cur.Before, cur.Limit+1)
	if err != nil {
		return commands.Result{}, err
	}
	res := commands.Result{}
	if len(list) > cur.Limit {
		list = list[:cur.Limit]
		cur.Before = list[len(list)-1].ID
		res.Next = cur.String()
	}
	answer := JournalAnswer{Entries: make([]Entry, 0, len(list))}
	for _, e := range list {
		answer.Entries = append(answer.Entries, Entry{Time: e.Time.UTC().Format(time.RFC3339), Account: string(e.Account),
			Area: e.Area, Code: e.Code, Class: string(e.Class), Retryable: e.Class.Retryable()})
	}
	res.Payload = answer
	res.Answer = strconv.Itoa(len(answer.Entries)) + " entries."
	if len(answer.Entries) == 1 {
		res.Answer = "1 entry."
	}
	if res.Next != "" {
		res.Answer += " More remain."
	}
	return res, nil
}
