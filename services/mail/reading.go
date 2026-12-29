// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// Bounds on what the commands read.
const (
	// maxOpenedText is the most bytes of a message's text given to a reader.
	maxOpenedText = 1 << 20
	// maxThreadOpened is the most messages of a thread opened at once, the newest.
	maxThreadOpened = 50
	// maxOpenedHTML is the most bytes of a message's HTML given to a reader; a longer body is
	// read as its text only.
	maxOpenedHTML = 2 << 20
)

// The errors of reading mail for the commands.
var (
	// ErrNoSuchAccount: no account has the id.
	ErrNoSuchAccount = errors.New("mail: no such account")
	// ErrUnsentWork: the account has changes not on its server yet, so it is not turned off.
	ErrUnsentWork = errors.New("mail: the account has changes not sent yet")
	// ErrUnknownAccount: a search's account: names no account.
	ErrUnknownAccount = errors.New("mail: no account goes by that name")
	// ErrUnknownFolder: a search's folder: names no folder of the accounts searched.
	ErrUnknownFolder = errors.New("mail: no folder goes by that name")
	// ErrNoSuchPart: the message has no attachment at that index.
	ErrNoSuchPart = errors.New("mail: no such attachment")
)

// Accounts is every account, in the owner's order.
func (c *Coordinator) Accounts(ctx context.Context) ([]model.Account, error) {
	list, err := c.cfg.Store.Accounts(ctx)
	return list, storeErr(err)
}

// OffAccounts is the accounts turned off on this device, all of them among Accounts.
func (c *Coordinator) OffAccounts(ctx context.Context) (map[model.AccountID]bool, error) {
	off, err := c.cfg.Store.OffAccounts(ctx)
	return off, storeErr(err)
}

// SetAccountOff turns the account off on this device, or on again: off, it is synced no more once
// its queue is sent and leaves every list here; on, it is synced from where it stopped, and the
// reminders are planned again with or without its events.
func (c *Coordinator) SetAccountOff(ctx context.Context, id model.AccountID, off bool) error {
	if err := c.cfg.Store.SetAccountOff(ctx, id, off); errors.Is(err, store.ErrUnsentWork) {
		return ErrUnsentWork
	} else if err != nil {
		return storeErr(err)
	}
	err := c.AccountsChanged(ctx)
	if comp := c.cfg.Companion; comp != nil {
		comp.Replan(model.BackgroundOf(ctx))
	}
	if !off {
		// The mail that came while it was off is brought in first, and only what comes after it
		// is announced.
		run := context.WithoutCancel(ctx)
		c.goOwn(func() {
			c.RefreshAccounts(run, []model.AccountID{id}, true, nil)
			if on, err := c.cfg.Store.Notifies(run, id); err == nil && on {
				_ = c.cfg.Store.MarkNewest(run, id, store.MarkNotices, c.cfg.Now())
			}
		})
	}
	return err
}

// Notifies is whether the account's Notifications switch is on.
func (c *Coordinator) Notifies(ctx context.Context, id model.AccountID) (bool, error) {
	on, err := c.cfg.Store.Notifies(ctx, id)
	return on, storeErr(err)
}

// Leaving is every account being removed, none of them among Accounts.
func (c *Coordinator) Leaving(ctx context.Context) ([]store.LeavingAccount, error) {
	list, err := c.cfg.Store.Leaving(ctx)
	return list, storeErr(err)
}

// Standing is how an account's sync stands: its state as last told (protocol.md's sync states)
// and the changes waiting, and the part of the account now failing with that failure's code (both "" when
// none is): its mail, else its contacts, else its calendar.
type Standing struct {
	State   string
	Pending int
	Area    string
	Code    string
	// SyncedAt is when the account's last sync with the server ended; zero before the first.
	SyncedAt time.Time
	// Work is what the engine is doing for the account now (the activity broadcast's).
	Work []activity.Work
}

// SyncStanding is how the account's sync stands.
func (c *Coordinator) SyncStanding(ctx context.Context, id model.AccountID) (Standing, error) {
	ctx = model.BackgroundOf(ctx)
	pending, err := c.cfg.Store.PendingCount(ctx, id)
	if err != nil {
		return Standing{}, storeErr(err)
	}
	c.mu.Lock()
	out := Standing{State: c.told[id].state, Pending: pending, SyncedAt: c.syncedAt[id], Work: c.cfg.Board.Work(id)}
	if e, ok := c.lastErrors[id]; ok && cmp.Or(e.Area, AreaMail) == AreaMail {
		out.Area, out.Code = AreaMail, e.Code()
	}
	c.mu.Unlock()
	if out.Area == "" && c.cfg.Companion != nil {
		out.Area, out.Code = c.cfg.Companion.Failing(id)
	}
	return out, nil
}

// Folders is the account's folders with their unread counts; ErrNoSuchAccount for an id no
// account has.
func (c *Coordinator) Folders(ctx context.Context, account model.AccountID) ([]model.Folder, error) {
	if _, err := c.cfg.Store.Account(ctx, account); err != nil {
		if errors.Is(err, store.ErrNoSuchAccount) {
			return nil, ErrNoSuchAccount
		}
		return nil, storeErr(err)
	}
	folders, err := c.cfg.Store.Folders(ctx, account)
	return folders, storeErr(err)
}

// Folder is one folder; ErrNoSuchFolder when there is none.
func (c *Coordinator) Folder(ctx context.Context, id model.FolderID) (model.Folder, error) {
	f, err := c.cfg.Store.Folder(ctx, id)
	return f, storeErr(err)
}

// Page is where a page of found mail starts: the mail older than this date and id. The zero
// page starts at the newest.
type Page struct {
	Date time.Time
	ID   model.MessageID
}

// Found is a message a search found, with its thread's first message, which names the thread.
type Found struct {
	Row    model.MessageRow
	Thread model.MessageID
}

// Find is a page of the held mail q finds, newest first, from the page given.
func (c *Coordinator) Find(ctx context.Context, q Query, from Page, limit int) ([]Found, error) {
	search, err := c.search(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := c.cfg.Store.FindMail(ctx, search, store.Cursor{Date: from.Date, ID: from.ID}, limit)
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]Found, 0, len(rows))
	for _, r := range rows {
		first, err := c.cfg.Store.ThreadFirst(ctx, r.Account, r.Thread, r.Folder)
		if err != nil {
			return nil, storeErr(err)
		}
		out = append(out, Found{Row: r, Thread: first})
	}
	return out, nil
}

// search is q as the store searches: its account and folder named by what they go by.
func (c *Coordinator) search(ctx context.Context, q Query) (store.MailSearch, error) {
	s := store.MailSearch{Text: q.Text, From: q.From, To: q.To, Subject: q.Subject,
		Unread: q.Unread, Flagged: q.Flagged, Attachments: q.HasAttachment, People: q.People}
	switch q.Direction {
	case DirectionFrom:
		s.PeopleRoles = store.PersonSender
	case DirectionTo:
		s.PeopleRoles = store.PersonRecipient
	}
	if q.After != nil {
		s.After = *q.After
	}
	if q.Before != nil {
		s.Before = *q.Before
	}
	if q.Class != "" {
		// With Focused off there is no Other: the filter keeps everything.
		focused, err := c.cfg.Store.Focused(ctx)
		if err != nil {
			return store.MailSearch{}, storeErr(err)
		}
		if focused {
			s.Class = q.Class
		}
	}
	if q.Account == "" && q.Folder == "" {
		return s, nil
	}
	accounts, err := c.cfg.Store.Accounts(ctx)
	if err != nil {
		return store.MailSearch{}, storeErr(err)
	}
	if name := strings.TrimSpace(q.Account); name != "" {
		accounts = slices.DeleteFunc(accounts, func(a model.Account) bool {
			return !strings.EqualFold(string(a.ID), name) && !strings.EqualFold(a.Email, name) && !strings.EqualFold(a.Name(), name)
		})
		if len(accounts) == 0 {
			return store.MailSearch{}, ErrUnknownAccount
		}
		for _, a := range accounts {
			s.Accounts = append(s.Accounts, a.ID)
		}
	}
	if name := strings.TrimSpace(q.Folder); name != "" {
		var folders []model.Folder
		for _, a := range accounts {
			list, err := c.cfg.Store.Folders(ctx, a.ID)
			if err != nil {
				return store.MailSearch{}, storeErr(err)
			}
			folders = append(folders, list...)
		}
		// A folder's id as answers give it, else its kind, else its name or path, stored or as
		// the owner reads it.
		if id, err := model.ParseFolderID(strings.ToLower(name)); err == nil {
			s.Folders = folderIDs(folders, func(f model.Folder) bool { return f.ID == id })
		}
		if len(s.Folders) == 0 {
			s.Folders = folderIDs(folders, func(f model.Folder) bool { return strings.EqualFold(string(f.Kind), name) })
		}
		if len(s.Folders) == 0 {
			s.Folders = folderIDs(folders, func(f model.Folder) bool {
				return strings.EqualFold(f.Name, name) || strings.EqualFold(f.Path, name) || strings.EqualFold(ShownPath(f), name)
			})
		}
		if len(s.Folders) == 0 {
			return store.MailSearch{}, ErrUnknownFolder
		}
	}
	return s, nil
}

func folderIDs(folders []model.Folder, keep func(model.Folder) bool) []model.FolderID {
	var out []model.FolderID
	for _, f := range folders {
		if keep(f) {
			out = append(out, f.ID)
		}
	}
	return out
}

// Message is one held message; ErrNoSuchMessage when there is none.
func (c *Coordinator) Message(ctx context.Context, id model.MessageID) (model.MessageRow, error) {
	row, err := c.cfg.Store.Message(ctx, id)
	return row, storeErr(err)
}

// Rows are the messages of ids held, in their order, each with the first message of its thread in
// its folder (as ThreadFirst): a few reads, whatever the number of ids.
func (c *Coordinator) Rows(ctx context.Context, ids []model.MessageID) ([]Found, error) {
	listed, err := c.cfg.Store.MessagesByID(ctx, ids)
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]Found, 0, len(listed))
	for _, l := range listed {
		out = append(out, Found{Row: l.Row, Thread: l.First})
	}
	return out, nil
}

// ThreadFirst is the first message of the message's thread in the message's folder, which names
// the thread as it is listed there.
func (c *Coordinator) ThreadFirst(ctx context.Context, row model.MessageRow) (model.MessageID, error) {
	id, err := c.cfg.Store.ThreadFirst(ctx, row.Account, row.Thread, row.Folder)
	return id, storeErr(err)
}

// ThreadOf is the thread of a message, oldest first: its newest messages, as many as are
// opened at once. Of a mail kept in several folders it holds the copy in the message's folder, the
// one the thread is opened from (a Gmail label's, not the Inbox's).
func (c *Coordinator) ThreadOf(ctx context.Context, id model.MessageID) ([]model.MessageRow, error) {
	rows, err := c.thread(ctx, id, 0)
	if err != nil {
		return nil, err
	}
	return rows[max(0, len(rows)-maxThreadOpened):], nil
}

// thread is every message held of the message's thread, oldest first, a mail kept in several
// folders by its copy in folder (0: the message's own).
func (c *Coordinator) thread(ctx context.Context, id model.MessageID, folder model.FolderID) ([]model.MessageRow, error) {
	row, err := c.cfg.Store.Message(ctx, id)
	if err != nil {
		return nil, storeErr(err)
	}
	if folder == 0 {
		folder = row.Folder
	}
	rows, err := c.cfg.Store.Thread(ctx, row.Account, row.Thread, folder)
	return rows, storeErr(err)
}

// Part is one attachment of a message: its name and type as the message says, and its size.
type Part struct {
	Name   string
	Type   string
	Size   int
	Inline bool
	// ContentID is the part's Content-ID as the message gives it (an HTML body shows it by cid:).
	ContentID string
	// File: the part is a file the owner was sent (mime.Attachment.IsFile), as the paperclip counts.
	File bool
	// Calendar: the part is the message's calendar part, which an invitation's card stands for.
	Calendar bool
}

// Opened is a message read whole: its row, its Reply-To and Bcc, its text (an HTML body as text)
// and its attachments in order.
type Opened struct {
	Row     model.MessageRow
	ReplyTo []model.Address
	// Bcc is who the message's Bcc header names: the owner's own copy of a sent message or a
	// draft names them; a message received carries one only as its sender wrote it.
	Bcc  []model.Address
	Text string
	// TextShortened: the text was cut at maxOpenedText.
	TextShortened bool
	// HTML is the HTML body as the sender wrote it, for a reader that shows it locked; "" for a
	// message without one, or one over maxOpenedHTML.
	HTML  string
	Parts []Part
	// Facts are what opening it through the build's protections found; nil for a message no
	// protection opened (a protected one shows as its encrypted part).
	Facts *model.ProtectionFacts
	// Headers are the header fields the message came with, in their order (its outer ones, also for
	// one a protection opened): from what its sync kept, else from its body.
	Headers []model.HeaderField
	// DMARCPass is the From domain (IDNA's ASCII form) the owner's own server says passed DMARC,
	// read from the message as it came (model.DMARCVouched, model.OwnAuthServ); "" when no
	// verdict of the owner's server vouches for one.
	DMARCPass string
	// Unsubscribe is the way the message offers to leave its list (unsubscribeFor); zero when it
	// offers none.
	Unsubscribe model.Unsubscribe
	// FromParts: the message is shown from its parts (its text first): its whole body was not held
	// yet, and is being fetched.
	FromParts bool
	// Fetched: the body was not held and was fetched from the server first, which took FetchTook,
	// of which FetchWait was spent waiting for the account's connection.
	Fetched   bool
	FetchTook time.Duration
	FetchWait time.Duration
}

// AsMarkdown is the message with its HTML as Markdown in Text (for an agent: what the HTML shows,
// its structure kept) and no HTML; a message without HTML held keeps its own text, tidied as
// AsMarkdownWithHTML tidies it.
func (o Opened) AsMarkdown() Opened {
	html := o.HTML
	o = o.AsMarkdownWithHTML()
	if html != "" {
		o.HTML = ""
	}
	return o
}

// AsMarkdownWithHTML is the message with its HTML as Markdown in Text, as AsMarkdown, and the
// HTML kept as it is. Its text, Markdown or the message's own, is tidied of invisible padding
// (mime.TidyPadding), which costs an agent and shows nothing.
func (o Opened) AsMarkdownWithHTML() Opened {
	if o.HTML == "" {
		o.Text = mime.TidyPadding(o.Text)
		return o
	}
	o.Text, o.TextShortened = mime.TidyPadding(mime.Markdown(o.HTML)), false
	if len(o.Text) > maxOpenedText {
		o.Text, o.TextShortened = prefix(o.Text, maxOpenedText), true
	}
	return o
}

// Open reads a message whole, its body fetched first when it is not held: a large one not held is
// shown from its text parts (opentext.go), its whole body fetched behind it. It changes nothing (the
// message stays unread). A body that cannot be read gives the row with no text.
func (c *Coordinator) Open(ctx context.Context, id model.MessageID) (Opened, error) {
	ctx, w := metered(ctx)
	var took time.Duration
	if row, err := c.cfg.Store.Message(ctx, id); err == nil && !row.HasBody {
		o, ok, t, err := c.openFromParts(ctx, row)
		if err != nil || ok {
			o.FetchWait = w.took()
			return o, err
		}
		took = t
	}
	r, err := c.whole(ctx, id)
	if err != nil {
		// Only what it waited for, for the log of a failed open.
		return Opened{FetchWait: w.took()}, err
	}
	row, m := r.row, r.message
	took += r.took
	o := Opened{Row: row, ReplyTo: modelAddresses(m.ReplyTo), Bcc: modelAddresses(m.Bcc), Facts: r.facts,
		Headers: c.headersOf(ctx, id, r.fields), DMARCPass: r.vouched, Unsubscribe: r.unsubscribe, Fetched: !row.HasBody || took > 0, FetchTook: took,
		FetchWait: w.took()}
	o.Text = m.TextBody
	if !m.HasText && m.HasHTML {
		o.Text = mime.Text(m.HTMLBody)
	}
	if len(o.Text) > maxOpenedText {
		o.Text, o.TextShortened = prefix(o.Text, maxOpenedText), true
	}
	if m.HasHTML && len(m.HTMLBody) <= maxOpenedHTML {
		o.HTML = m.HTMLBody
	}
	for _, f := range c.numbered(ctx, r) {
		part := f.part
		part.Calendar = !f.missing && m.Calendar != nil && strings.HasPrefix(strings.ToLower(f.data.MIMEType), "text/calendar") &&
			bytes.Equal(f.data.Data, m.Calendar.Data)
		o.Parts = append(o.Parts, part)
	}
	return o, nil
}

// headersOf is the header fields the message came with: those its sync kept, else fields (read
// from its body).
func (c *Coordinator) headersOf(ctx context.Context, id model.MessageID, fields []model.HeaderField) []model.HeaderField {
	if header, err := c.cfg.Store.Header(ctx, id); err == nil && len(header) > 0 {
		if kept, ok := headerFields(header); ok {
			return kept
		}
	}
	return fields
}

// maxHeaderFields bounds the header fields a message is read with.
const maxHeaderFields = 500

// headerFields is the header fields of raw (a header block, or a whole message), in their order.
func headerFields(raw []byte) ([]model.HeaderField, bool) {
	parsed, err := mime.ParseHeaders(raw, mime.DefaultLimits())
	if err != nil {
		return nil, false
	}
	fields := make([]model.HeaderField, 0, min(len(parsed.RawHeaders), maxHeaderFields))
	for _, h := range parsed.RawHeaders {
		if len(fields) == maxHeaderFields {
			break
		}
		fields = append(fields, model.HeaderField{Name: h.Name, Value: h.Value})
	}
	return fields, true
}

// MarkOpened keeps that the owner read the messages now (mail.read, not a listing that looks into
// them): their bodies are spared when room is made, to read or forward them again offline. At best.
// It is written as the owner's after the read answers, never waited for: the coordinator's own
// work, which Pause and Stop wait for.
func (c *Coordinator) MarkOpened(ctx context.Context, ids []model.MessageID) {
	if len(ids) == 0 {
		return
	}
	ids, at, owner := slices.Clone(ids), c.cfg.Now(), ownersOwn(context.WithoutCancel(ctx))
	c.goOwn(func() {
		if err := c.cfg.Store.MarkOpened(owner, ids, at); err != nil {
			c.log.Info("mark opened", "code", asSync(storeErr(err)).Code())
		}
	})
}

// ErrBodyLost is a body that was let go of again each time it was fetched to be read.
var ErrBodyLost = &SyncError{Kind: KindStore, Detail: DetailBodyLost}

// Attachment is the message's attachment at index (as Open and Files number them) and its bytes.
func (c *Coordinator) Attachment(ctx context.Context, id model.MessageID, index int) (Part, []byte, error) {
	r, err := c.whole(ctx, id)
	if err != nil {
		return Part{}, nil, err
	}
	list := c.numbered(ctx, r)
	if index < 0 || index >= len(list) || list[index].missing {
		return Part{}, nil, ErrNoSuchPart
	}
	f := list[index]
	return f.part, f.data.Data, nil
}

// numberedFile is one attachment of a message read whole at its index: the part as listed and its
// bytes; missing for one its structure lists that its body does not hold.
type numberedFile struct {
	part    Part
	data    mime.Attachment
	missing bool
}

// numbered is the attachments of a message read whole, numbered as Files numbers them, so an index
// means one file whether the message was listed, shown from its parts or read whole. A message
// not protected whose sync kept the list its structure gave is numbered by that list: each listed
// part at its place (found in the body as it came, by section), then the files the body shows
// beyond them (what a protection that opened it shows, or a part its structure did not list). Any
// other is numbered as its body is read.
func (c *Coordinator) numbered(ctx context.Context, r wholeRead) []numberedFile {
	shown := r.message.Attachments
	var listed []store.Attachment
	if !r.row.IsProtected {
		listed, _ = c.cfg.Store.Attachments(ctx, r.row.ID)
	}
	if len(listed) == 0 {
		out := make([]numberedFile, 0, len(shown))
		for _, a := range shown {
			out = append(out, numberedFile{part: partOf(a), data: a})
		}
		return out
	}
	// The body as it came, by the sections its structure gave: the one shown, unless a protection
	// opened it into another.
	came := shown
	if r.facts != nil {
		came = nil
		if m, err := mime.Parse(r.raw, mime.DefaultLimits()); err == nil {
			came = m.Attachments
		}
	}
	out := make([]numberedFile, 0, len(listed)+len(shown))
	taken := make([]bool, len(came))
	// The names a kept list lacks that the sender gave in the body (a structure's RFC 2231 name an
	// earlier sync did not read), kept for the lists from now on; the reader's own word for a part
	// the sender named not ("attachment") is no name.
	names := map[string]string{}
	for _, l := range listed {
		f, found := numberedFile{}, false
		for i, a := range came {
			if !taken[i] && listedAs(l, a, r.sections) {
				taken[i], found = true, true
				f = numberedFile{part: partOf(a), data: a}
				if l.Name == "" && a.Named {
					names[l.Section] = a.Filename
				}
				break
			}
		}
		if !found {
			// A part the body's reading does not show (a signature): its bytes by its section.
			f.part = Part{Name: l.Name, Type: l.Type, Inline: l.Inline, File: !l.Inline}
			f.data = mime.Attachment{Filename: l.Name, MIMEType: l.Type, Section: l.Section, Inline: l.Inline}
			f.missing = true
			if r.sections {
				data, ok := partAt(r.raw, l.Section)
				f.data.Data, f.missing = data, !ok
			}
			f.part.Size = len(f.data.Data)
		}
		out = append(out, f)
	}
	if len(names) > 0 && r.sections {
		// Written as the owner's after the read answers, never waited for, as MarkOpened is.
		id, owner := r.row.ID, ownersOwn(context.WithoutCancel(ctx))
		c.goOwn(func() {
			if err := c.cfg.Store.NameAttachments(owner, id, names); err != nil {
				c.log.Info("name attachments", "code", asSync(storeErr(err)).Code())
			}
		})
	}
	for i, a := range shown {
		if r.facts == nil {
			if !taken[i] {
				out = append(out, numberedFile{part: partOf(a), data: a})
			}
			continue
		}
		if !slices.ContainsFunc(out[:len(listed)], func(f numberedFile) bool { return !f.missing && bytes.Equal(f.data.Data, a.Data) }) {
			out = append(out, numberedFile{part: partOf(a), data: a})
		}
	}
	return out
}

// listedAs is whether the listed part l is the attachment a read from the body: by its section
// when the list names parts by IMAP's sections, else (ids of the server's own) by its type and name.
func listedAs(l store.Attachment, a mime.Attachment, sections bool) bool {
	if sections {
		return a.Section != "" && a.Section == l.Section
	}
	return strings.EqualFold(l.Type, a.MIMEType) && (l.Name == a.Filename || l.Name == "" && !a.Named)
}

// maxSectionDepth bounds the levels of a section partAt follows.
const maxSectionDepth = 32

// partAt is the body (its transfer encoding undone) of the part of raw at section, as IMAP numbers
// parts (RFC 9051 §6.4.5); false when raw has none there.
func partAt(raw []byte, section string) ([]byte, bool) {
	steps := strings.Split(section, ".")
	if section == "" || len(steps) > maxSectionDepth {
		return nil, false
	}
	e, err := mime.ParseEntity(raw, mime.DefaultLimits())
	if err != nil {
		return nil, false
	}
	for i, step := range steps {
		n, err := strconv.Atoi(step)
		if err != nil || n < 1 {
			return nil, false
		}
		last := i == len(steps)-1
		if !strings.HasPrefix(e.Type, "multipart/") {
			// A single part's own body is its part 1.
			return e.Body, n == 1 && last
		}
		if n > len(e.Parts) {
			return nil, false
		}
		child := e.Parts[n-1]
		if last {
			return child.Body, true
		}
		if e, err = mime.ParseEntity(child.Raw, mime.DefaultLimits()); err != nil {
			return nil, false
		}
	}
	return nil, false
}

// wholeRead is a message read from its whole body: its row (as it stood before its body was
// fetched), its body as the owner reads it (opened through the build's protections, with what
// opening found), its header fields and the From domain the owner's server vouches passed DMARC,
// both read from the message as it came, and how long fetching it took.
type wholeRead struct {
	row model.MessageRow
	raw []byte
	// sections: the list the message's sync kept names its parts by IMAP's sections (RFC 9051
	// §6.4.5); else by ids of the account's own (JMAP's part ids).
	sections bool
	message  mime.Message
	facts    *model.ProtectionFacts
	fields   []model.HeaderField
	vouched  string
	// unsubscribe is unsubscribeFor of the message's header fields.
	unsubscribe model.Unsubscribe
	took        time.Duration
}

// whole is the message read from its whole body, fetched first when not held.
func (c *Coordinator) whole(ctx context.Context, id model.MessageID) (wholeRead, error) {
	row, err := c.cfg.Store.Message(ctx, id)
	if err != nil {
		return wholeRead{}, storeErr(err)
	}
	var took time.Duration
	var raw []byte
	// A body room was made from between its fetch and its reading is fetched once more; one lost
	// again is a failure, not an empty message.
	for try := 0; raw == nil; try++ {
		if try == 2 {
			return wholeRead{}, ErrBodyLost
		}
		if try > 0 || !row.HasBody {
			started := time.Now()
			if err := c.fetchBody(ctx, id, true); err != nil {
				return wholeRead{}, err
			}
			took += time.Since(started)
		}
		if raw, err = c.cfg.Store.Body(ctx, id); err != nil {
			return wholeRead{}, storeErr(err)
		}
	}
	account, err := c.cfg.Store.Account(ctx, row.Account)
	if err != nil {
		return wholeRead{}, storeErr(err)
	}
	now, learned := c.cfg.Now(), c.cfg.Protections.keysLearned()
	if kept, ok := c.opened.get(id, row.Account, raw, learned, now); ok {
		kept.row, kept.took, kept.raw = row, took, raw
		return kept, nil
	}
	fields, _ := headerFields(raw)
	r := wholeRead{raw: raw, sections: account.MailVia == model.MailViaIMAP, fields: fields, vouched: vouchedBy(fields, account),
		unsubscribe: unsubscribeFor(fields, row.From, account), took: took}
	opened := c.cfg.Protections.Open(ctx, account, raw)
	if row.IsProtected && !row.IsDecrypted && opened.Facts != nil && opened.Facts.Decryption == model.Decrypted {
		// Fetched ahead, it was kept closed: the open decrypts it, and keeps what it found as an
		// open does.
		row = c.keepOpened(ctx, account, row, raw)
	}
	r.row, r.facts = row, opened.Facts
	if m, err := mime.Parse(opened.Content, mime.DefaultLimits()); err == nil {
		r.message = m
	}
	// A message a protection could not open (its key missing) is opened again next time.
	if opened.Facts == nil || opened.Facts.Decryption == model.NotEncrypted || opened.Facts.Decryption == model.Decrypted {
		c.opened.put(id, row.Account, raw, r, learned, now)
	}
	return r, nil
}

// keepOpened keeps what opening a body held closed found (its real subject and preview, its words),
// tells the row's change, and is the row after; the row as it was when that cannot be kept.
func (c *Coordinator) keepOpened(ctx context.Context, account model.Account, row model.MessageRow, raw []byte) model.MessageRow {
	if _, err := c.cfg.Protections.keepBody(ctx, c.cfg.Store, account, row.ID, raw); err != nil {
		return row
	}
	after, err := c.cfg.Store.Message(ctx, row.ID)
	if err != nil {
		return row
	}
	c.mailChanged(row.Account, Change{Folder: row.Folder, Changed: []model.MessageID{row.ID}})
	return after
}

// dmarcVouched is vouchedBy of the header fields of raw (a header block or a whole message).
func dmarcVouched(raw []byte, account model.Account) string {
	fields, _ := headerFields(raw)
	return vouchedBy(fields, account)
}

// vouchedBy is the From domain the account's own server says passed DMARC, by the header fields
// of the message as it came, in their order (its outer headers, also for one a protection opens;
// model.DMARCVouched). Only an account over IMAP or JMAP has its own server's verdict (the server
// under its IMAP host, which its JMAP is asked at too, by the same host rule): one over Graph, or of
// a way not decided, has none.
func vouchedBy(fields []model.HeaderField, account model.Account) string {
	// IMAP and JMAP: Graph, and a way not decided or not known, is vouched for by none.
	if account.MailVia != model.MailViaIMAP && account.MailVia != model.MailViaJMAP || len(fields) == 0 {
		return ""
	}
	return model.DMARCVouched(fields, model.OwnAuthServ(account.IMAP.Host))
}

func partOf(a mime.Attachment) Part {
	return Part{Name: a.Filename, Type: a.MIMEType, Size: len(a.Data), Inline: a.Inline, ContentID: a.ContentID, File: a.IsFile()}
}
