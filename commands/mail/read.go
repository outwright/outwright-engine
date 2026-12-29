// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// Bounds on a search's page.
const (
	defaultLimit = 20
	maxLimit     = 100
)

// Deps is what the mail commands work with.
type Deps struct {
	Mail *mailservice.Coordinator
	// AttachmentLimit is the most bytes of an attachment an answer carries; 0 is
	// writing.MaxAttachmentBytes.
	AttachmentLimit int
	// Locale is the system's locale, which mail written follows; nil writes in English.
	Locale Locale
	// Platform is the system the engine runs on ("macOS"), for the default signature.
	Platform string
	// Transfers holds an attachment answered as a download, and the files mail.write takes as
	// uploads; nil gets one of the commands' own.
	Transfers *transfer.Transfers
	// Notices is where mail.new_notices claims new mail; nil answers none.
	Notices Notices
	// Push is told when a folder's alerts change; nil: this build has no push.
	Push AlertsTeller
	// Limits are the sizes of a page; zero is today's.
	Limits Limits
}

// Limits are the most messages a page shows: a search's page is SearchDefault when it asks for
// none and at most SearchMax (20 and 100), a list's ListDefault and at most ListMax (50 and 200).
type Limits struct{ SearchDefault, SearchMax, ListDefault, ListMax int }

// AlertsTeller is push, told in the background that an account's alerting folders changed.
type AlertsTeller interface {
	TellAlerts(account model.AccountID)
}

// Locale is the system's locale in BCP 47 (platform.Locale).
type Locale interface {
	Locale() string
}

func (d Deps) locale() string {
	if d.Locale == nil {
		return ""
	}
	return d.Locale.Locale()
}

func (d Deps) attachmentLimit() int {
	if d.AttachmentLimit > 0 {
		return d.AttachmentLimit
	}
	return writing.MaxAttachmentBytes
}

const group = "Mail"

// rowTrusted are the fields of a message, as a search or a read answers it, that are ours: its
// ids and date, and what the list shows of it (its focus, an invitation, protected, decrypted,
// why it was not sent). Its addresses, subject, text and attachments' names and types are the sender's.
var rowTrusted = []string{"id", "thread", "account", "folder", "folder_kind", "folder_name", "date", "focus", "invitation", "protected", "decrypted",
	"not_sent"}

// Read is the read commands: mail.folders, mail.search, mail.read, mail.attachment and mail.attached.
func Read(d Deps) []commands.Spec {
	d = d.withTransfers()
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "mail.folders", CLIPath: "mail folders", Title: "List folders", Group: group,
				Summary: "List your folders and how many unread messages each holds.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount, Positional: 1,
					Help: "Only this account's folders: its address or name, such as me@example.org"}},
				Trusted: folderTrusted,
			},
			Run: d.folders,
		},
		{
			Command: protocol.Command{
				Name: "mail.search", CLIPath: "mail search", CLICommon: true, Title: "Search mail", Group: group,
				Summary: "Search your mail, newest first. Words search the subject, the people and the text; " +
					"keys narrow it: from:bo, to:anna, subject:invoice, after:2026-11-01, before:2026-12-01, folder:inbox, " +
					"account:work, is:unread, is:flagged, has:attachment. Quote what holds a space: from:\"Bo Ek\".",
				Class: protocol.ClassRead, Read: true,
				Params: append([]protocol.Param{
					{Name: "query", Kind: protocol.KindQuery, Grammar: mailservice.QueryGrammar, Positional: 1,
						Help: "What to look for, such as from:bo invoice is:unread"},
					{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(d.limits().SearchDefault),
						Help: "How many messages a page shows, up to 100"},
					{Name: "server", Kind: protocol.KindBool, CLIName: "on-server",
						Help: "Search the mail servers too, for older mail not kept here yet"},
				}, searchParams()...),
				// The ids a search on the servers brought in, and the accounts that timed out, are ours too.
				Trusted: append(slices.Clone(listRowTrusted), "brought_in", "timed_out"),
			},
			Run: d.search,
		},
		{
			Command: protocol.Command{
				Name: "mail.read", CLIPath: "mail read", CLICommon: true, Title: "Read a message", Group: group,
				Summary: "Read a message: who it is from and to, its text and its attachments. It is marked read.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "id", Kind: protocol.KindID, Positional: 1, Help: "The message, as a list of mail shows it, such as m123"},
					// The command line reads a conversation with mail thread.
					{Name: "thread", Kind: protocol.KindID, CLIHidden: true, Help: "Read every message of this conversation instead, such as t123"},
					{Name: "body", Kind: protocol.KindString, Default: bodyWhole, Choices: []string{bodyWhole, bodyMarkdown, bodyMarkdownHTML},
						Help: "whole: the text and the HTML as they were sent; markdown: an HTML message as Markdown text; markdown+html: that Markdown text and the HTML too"},
				},
				// The protection's words are ours; the signer is named by the message.
				Trusted: append(slices.Clone(rowTrusted), "decryption", "signature", "allows_remote_content", "protection", "from_parts",
					"pictures_allowed", "phishing"),
			},
			Run: d.read,
		},
		{
			Command: protocol.Command{
				Name: "mail.attachment", CLIPath: "mail attachment", Title: "Get an attachment", Group: group,
				Summary: "Save an attachment of a message. Give the message and the attachment's number, as reading the message lists them.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, CLIName: "message",
						Help: "The message, such as m123"},
					{Name: "index", Kind: protocol.KindInt, Required: true, Positional: 2, CLIName: "number", CLIBase: 1,
						Help: "Which attachment, as reading the message numbers them"},
				},
				// The bytes are base64, decoded on purpose; the name and type are the sender's.
				Trusted: []string{"id", "data", "download"},
			},
			Run: d.attachment,
		},
		{
			Command: protocol.Command{
				Name: "mail.attached", CLIPath: "mail attached", Title: "Read an attached message", Group: group,
				Summary: "Read a message attached to another (a forwarded .eml) as a message. Give the message and the attachment's number; " +
					"the answer's id stands for the attached message, for its own attachments.",
				Class: protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, CLIName: "message",
						Help: "The message, such as m123, or an attached message as this answered it, such as m123.2"},
					{Name: "index", Kind: protocol.KindInt, Required: true, Positional: 2, CLIName: "number", CLIBase: 1,
						Help: "Which attachment, as reading the message numbers them"},
				},
				Trusted: slices.Clone(rowTrusted),
			},
			Run: d.attached,
		},
	}
}

// attached reads the message attached at index to the message id names (itself one attached, or
// not) as mail.read reads a message, under its own id.
func (d Deps) attached(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	id, path, err := attachedID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	index, _ := strconv.Atoi(req.Params["index"])
	path = append(path, index)
	row, err := d.Mail.Message(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if !row.HasBody {
		// The whole message comes from its server first, as for mail.attachment: said at once.
		sink.Progress("Fetching the message from its server.")
		if r, ok := sink.(commands.Reporter); ok {
			if m, ok := d.rowOnly(ctx, row, d.folderNames(ctx)); ok {
				r.Report("The message's row is held; its body is on its way.", ReadAnswer{Messages: []Message{m}})
			}
		}
	}
	started := time.Now()
	o, err := d.Mail.OpenAttached(ctx, id, path)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	log := []any{"account", string(row.Account), "body", "held"}
	if !row.HasBody {
		log = []any{"account", string(row.Account), "body", "fetched", "fetch_ms", time.Since(started).Milliseconds()}
	}
	m := message(o, id, d.folderNames(ctx))
	m.ID, m.Thread, m.Folder, m.FolderKind, m.FolderName = attachedWire(id, path), "", "", "", ""
	return commands.Result{Payload: ReadAnswer{Messages: []Message{m}}, Answer: "1 message.", Log: log}, nil
}

// attachedWire is the id of the message attached to id at path: the message's id and each number
// after a dot, such as m123.2.0.
func attachedWire(id model.MessageID, path []int) string {
	var b strings.Builder
	b.WriteString(id.Wire())
	for _, at := range path {
		b.WriteString("." + strconv.Itoa(at))
	}
	return b.String()
}

// attachedID is a message's id, or an attached message's (attachedWire): the message and the
// path to the attached one, none for the message itself.
func attachedID(text string) (model.MessageID, []int, error) {
	head, rest, nested := strings.Cut(text, ".")
	id, err := messageID(head)
	if err != nil || !nested {
		return id, nil, err
	}
	steps := strings.Split(rest, ".")
	if len(steps) >= mailservice.MaxAttachedDepth {
		return 0, nil, commands.Fail(protocol.CodeResolveFailed, "%q is not an attached message this answered", text)
	}
	path := make([]int, 0, len(steps))
	for _, s := range steps {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || strconv.Itoa(n) != s {
			return 0, nil, commands.Fail(protocol.CodeResolveFailed, "%q is not an attached message this answered", text)
		}
		path = append(path, n)
	}
	return id, path, nil
}

func (d Deps) folders(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	var accounts []model.AccountID
	if id := req.Params["account"]; id != "" {
		accounts = []model.AccountID{model.AccountID(id)}
	} else {
		list, err := d.Mail.Accounts(ctx)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		// One turned off on this device shows nowhere here.
		off, err := d.Mail.OffAccounts(ctx)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		for _, a := range list {
			if !off[a.ID] {
				accounts = append(accounts, a.ID)
			}
		}
	}
	answer := FoldersAnswer{Folders: []FolderRow{}}
	for _, id := range accounts {
		folders, err := d.Mail.Folders(ctx, id)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		// Every folder's sync in one read, not two a folder.
		syncs, err := d.Mail.FolderSyncs(ctx, id)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		for _, f := range folders {
			answer.Folders = append(answer.Folders, folderRow(f, folders, syncs))
		}
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Folders), "folder")}, nil
}

// searchCursor is where the next page of a search starts, with the search itself: a cursor is
// sent back alone.
type searchCursor struct {
	Query string     `json:"q"`
	Ask   *searchAsk `json:"a,omitempty"`
	Limit int        `json:"n"`
	Date  int64      `json:"d"`
	ID    int64      `json:"i"`
}

const cursorPrefix = "s1."

func (c searchCursor) String() string { return commands.EncodeCursor(cursorPrefix, c) }

func readSearchCursor(s string) (searchCursor, error) {
	var c searchCursor
	if !commands.DecodeCursor(cursorPrefix, s, &c) || c.ID <= 0 || c.Limit < 1 || c.Limit > maxLimit {
		return searchCursor{}, commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this search gave; search again")
	}
	return c, nil
}

// otherThan is whether a value given beside a cursor asks for another list than the cursor's: one
// given, not the default and not the cursor's own. A cursor sent back alone goes on.
func otherThan(given, held, byDefault string) bool {
	return given != "" && given != byDefault && given != held
}

func (d Deps) search(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	cur := searchCursor{Query: req.Params["query"]}
	if ask := askOf(req.Params); ask.given() {
		cur.Ask = &ask
	}
	cur.Limit, _ = strconv.Atoi(req.Params["limit"])
	from := mailservice.Page{}
	if req.Cursor != "" {
		given := cur.Ask
		var err error
		if cur, err = readSearchCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
		if otherThan(req.Params["query"], cur.Query, "") || given != nil && (cur.Ask == nil || !given.same(*cur.Ask)) {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this search gave; search again")
		}
		from = mailservice.Page{Date: time.Unix(0, cur.Date), ID: model.MessageID(cur.ID)}
	}
	cur.Limit = max(1, min(cur.Limit, d.limits().SearchMax))
	var ask searchAsk
	if cur.Ask != nil {
		ask = *cur.Ask
	}
	q, err := ask.query(cur.Query)
	if err != nil {
		return commands.Result{}, err
	}
	page := func() ([]ListRow, string, error) {
		found, err := d.Mail.Find(ctx, q, from, cur.Limit+1)
		switch {
		case errors.Is(err, mailservice.ErrUnknownAccount), errors.Is(err, mailservice.ErrUnknownFolder):
			return nil, "", commands.Fail(protocol.CodeResolveFailed, "%v", err)
		case err != nil:
			return nil, "", failure(err)
		}
		next := ""
		if len(found) > cur.Limit {
			found = found[:cur.Limit]
			last := found[len(found)-1].Row
			at := cur
			at.Date, at.ID = last.Date.UnixNano(), int64(last.ID)
			next = at.String()
		}
		rows, names := make([]ListRow, 0, len(found)), d.folderNames(ctx)
		for _, f := range found {
			rows = append(rows, ListRow{Row: row(f, names), ThreadCount: f.Row.ThreadCount})
		}
		return rows, next, nil
	}
	var asked mailservice.ServerSearch
	if req.Cursor == "" && req.Params["server"] == protocol.BoolYes {
		// What is held is told first, before any server answers; then the servers, for mail not
		// held that the search finds, which is held from then on and in the answer.
		held, next, err := page()
		if err != nil {
			return commands.Result{}, err
		}
		asked = d.Mail.SearchServer(ctx, q, serverHits, searchProgress(sink, SearchLocal{Messages: held, Next: next}))
	}
	messages, next, err := page()
	if err != nil {
		return commands.Result{}, err
	}
	res := commands.Result{Next: next}
	answer := SearchAnswer{Messages: messages}
	for _, id := range asked.Found {
		answer.BroughtIn = append(answer.BroughtIn, id.Wire())
	}
	for _, id := range asked.TimedOut {
		answer.TimedOut = append(answer.TimedOut, string(id))
	}
	for _, id := range asked.Failed {
		answer.Failed = append(answer.Failed, string(id))
	}
	res.Payload, res.Answer = answer, count(len(answer.Messages), "message")
	if res.Next != "" {
		res.Answer += " More remain."
	}
	if n := len(answer.TimedOut); n > 0 {
		res.Answer += " " + noun(n, "account") + " did not answer in time: what they found by then is here."
	}
	if n := len(answer.Failed); n > 0 {
		res.Answer += " " + noun(n, "account") + " could not be searched."
	}
	return res, nil
}

// searchProgress tells, to a sink that can be told it, the accounts a search on the servers asks,
// before it asks them, and the page held here (held), and then what each account brought in as it
// is done, so a client shows what is held at once and each server's finds before the slowest has
// answered, and knows which are still asked. An account that brought nothing in is told without
// finds.
func searchProgress(sink commands.Sink, held SearchLocal) mailservice.SearchWatch {
	r, ok := sink.(commands.Reporter)
	if !ok {
		return mailservice.SearchWatch{}
	}
	return mailservice.SearchWatch{
		Asking: func(ids []model.AccountID) {
			p := SearchAsking{Accounts: make([]string, 0, len(ids))}
			for _, id := range ids {
				p.Accounts = append(p.Accounts, string(id))
			}
			r.Report("Searching "+noun(len(ids), "account")+" on the servers.", p)
			r.Report("Found "+noun(len(held.Messages), "message")+" here.", held)
		},
		Done: func(a mailservice.AccountFinds) {
			p := SearchProgress{Account: string(a.Account)}
			for _, id := range a.Found {
				p.BroughtIn = append(p.BroughtIn, id.Wire())
			}
			note := "An account answered the search: " + noun(len(a.Found), "message") + " found."
			if a.Failed {
				note = "An account could not be searched."
			}
			r.Report(note, p)
		},
	}
}

// serverHits is the most messages a search on the servers brings in.
const serverHits = 200

// The bodies mail.read gives: the text and the HTML as the message has them, or its HTML as Markdown.
const (
	bodyWhole    = "whole"
	bodyMarkdown = "markdown"
	// bodyMarkdownHTML is the Markdown text of bodyMarkdown with the HTML kept beside it.
	bodyMarkdownHTML = "markdown+html"
)

func (d Deps) read(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	id, thread := req.Params["id"], req.Params["thread"]
	if (id == "") == (thread == "") {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which message to read, or which conversation to read whole", Param: "id"}
	}
	var rows []model.MessageRow
	if id != "" {
		mid, err := messageID(id)
		if err != nil {
			return commands.Result{}, err
		}
		row, err := d.Mail.Message(ctx, mid)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		rows = []model.MessageRow{row}
	} else {
		first, err := threadID(thread)
		if err != nil {
			return commands.Result{}, err
		}
		if rows, err = d.Mail.ThreadOf(ctx, first); err != nil {
			return commands.Result{}, failure(err)
		}
	}
	// Read by the owner (the app), each message is spared when room is made, from before it is
	// opened, so no pass lets go of one of a conversation while the others are read. An agent's
	// read, or any other client's, marks nothing: only the owner's own opening is the owner's.
	if req.Owner {
		opened := make([]model.MessageID, 0, len(rows))
		for _, r := range rows {
			opened = append(opened, r.ID)
		}
		d.Mail.MarkOpened(ctx, opened)
	}
	if len(rows) > 1 {
		// A conversation's messages not held come in one set, behind those held.
		d.Mail.OpenConversation(ctx, rows)
	}
	names := d.folderNames(ctx)
	messages, read := make([]Message, len(rows)), make([]bool, len(rows))
	fetched, took, wait := false, time.Duration(0), time.Duration(0)
	open := func(i int) error {
		o, err := d.Mail.Open(ctx, rows[i].ID)
		if err != nil {
			// What the open waited for is logged on its failure too (a read the owner left).
			fetched, wait = true, wait+o.FetchWait
			return failure(err)
		}
		fetched, took, wait = fetched || o.Fetched, took+o.FetchTook, wait+o.FetchWait
		switch req.Params["body"] {
		case bodyMarkdown:
			o = o.AsMarkdown()
		case bodyMarkdownHTML:
			o = o.AsMarkdownWithHTML()
		}
		first, err := d.Mail.ThreadFirst(ctx, o.Row)
		if err != nil {
			return failure(err)
		}
		m := message(o, first, names)
		if m.PicturesAllowed, err = d.Mail.PicturesAllowed(ctx, o, model.FolderKind(m.FolderKind)); err != nil {
			return failure(err)
		}
		m.PicturesAddress, m.PicturesDomain = mailservice.PictureChoices(o, model.FolderKind(m.FolderKind))
		m.PicturesAddressShown, m.PicturesDomainShown = shownUnlessKey(m.PicturesAddress), shownUnlessKey(m.PicturesDomain)
		if m.Unsubscribe, err = d.unsubscribeOf(ctx, o, model.FolderKind(m.FolderKind)); err != nil {
			return failure(err)
		}
		messages[i], read[i] = m, true
		return nil
	}
	// The messages held are read first, and told before the others' bodies come.
	var held ReadAnswer
	for i, r := range rows {
		if r.HasBody {
			if err := open(i); err != nil {
				return commands.Result{Log: readLog(rows, fetched, took, wait)}, err
			}
			held.Messages = append(held.Messages, messages[i])
		}
	}
	if r, ok := sink.(commands.Reporter); ok && len(rows) == 1 && !rows[0].HasBody {
		// One message whose body is not held: its row is told at once, the body follows as the answer.
		if m, ok := d.rowOnly(ctx, rows[0], names); ok {
			r.Report("The message's row is held; its body is on its way.", ReadAnswer{Messages: []Message{m}})
		}
	} else if ok && len(held.Messages) > 0 && len(held.Messages) < len(rows) {
		r.Report(count(len(held.Messages), "message")+" held; the others are on their way.", held)
	}
	for i := range rows {
		if !read[i] {
			if err := open(i); err != nil {
				return commands.Result{Log: readLog(rows, fetched, took, wait)}, err
			}
		}
	}
	answer := ReadAnswer{Messages: messages}
	return commands.Result{Payload: answer, Answer: count(len(answer.Messages), "message"), Log: readLog(rows, fetched, took, wait)}, nil
}

// rowOnly is a message as its row holds it, with no body, for a client to show while the body comes.
func (d Deps) rowOnly(ctx context.Context, row model.MessageRow, names *folderNames) (Message, bool) {
	first, err := d.Mail.ThreadFirst(ctx, row)
	if err != nil {
		return Message{}, false
	}
	return message(mailservice.Opened{Row: row}, first, names), true
}

// readLog is what mail.read adds to its log line: the account of what was read (its id), whether
// a body had to come from the server, how long that took and how much of it was spent waiting for
// the account's connection. Never anything of the message.
func readLog(rows []model.MessageRow, fetched bool, took, wait time.Duration) []any {
	if len(rows) == 0 {
		return nil
	}
	if !fetched {
		return []any{"account", string(rows[0].Account), "body", "held"}
	}
	return []any{"account", string(rows[0].Account), "body", "fetched", "fetch_ms", took.Milliseconds(),
		"wait_ms", wait.Milliseconds()}
}

func (d Deps) attachment(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	id, path, err := attachedID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	index, _ := strconv.Atoi(req.Params["index"])
	row, err := d.Mail.Message(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if !row.HasBody {
		// The whole message comes from its server first: said at once, so a client shows it.
		sink.Progress("Fetching the message from its server.")
	}
	started := time.Now()
	var part mailservice.Part
	var data []byte
	if len(path) > 0 {
		// An attachment of an attached message (mail.attached's id).
		part, data, err = d.Mail.AttachedPart(ctx, id, path, index)
	} else {
		part, data, err = d.Mail.Attachment(ctx, id, index)
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	log := []any{"account", string(row.Account), "body", "held"}
	if !row.HasBody {
		log = []any{"account", string(row.Account), "body", "fetched", "fetch_ms", time.Since(started).Milliseconds()}
	}
	if len(data) > d.attachmentLimit() {
		return commands.Result{}, commands.Fail(protocol.CodeTooLarge, "the attachment is %s, more than the %s Outwright hands out", size(len(data)), size(d.attachmentLimit()))
	}
	a := AttachmentAnswer{ID: attachedWire(id, path), Index: index, Name: part.Name, Type: part.Type, Size: len(data)}
	if len(data) <= protocol.TransferChunk {
		a.Data = base64.StdEncoding.EncodeToString(data)
		return commands.Result{Payload: a, Answer: fmt.Sprintf("An attachment of %s.", size(len(data))), Log: log}, nil
	}
	// Larger than a piece, it is read in pieces: no message comes near the line a connection takes.
	a.Download = d.Transfers.Offer(data)
	return commands.Result{Payload: a, Answer: fmt.Sprintf("An attachment of %s, to be read in pieces.", size(len(data))),
		Private: []string{a.Download}, Log: log}, nil
}

// withTransfers is d with transfers of its own when it was given none.
func (d Deps) withTransfers() Deps {
	if d.Transfers == nil {
		d.Transfers = transfer.New()
	}
	return d
}

// messageID is a message's wire id; text that is none does not resolve.
func messageID(text string) (model.MessageID, error) {
	id, err := model.ParseMessageID(text)
	if err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a message; search or inbox shows each message's id, such as m123", text)
	}
	return id, nil
}

// threadWire is a thread's id on the wire: t and its first message's number.
func threadWire(first model.MessageID) string { return first.ThreadWire() }

// threadID is the first message of the thread a wire id names.
func threadID(text string) (model.MessageID, error) {
	rest, ok := strings.CutPrefix(text, "t")
	id, err := model.ParseMessageID("m" + rest)
	if !ok || err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a conversation; its id looks like t123", text)
	}
	return id, nil
}

// failure is a service's error as the command's answer: a code a client tells apart where there
// is one. No message text is in it.
func failure(err error) error {
	var se *mailservice.SyncError
	switch {
	case errors.Is(err, mailservice.ErrNoSuchMessage), errors.Is(err, mailservice.ErrNoSuchAccount),
		errors.Is(err, mailservice.ErrNoSuchPart), errors.Is(err, mailservice.ErrNoSuchFolder):
		return commands.Fail(protocol.CodeNotFound, "there is no such message, folder, account or attachment")
	case errors.Is(err, mailservice.ErrNoPassword), errors.Is(err, mailservice.ErrNeedsSignIn):
		return commands.Fail(protocol.CodeSignInNeeded, "the account needs you to sign in")
	case errors.As(err, &se) && (se.Kind == mailservice.KindIMAP || se.Kind == mailservice.KindSMTP || se.Kind == mailservice.KindGraph):
		detail, _ := json.Marshal(map[string]string{"detail": se.Code()})
		return &commands.Failure{Code: protocol.CodeServerFailed, Msg: serverWords(se.Code()), Payload: detail}
	case errors.Is(err, mailservice.ErrNotAMessage):
		return commands.Fail(protocol.CodeResolveFailed, "that attachment is not a message; save it with mail attachment")
	case errors.Is(err, mailservice.ErrNotOnServer), errors.Is(err, mailservice.ErrBodyLost):
		return commands.Fail(protocol.CodeServerFailed, "the message's text is not here yet, and the server can't give it yet; try again in a moment")
	}
	return err
}

// serverWords is a mail server's failure, by its code, as a person reads it.
func serverWords(code string) string {
	_, rest, _ := strings.Cut(code, ".")
	switch {
	case rest == "net.timeout":
		return "the mail server stopped answering; try again later"
	case strings.HasPrefix(rest, "net"):
		return "the mail server could not be reached; check your connection"
	case strings.HasPrefix(rest, "throttled"):
		return "the mail server is busy; try again in a moment"
	case strings.HasPrefix(rest, "status.5"):
		return "the mail server had a fault of its own; try again later"
	case rest == mailservice.DetailMailBlocked:
		return "your organization does not let Outwright use this account's mail"
	case strings.HasPrefix(rest, "authentication_failed"):
		return "the mail server did not take the password"
	case strings.HasPrefix(rest, "starttls_not_offered"):
		return "the mail server offers no encrypted connection, so nothing was sent to it"
	case strings.HasPrefix(rest, "recipient_rejected"), strings.HasPrefix(rest, "invalid_recipient"):
		return "the mail server refused one of the addresses"
	}
	return "the mail server refused it"
}

// size is a size as a person reads it: 900 bytes, 12 KB, 3.4 MB.
func size(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n) + " bytes"
	case n < 1000*1000:
		return strconv.Itoa((n+500)/1000) + " KB"
	}
	return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + " MB"
}

// count is "1 message.", "3 messages.".
func count(n int, what string) string { return noun(n, what) + "." }

// noun is "1 message", "3 messages".
func noun(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// limits are the page sizes with today's for each one left zero.
func (d Deps) limits() Limits {
	l := d.Limits
	for _, v := range []struct {
		to *int
		is int
	}{{&l.SearchDefault, defaultLimit}, {&l.SearchMax, maxLimit}, {&l.ListDefault, defaultListLimit}, {&l.ListMax, maxListLimit}} {
		if *v.to <= 0 {
			*v.to = v.is
		}
	}
	return l
}
