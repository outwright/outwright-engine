// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// What a list shows as an app lists it: a folder, or every account's Inbox, each thread one row.

// ListFilter narrows a list: all of it, or only the unread, the flagged or mail with files.
type ListFilter = store.ListFilter

// The filters of a list.
const (
	ListAll         = store.FilterAll
	ListUnread      = store.FilterUnread
	ListFlagged     = store.FilterFlagged
	ListAttachments = store.FilterAttachments
)

// List is what a list asks for: Folder (0: every account's Inbox), only Focused or Other mail
// (Class; kept while Focused is on), a filter, and, when Threads is given, only those threads'
// rows (named by their first messages).
type List struct {
	Folder  model.FolderID
	Class   model.InboxClass
	Filter  ListFilter
	Threads []model.MessageID
}

// Listed is one row of a list: the newest message of its thread there, ThreadCount how many of
// the thread's messages the list's folder or folders hold, and the thread's first message.
type Listed struct {
	Row    model.MessageRow
	Thread model.MessageID
}

// List is a page of a list, newest first, from the page given. With Threads it is those
// threads' rows still in the list, a thread named that no message names any more left out.
func (c *Coordinator) List(ctx context.Context, l List, from Page, limit int) ([]Listed, error) {
	q := store.ListQuery{Folder: l.Folder, Filter: l.Filter}
	if l.Folder != 0 {
		if _, err := c.cfg.Store.Folder(ctx, l.Folder); err != nil {
			return nil, storeErr(err)
		}
	}
	if l.Class != "" {
		focused, err := c.cfg.Store.Focused(ctx)
		if err != nil {
			return nil, storeErr(err)
		}
		if focused {
			q.Class = l.Class
		}
	}
	if len(l.Threads) > 0 {
		for _, first := range l.Threads {
			row, err := c.cfg.Store.Message(ctx, first)
			if errors.Is(err, store.ErrNoSuchMessage) {
				continue
			}
			if err != nil {
				return nil, storeErr(err)
			}
			ref := store.ThreadRef{Account: row.Account, Thread: row.Thread}
			if !slices.Contains(q.Threads, ref) {
				q.Threads = append(q.Threads, ref)
			}
		}
		if len(q.Threads) == 0 {
			return nil, nil
		}
	}
	rows, err := c.cfg.Store.List(ctx, q, store.Cursor{Date: from.Date, ID: from.ID}, limit)
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]Listed, 0, len(rows))
	for _, r := range rows {
		out = append(out, Listed{Row: r.Row, Thread: r.First})
	}
	return out, nil
}

// ThreadRows is a thread's messages held, oldest first (its newest, as many as are opened at
// once); with folder, only those in it, a mail kept in several folders by its copy there (a Gmail
// label's), whichever folder the thread is named in.
func (c *Coordinator) ThreadRows(ctx context.Context, first model.MessageID, folder model.FolderID) ([]model.MessageRow, error) {
	if folder == 0 {
		return c.ThreadOf(ctx, first)
	}
	rows, err := c.thread(ctx, first, folder)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(r model.MessageRow) bool { return r.Folder != folder })
	return rows[max(0, len(rows)-maxThreadOpened):], nil
}

// SetFavorite makes a folder a favourite or not.
func (c *Coordinator) SetFavorite(ctx context.Context, folder model.FolderID, on bool) (model.Folder, error) {
	ctx = ownersOwn(ctx)
	if err := c.cfg.Store.SetFavorite(ctx, folder, on); err != nil {
		return model.Folder{}, storeErr(err)
	}
	return c.Folder(ctx, folder)
}

// SetFocus sorts a sender's mail into Focused or Other from now on, and the mail already held
// with it; it answers once the override is set and the sender's mail in the page of each Inbox the
// owner sees is sorted, with how many messages are held from the sender (every one sorted there
// once the rest is); the rest is read and sorted after it in groups (the coordinator's own work,
// which Pause and Stop wait for, after the owner's next change), each told to the lists as it lands.
func (c *Coordinator) SetFocus(ctx context.Context, sender string, class model.InboxClass) (int, error) {
	ctx = ownersOwn(ctx)
	first, held, err := c.cfg.Store.SortSender(ctx, sender, class)
	if err != nil {
		return 0, storeErr(err)
	}
	c.focusTold(first)
	c.oweRest(ctx, store.Rest{Kind: store.RestSort, Sender: sender, Class: class})
	return held, nil
}

// focusTold tells the lists of the messages a change of focus sorted.
func (c *Coordinator) focusTold(moved []store.Placed) {
	type place struct {
		account model.AccountID
		folder  model.FolderID
	}
	told := map[place][]model.MessageID{}
	for _, m := range moved {
		at := place{m.Account, m.Folder}
		told[at] = append(told[at], m.ID)
	}
	for at, ids := range told {
		c.mailChanged(at.account, Change{Folder: at.folder, Changed: ids})
	}
}

// SuggestedWords are words of the mail held that complete the last word of text, the ones in
// most messages first.
func (c *Coordinator) SuggestedWords(ctx context.Context, text string, limit int) ([]string, error) {
	words, err := c.cfg.Store.SuggestedWords(ctx, text, limit)
	return words, storeErr(err)
}

// UnreadCount is the unread mail of every account's Inbox, as an app's badge counts it: only
// Focused while Focused is on.
func (c *Coordinator) UnreadCount(ctx context.Context) (int, error) {
	focused, err := c.cfg.Store.Focused(ctx)
	if err != nil {
		return 0, storeErr(err)
	}
	n, err := c.cfg.Store.UnreadCount(ctx, focused)
	return n, storeErr(err)
}

// MarkAllRead marks every unread message of a folder, or (0) of every account's Inbox, read
// through the queue, and answers how many it marks (the folders' unread counters) once the newest
// page of them (FirstPage, as the unread list shows them) is marked; the rest, the mail held as it
// answered, is read and marked after it in groups (the coordinator's own work, which Pause and Stop
// wait for, after the owner's next change), each told to the lists as it lands.
func (c *Coordinator) MarkAllRead(ctx context.Context, folder model.FolderID) (int, error) {
	ctx = ownersOwn(ctx)
	unread := 0
	if folder != 0 {
		if _, err := c.cfg.Store.Folder(ctx, folder); err != nil {
			return 0, storeErr(err)
		}
		n, err := c.cfg.Store.UnreadCountIn(ctx, folder)
		if err != nil {
			return 0, storeErr(err)
		}
		unread = n
	} else {
		n, err := c.cfg.Store.UnreadCount(ctx, false)
		if err != nil {
			return 0, storeErr(err)
		}
		unread = n
	}
	held, err := c.cfg.Store.NewestMessageID(ctx)
	if err != nil {
		return 0, storeErr(err)
	}
	// The page the owner sees first, in one transaction; the rest after it, in groups.
	first, err := c.cfg.Store.UnreadMessages(ctx, folder, c.cfg.Store.FirstPageRows())
	if err != nil {
		return 0, storeErr(err)
	}
	ops := make([]Op, len(first))
	for i, id := range first {
		ops[i] = Op{Actions: []model.Action{model.SetRead(id, true)}}
	}
	q := c.Queue()
	outcomes, err := q.DoAll(ctx, ops)
	if err != nil {
		return 0, err
	}
	marked := 0
	for _, o := range outcomes {
		switch {
		case o.Err == nil:
			marked++
		case !errors.Is(o.Err, ErrNoSuchMessage):
			return marked, o.Err
		}
	}
	if unread <= marked {
		return marked, nil
	}
	c.oweRest(ctx, store.Rest{Kind: store.RestRead, Folder: folder, Held: held})
	return max(unread, marked), nil
}

// ScopeOf is the scope of a list: the folder, or (0) every account's Inbox.
func ScopeOf(folder model.FolderID) Scope {
	if folder == 0 {
		return AllInboxes()
	}
	return InFolder(folder)
}
