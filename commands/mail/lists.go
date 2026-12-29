// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// The commands an app's lists are made of: a folder's list by thread and its rows fetched again,
// a thread's rows, older mail, favourites, suggestions, the badge, Mark all read and the files.

// Bounds on a list's page.
const (
	defaultListLimit = 50
	maxListLimit     = 200
	// maxThreadIDs is the most threads one list is narrowed to.
	maxThreadIDs = 500
	// defaultSuggestions and maxSuggestions bound mail.suggest.
	defaultSuggestions = 5
	maxSuggestions     = 20
	// olderAtLeast is how many older messages a fetch of older mail brings at least, where there are.
	olderAtLeast = 50
	// maxFiles is the most files mail.files answers; filesScanned the most messages it looks in.
	maxFiles     = 50
	filesScanned = 200
)

// The focus and filter choices of mail.list.
var (
	focusChoices  = []string{"all", "focused", "other"}
	filterChoices = []string{"all", "unread", "flagged", "attachments"}
	filters       = map[string]mailservice.ListFilter{
		"all": mailservice.ListAll, "unread": mailservice.ListUnread, "flagged": mailservice.ListFlagged,
		"attachments": mailservice.ListAttachments,
	}
)

// ListRow is one row of mail.list: a thread's newest message in the list, and how many of the
// thread's messages the list's folder or folders hold.
type ListRow struct {
	Row
	ThreadCount int `json:"thread_count"`
}

// ListAnswer is mail.list's answer.
type ListAnswer struct {
	Messages []ListRow `json:"messages"`
}

// ThreadAnswer is mail.thread's answer: the thread's rows, oldest first.
type ThreadAnswer struct {
	Messages []Row `json:"messages"`
}

// OlderAnswer is mail.fetch_older's answer: whether the servers hold more.
type OlderAnswer struct {
	More bool `json:"more"`
}

// SuggestAnswer is mail.suggest's answer.
type SuggestAnswer struct {
	Words []string `json:"words"`
}

// UnreadAnswer is mail.unread_count's answer.
type UnreadAnswer struct {
	Unread int `json:"unread"`
}

// MarkedAnswer is mail.mark_all_read's answer: how many messages it marked.
type MarkedAnswer struct {
	Marked int `json:"marked"`
}

// File is one attachment mail.files found: its message's row, its index there and what it is.
type File struct {
	Message Row    `json:"message"`
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Size    int    `json:"size"`
}

// FilesAnswer is mail.files' answer.
type FilesAnswer struct {
	Files []File `json:"files"`
}

// listRowTrusted are a list row's fields that are ours.
var listRowTrusted = append(slices.Clone(rowTrusted), "thread_count")

// Lists is the list commands.
func Lists(d Deps) []commands.Spec {
	read := func(name, title, summary string, params []protocol.Param, trusted []string,
		run func(context.Context, commands.Request, commands.Sink) (commands.Result, error)) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: title, Group: group, Summary: summary,
				Class: protocol.ClassRead, Read: true, Params: params, Trusted: trusted},
			Run: run,
		}
	}
	change := func(name, title, summary string, params []protocol.Param, trusted []string,
		run func(context.Context, commands.Request, commands.Sink) (commands.Result, error)) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: title, Group: group, Summary: summary,
				Class: protocol.ClassChange, Params: params, Trusted: trusted},
			Run: run,
		}
	}
	folder := protocol.Param{Name: "folder", Kind: protocol.KindID, Of: protocol.OfFolder,
		Help: "A folder by its id, name or path, such as Receipts; every Inbox when left out"}
	inFolder := folder
	inFolder.Positional = 1
	specs := []commands.Spec{
		read("mail.list", "List a folder",
			"List the mail of every Inbox, or of a folder, newest first. Each conversation is one row.",
			[]protocol.Param{inFolder,
				{Name: "focus", Kind: protocol.KindString, Choices: focusChoices, Default: "all",
					Help: "Only Focused or only Other mail"},
				{Name: "filter", Kind: protocol.KindString, Choices: filterChoices, Default: "all",
					Help: "Only unread, flagged or with attachments"},
				{Name: "threads", Kind: protocol.KindIDs, CLIHidden: true},
				{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(d.limits().ListDefault),
					Help: "How many rows a page shows, up to 200"}},
			listRowTrusted, d.list),
		read("mail.thread", "List a thread", "List the messages of a conversation, oldest first.",
			[]protocol.Param{{Name: "thread", Kind: protocol.KindID, Required: true, Positional: 1,
				Help: "The conversation, as a list of mail or a search shows it, such as t123"}, folder,
				{Name: "opened", Kind: protocol.KindID, CLIHidden: true,
					Help: "The message of it opened: only the messages to show with it, those in Deleted and Junk only when it is there"}},
			rowTrusted, d.thread),
		read("mail.rows", "List messages", "List the messages named that are still held, as a list shows them.",
			[]protocol.Param{idsParam()}, listRowTrusted, d.rows),
		read("mail.fetch_older", "Fetch older mail",
			"Bring older mail of a folder, or of every Inbox, from the servers; says whether they hold more.",
			[]protocol.Param{folder}, []string{"more"}, d.fetchOlder),
		{
			Command: protocol.Command{Name: "mail.forget_found", Title: "Forget what a search brought in", Group: group,
				Summary: "Let go of the messages a search on the servers brought in, once the search is done with; one with a change waiting stays.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true,
				Params: []protocol.Param{idsParam()}, Trusted: []string{"forgotten"}},
			Run: d.forgetFound,
		},
		read("mail.suggest", "Suggest words", "Complete the last word of a search from the words of the mail held.",
			[]protocol.Param{{Name: "text", Kind: protocol.KindString, Required: true},
				{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(defaultSuggestions)}},
			nil, d.suggest),
		read("mail.unread_count", "Count unread mail",
			"Count the unread mail in your Inboxes. Only Focused mail counts while Focused is on.", nil, []string{"unread"}, d.unreadCount),
		read("mail.files", "Find files", "List the files of the mail a search finds whose bodies are held here.",
			append([]protocol.Param{{Name: "query", Kind: protocol.KindQuery, Grammar: mailservice.QueryGrammar},
				{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(maxFiles)}}, searchParams()...),
			append(slices.Clone(rowTrusted), "index", "size"), d.files),
		change("mail.favorite", "Make a favourite", "Make a folder a favourite, or a favourite no more.",
			[]protocol.Param{{Name: "folder", Kind: protocol.KindID, Required: true},
				{Name: "on", Kind: protocol.KindBool, Required: true}},
			folderTrusted, d.favorite),
		change("mail.folder_sync", "Set how a folder syncs",
			"Set how a folder is synced (kept up to date, synced when opened, or not synced) and whether you are told of its new mail.",
			[]protocol.Param{{Name: "folder", Kind: protocol.KindID, Required: true},
				{Name: "mode", Kind: protocol.KindString, Choices: syncModes},
				{Name: "alerts", Kind: protocol.KindBool}},
			folderTrusted, d.folderSync),
		change("mail.focus", "Sort a sender into Focused or Other",
			"Sort a sender's mail, named by one of their messages or their address, into Focused or Other from now on, with the mail already here.",
			[]protocol.Param{{Name: "message", Kind: protocol.KindID}, {Name: "sender", Kind: protocol.KindString},
				{Name: "to", Kind: protocol.KindString, Choices: focusTargets, Required: true}},
			[]string{"moved"}, d.focus),
		change("mail.mark_all_read", "Mark all read", "Mark every message of every Inbox, or of a folder, read.",
			[]protocol.Param{inFolder}, []string{"marked"}, d.markAllRead),
	}
	paths := map[string]string{"mail.list": "mail", "mail.thread": "mail thread", "mail.unread_count": "mail unread",
		"mail.mark_all_read": "mail mark all"}
	for i := range specs {
		specs[i].CLIPath = paths[specs[i].Name]
		specs[i].CLICommon = specs[i].Name == "mail.list"
	}
	return specs
}

// focusTargets are where mail.focus sorts a sender.
var focusTargets = []string{"focused", "other"}

// FocusAnswer is mail.focus' answer: how many messages are held from the sender, every one of them
// sorted there (those the owner sees as it answers, the rest just after).
type FocusAnswer struct {
	Moved int `json:"moved"`
}

func (d Deps) focus(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	message, sender := req.Params["message"], strings.TrimSpace(req.Params["sender"])
	if (message == "") == (sender == "") {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say whose mail to sort: one of their messages or their address, not both", Param: "message"}
	}
	if message != "" {
		id, err := messageID(message)
		if err != nil {
			return commands.Result{}, err
		}
		row, err := d.Mail.Message(ctx, id)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		if sender = row.From.Email; sender == "" {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the message names no sender")
		}
	}
	moved, err := d.Mail.SetFocus(ctx, sender, model.InboxClass(req.Params["to"]))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: FocusAnswer{Moved: moved}, Answer: "Sorted the sender's " + noun(moved, "message") + " held into " + req.Params["to"] + "."}, nil
}

// listCursor is where a list's next page starts, with the list itself: a cursor is sent back alone.
type listCursor struct {
	Folder string `json:"f,omitempty"`
	Focus  string `json:"c,omitempty"`
	Filter string `json:"x,omitempty"`
	Limit  int    `json:"n"`
	Date   int64  `json:"d"`
	ID     int64  `json:"i"`
}

const listCursorPrefix = "l1."

func (c listCursor) String() string { return commands.EncodeCursor(listCursorPrefix, c) }

func readListCursor(s string) (listCursor, error) {
	var c listCursor
	// Only what a list could have given: a focus and filter among the choices, a limit as clamped.
	if !commands.DecodeCursor(listCursorPrefix, s, &c) || c.ID <= 0 || c.Limit < 1 || c.Limit > max(maxListLimit, maxThreadIDs) ||
		(c.Focus != "" && !slices.Contains(focusChoices, c.Focus)) || (c.Filter != "" && !slices.Contains(filterChoices, c.Filter)) {
		return listCursor{}, commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this list gave; list again")
	}
	return c, nil
}

// listFolder is the folder a list's param names, 0 (every Inbox) when none is.
func listFolder(text string) (model.FolderID, error) {
	if text == "" {
		return 0, nil
	}
	return folderOf(text)
}

func (d Deps) list(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	cur := listCursor{Folder: req.Params["folder"], Focus: req.Params["focus"], Filter: req.Params["filter"]}
	cur.Limit, _ = strconv.Atoi(req.Params["limit"])
	from := mailservice.Page{}
	if req.Cursor != "" {
		var err error
		if cur, err = readListCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
		if otherThan(req.Params["folder"], cur.Folder, "") || otherThan(req.Params["focus"], cur.Focus, "all") ||
			otherThan(req.Params["filter"], cur.Filter, "all") {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this list gave; list again")
		}
		from = mailservice.Page{Date: time.Unix(0, cur.Date), ID: model.MessageID(cur.ID)}
	}
	cur.Limit = max(1, min(cur.Limit, d.limits().ListMax))
	folder, err := listFolder(cur.Folder)
	if err != nil {
		return commands.Result{}, err
	}
	l := mailservice.List{Folder: folder, Filter: filters[cur.Filter]}
	switch cur.Focus {
	case "focused":
		l.Class = model.InboxFocused
	case "other":
		l.Class = model.InboxOther
	}
	threads := req.Params["threads"]
	if threads != "" && req.Cursor == "" {
		if l.Threads, err = threadIDs(threads); err != nil {
			return commands.Result{}, err
		}
		// The rows of the threads named are all of them: none is paged.
		cur.Limit = len(l.Threads)
	}
	if folder != 0 && req.Cursor == "" {
		// The folder listed is the one on screen: synced when opened, its bodies first.
		d.Mail.Show(ctx, folder)
	}
	found, err := d.Mail.List(ctx, l, from, cur.Limit+1)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	res := commands.Result{}
	if len(found) > cur.Limit {
		found = found[:cur.Limit]
		last := found[len(found)-1].Row
		cur.Date, cur.ID = last.Date.UnixNano(), int64(last.ID)
		res.Next = cur.String()
	}
	answer, names := ListAnswer{Messages: make([]ListRow, 0, len(found))}, d.folderNames(ctx)
	for _, f := range found {
		answer.Messages = append(answer.Messages, ListRow{Row: row(mailservice.Found{Row: f.Row, Thread: f.Thread}, names),
			ThreadCount: f.Row.ThreadCount})
	}
	res.Payload, res.Answer = answer, count(len(answer.Messages), "conversation")
	if res.Next != "" {
		res.Answer += " More remain."
	}
	return res, nil
}

// threadIDs are a list's thread ids, each once in the order first given: at most maxThreadIDs.
func threadIDs(text string) ([]model.MessageID, error) {
	var out []model.MessageID
	for part := range strings.SplitSeq(text, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := threadID(part)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		// A list of only separators names nothing: refused like a malformed id, never read as
		// "no narrowing".
		return nil, commands.Fail(protocol.CodeResolveFailed, "%q names no conversation; an id looks like t123", text)
	}
	if len(out) > maxThreadIDs {
		return nil, commands.Fail(protocol.CodeResolveFailed, "a list can be narrowed to at most %d conversations", maxThreadIDs)
	}
	return out, nil
}

func (d Deps) thread(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	first, err := threadID(req.Params["thread"])
	if err != nil {
		return commands.Result{}, err
	}
	folder, err := listFolder(req.Params["folder"])
	if err != nil {
		return commands.Result{}, err
	}
	rows, err := d.Mail.ThreadRows(ctx, first, folder)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	names := d.folderNames(ctx)
	shows := func(model.MessageRow) bool { return true }
	if text := req.Params["opened"]; text != "" {
		if shows, rows, err = d.shownWith(ctx, text, rows, names); err != nil {
			return commands.Result{}, err
		}
	}
	answer := ThreadAnswer{Messages: make([]Row, 0, len(rows))}
	for _, r := range rows {
		if !shows(r) {
			continue
		}
		thread, err := d.Mail.ThreadFirst(ctx, r)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		answer.Messages = append(answer.Messages, row(mailservice.Found{Row: r, Thread: thread}, names))
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Messages), "message")}, nil
}

// shownWith is which of a thread's rows show with the message opened (text): it itself, and the
// others but those in Deleted and Junk, unless it is in one of them, when all show. The rows come
// back as the opened one alone when none of them would show.
func (d Deps) shownWith(ctx context.Context, text string, rows []model.MessageRow, names *folderNames) (
	func(model.MessageRow) bool, []model.MessageRow, error) {
	id, err := messageID(text)
	if err != nil {
		return nil, nil, err
	}
	opened, err := d.Mail.Message(ctx, id)
	if err != nil {
		return nil, nil, failure(err)
	}
	if len(rows) > 0 && (opened.Account != rows[0].Account || opened.Thread != rows[0].Thread) {
		return nil, nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "the message is not of this conversation", Param: "opened"}
	}
	apart := func(r model.MessageRow) bool {
		kind, _ := names.of(r.Folder)
		return kind == string(model.FolderTrash) || kind == string(model.FolderJunk)
	}
	shows := func(r model.MessageRow) bool { return r.ID == opened.ID || !apart(r) }
	if apart(opened) {
		shows = func(model.MessageRow) bool { return true }
	}
	if !slices.ContainsFunc(rows, shows) {
		rows = []model.MessageRow{opened}
	}
	return shows, rows, nil
}

func (d Deps) rows(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	ids, err := messageIDs(req.Params["ids"])
	if err != nil {
		return commands.Result{}, err
	}
	found, err := d.Mail.Rows(ctx, ids)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	answer, names := SearchAnswer{Messages: make([]ListRow, 0, len(found))}, d.folderNames(ctx)
	for _, f := range found {
		answer.Messages = append(answer.Messages, ListRow{Row: row(f, names), ThreadCount: f.Row.ThreadCount})
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Messages), "message")}, nil
}

func (d Deps) fetchOlder(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	folder, err := listFolder(req.Params["folder"])
	if err != nil {
		return commands.Result{}, err
	}
	if folder != 0 {
		if _, err := d.Mail.Folder(ctx, folder); err != nil {
			return commands.Result{}, failure(err)
		}
	}
	switch d.Mail.FetchOlder(ctx, mailservice.ScopeOf(folder), olderAtLeast) {
	case mailservice.OlderMore:
		return commands.Result{Payload: OlderAnswer{More: true}, Answer: "Brought in older mail; the servers have more."}, nil
	case mailservice.OlderFailed:
		return commands.Result{}, commands.Fail(protocol.CodeServerFailed, "a mail server could not be asked for older mail; try again later")
	}
	return commands.Result{Payload: OlderAnswer{}, Answer: "The servers have no older mail."}, nil
}

func (d Deps) forgetFound(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	ids, err := messageIDs(req.Params["ids"])
	if err != nil {
		return commands.Result{}, err
	}
	gone, err := d.Mail.ForgetFound(ctx, ids)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	answer := ForgottenAnswer{Forgotten: make([]string, 0, len(gone))}
	for _, id := range gone {
		answer.Forgotten = append(answer.Forgotten, id.Wire())
	}
	return commands.Result{Payload: answer, Answer: "Let go of " + count(len(gone), "message")}, nil
}

func (d Deps) suggest(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	limit, _ := strconv.Atoi(req.Params["limit"])
	words, err := d.Mail.SuggestedWords(ctx, req.Params["text"], max(1, min(limit, maxSuggestions)))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if words == nil {
		words = []string{}
	}
	return commands.Result{Payload: SuggestAnswer{Words: words}, Answer: count(len(words), "word")}, nil
}

func (d Deps) unreadCount(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	n, err := d.Mail.UnreadCount(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: UnreadAnswer{Unread: n}, Answer: unreadWords(n)}, nil
}

// unreadWords says how many unread messages there are.
func unreadWords(n int) string {
	switch n {
	case 0:
		return "No unread mail."
	case 1:
		return "1 unread message."
	}
	return strconv.Itoa(n) + " unread messages."
}

func (d Deps) markAllRead(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	folder, err := listFolder(req.Params["folder"])
	if err != nil {
		return commands.Result{}, err
	}
	n, err := d.Mail.MarkAllRead(ctx, folder)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: MarkedAnswer{Marked: n}, Answer: "Marked " + noun(n, "message") + " read."}, nil
}

func (d Deps) favorite(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := folderOf(req.Params["folder"])
	if err != nil {
		return commands.Result{}, err
	}
	f, err := d.Mail.SetFavorite(ctx, id, req.Params["on"] == protocol.BoolYes)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	answer := "The folder is a favourite now."
	if !f.IsFavorite {
		answer = "The folder is no longer a favourite."
	}
	return d.folderAnswer(ctx, f, answer)
}

func (d Deps) files(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	limit, _ := strconv.Atoi(req.Params["limit"])
	limit = max(1, min(limit, maxFiles))
	q, err := askOf(req.Params).query(req.Params["query"])
	if err != nil {
		return commands.Result{}, err
	}
	on := true
	q.HasAttachment = &on
	found, err := d.Mail.Find(ctx, q, mailservice.Page{}, filesScanned)
	switch {
	case errors.Is(err, mailservice.ErrUnknownAccount), errors.Is(err, mailservice.ErrUnknownFolder):
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "%v", err)
	case err != nil:
		return commands.Result{}, failure(err)
	}
	answer, names := FilesAnswer{Files: []File{}}, d.folderNames(ctx)
	for _, f := range found {
		if len(answer.Files) >= limit {
			break
		}
		// Only a body held: listing files never fetches one.
		if !f.Row.HasBody {
			continue
		}
		parts, err := d.Mail.Files(ctx, f.Row)
		if err != nil {
			continue
		}
		for i, p := range parts {
			if !p.File || p.Name == "" || len(answer.Files) >= limit {
				continue
			}
			answer.Files = append(answer.Files, File{Message: row(f, names), Index: i, Name: p.Name, Type: p.Type, Size: p.Size})
		}
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Files), "file")}, nil
}
