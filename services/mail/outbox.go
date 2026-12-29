// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The errors of the changes waiting.
var (
	// ErrNoSuchChange: no change waiting has the id (done, or never queued).
	ErrNoSuchChange = errors.New("mail: no such change waiting")
	// ErrNotASend: only a send is taken out of the queue; every other change is made here
	// already and must reach the server.
	ErrNotASend = errors.New("mail: the change is not a send")
)

// Waiting is one change waiting for the server: its place in the queue, its account, what it
// does, the tries that failed and the last one's code.
type Waiting struct {
	ID       int64
	Account  model.AccountID
	Action   model.Action
	Attempts int
	Code     string
}

func waiting(p store.PendingAction) Waiting {
	return Waiting{ID: p.ID, Account: p.Account, Action: p.Action, Attempts: p.Attempts, Code: p.Code}
}

// maxPendingListed is the most changes of one account listed.
const maxPendingListed = 1000

// Pending is the changes waiting for the server, of the account or (empty) of every account,
// oldest first by account.
func (c *Coordinator) Pending(ctx context.Context, account model.AccountID) ([]Waiting, error) {
	ids := []model.AccountID{account}
	if account == "" {
		accounts, err := c.cfg.Store.Accounts(ctx)
		if err != nil {
			return nil, storeErr(err)
		}
		ids = ids[:0]
		for _, a := range accounts {
			ids = append(ids, a.ID)
		}
	} else if _, err := c.cfg.Store.Account(ctx, account); err != nil {
		return nil, accountErr(err)
	}
	var out []Waiting
	for _, id := range ids {
		list, err := c.cfg.Store.Pending(ctx, id, maxPendingListed)
		if err != nil {
			return nil, storeErr(err)
		}
		for _, p := range list {
			out = append(out, waiting(p))
		}
	}
	return out, nil
}

// pendingAction is the change waiting with the id, or ErrNoSuchChange.
func (c *Coordinator) pendingAction(ctx context.Context, id int64) (store.PendingAction, error) {
	p, err := c.cfg.Store.PendingAction(ctx, id)
	if errors.Is(err, store.ErrNoSuchAction) {
		return p, ErrNoSuchChange
	}
	return p, storeErr(err)
}

// PendingAccount is the account of the change waiting with the id, or ErrNoSuchChange.
func (c *Coordinator) PendingAccount(ctx context.Context, id int64) (model.AccountID, error) {
	p, err := c.pendingAction(ctx, id)
	return p.Account, err
}

// RetryPending forgets a change's failed tries and runs its account's queue now.
func (c *Coordinator) RetryPending(ctx context.Context, id int64) error {
	ctx = ownersOwn(ctx)
	p, err := c.pendingAction(ctx, id)
	if err != nil {
		return err
	}
	if err := c.cfg.Store.ForgetFailures(ctx, id); err != nil {
		if errors.Is(err, store.ErrNoSuchAction) {
			return ErrNoSuchChange
		}
		return storeErr(err)
	}
	c.Changed(p.Account)
	return nil
}

// ReleaseHeld lets the account's held sends (every account's for "") go now, and runs the queues
// they wait in: the app is going where it may be suspended, and a send it held must not wait for
// its return. It answers how many it let go.
func (c *Coordinator) ReleaseHeld(ctx context.Context, account model.AccountID) (int, error) {
	ctx = ownersOwn(ctx)
	ids := []model.AccountID{account}
	if account == "" {
		accounts, err := c.cfg.Store.Accounts(ctx)
		if err != nil {
			return 0, storeErr(err)
		}
		ids = ids[:0]
		for _, a := range accounts {
			ids = append(ids, a.ID)
		}
	} else if _, err := c.cfg.Store.Account(ctx, account); err != nil {
		return 0, accountErr(err)
	}
	released := 0
	for _, id := range ids {
		n, err := c.cfg.Store.ReleaseHeld(ctx, id)
		if err != nil {
			return released, storeErr(err)
		}
		if n > 0 {
			released += n
			c.sendNow(ctx, id)
		}
	}
	return released, nil
}

// sendNow runs the account's queue before it returns, or, with no syncer for it (before Start),
// cues it as Changed does.
func (c *Coordinator) sendNow(ctx context.Context, id model.AccountID) {
	c.mu.Lock()
	e, ok := c.entries[id]
	running := c.run != nil && c.run.Err() == nil
	c.mu.Unlock()
	if !ok || !running {
		c.Changed(id)
		return
	}
	c.sendQueue(ctx, id, e.syncer)
}

// DiscardSend takes a queued send out of the queue: its draft stays in Drafts, not sent.
func (c *Coordinator) DiscardSend(ctx context.Context, id int64) error {
	ctx = ownersOwn(ctx)
	p, err := c.pendingAction(ctx, id)
	if err != nil {
		return err
	}
	if p.Action.Kind != model.ActionSend {
		return ErrNotASend
	}
	// A send a run has under way is too late to take back; held here, no run starts it meanwhile.
	lock := c.cfg.Locks.For(p.Account)
	if !lock.Claim(id) {
		return ErrNoSuchChange
	}
	defer lock.Unclaim(id)
	if err := c.cfg.Store.Complete(ctx, id); err != nil {
		return storeErr(err)
	}
	if row, err := c.cfg.Store.Message(ctx, p.Action.Message); err == nil {
		c.mailChanged(p.Account, Change{Folder: row.Folder, Changed: []model.MessageID{row.ID}})
	}
	return nil
}

// peopleScan is the most messages of each Sent and Inbox read for the people while the store has
// not filled its own (store.People).
const peopleScan = 2000

// People are those the owner knows from writing as account ("" for every account that is on):
// those its mail was exchanged with (recipients of its Sent mail, senders of its Inbox mail), the
// most messages first then by address (case ignored); then its contacts' addresses not among them,
// in the contacts' order. Another account's correspondents and contacts are never among them, nor
// an account's own address; a contact's name fills a correspondent's missing one. At most limit.
// The correspondents are the store's, kept on write; until they are filled, the newest mail of
// each Sent and Inbox is read for them. An account turned off on this device has none.
func (c *Coordinator) People(ctx context.Context, account model.AccountID, limit int) ([]model.Address, error) {
	limit = max(limit, 0)
	st := c.cfg.Store
	accounts, err := st.Accounts(ctx)
	if err != nil {
		return nil, storeErr(err)
	}
	off, err := st.OffAccounts(ctx)
	if err != nil {
		return nil, storeErr(err)
	}
	own, known := map[string]bool{}, map[model.AccountID]bool{}
	for _, a := range accounts {
		own[strings.ToLower(a.Email)] = true
		if !off[a.ID] && (account == "" || a.ID == account) {
			known[a.ID] = true
		}
	}
	type entry struct {
		address model.Address
		count   int
	}
	var ranked []*entry
	counts := map[string]*entry{}
	add := func(a model.Address, n int) {
		key := strings.ToLower(strings.TrimSpace(a.Email))
		if key == "" || own[key] {
			return
		}
		e := counts[key]
		if e == nil {
			e = &entry{address: a}
			counts[key] = e
		}
		if e.address.Name == "" && a.Name != "" {
			e.address = a
		}
		e.count += n
	}
	filled := true
	for _, a := range accounts {
		if !known[a.ID] {
			continue
		}
		kept, err := st.PeopleOf(ctx, a.ID, limit+len(own))
		if errors.Is(err, store.ErrNotFilled) {
			filled = false
			break
		}
		if err != nil {
			return nil, storeErr(err)
		}
		for _, p := range kept {
			add(p.Address, p.Sent+p.Received)
		}
	}
	if !filled {
		clear(counts)
		for _, a := range accounts {
			if !known[a.ID] {
				continue
			}
			folders, err := st.Folders(ctx, a.ID)
			if err != nil {
				return nil, storeErr(err)
			}
			for _, f := range folders {
				if f.Kind != model.FolderSent && f.Kind != model.FolderInbox {
					continue
				}
				listed, err := st.List(ctx, store.ListQuery{Folder: f.ID}, store.Cursor{}, peopleScan)
				if err != nil {
					return nil, storeErr(err)
				}
				for _, l := range listed {
					r := l.Row
					if f.Kind == model.FolderSent {
						for _, x := range slices.Concat(r.To, r.Cc) {
							add(x, 1)
						}
					} else {
						add(r.From, 1)
					}
				}
			}
		}
	}
	for _, e := range counts {
		ranked = append(ranked, e)
	}
	slices.SortFunc(ranked, func(a, b *entry) int {
		if a.count != b.count {
			return b.count - a.count
		}
		return cmp.Compare(strings.ToLower(a.address.Email), strings.ToLower(b.address.Email))
	})
	// A contact's name, in the contacts' order, fills a correspondent's missing one: only the
	// contacts of the correspondents' addresses are read.
	names := map[string]string{}
	contactName := func(ct model.Contact) string {
		// A name that is only an address (a card with none) counts as none.
		name := ct.Details.Name()
		if slices.ContainsFunc(ct.Details.Emails, func(e model.Labeled) bool { return strings.EqualFold(strings.TrimSpace(e.Value), name) }) {
			return ""
		}
		return name
	}
	addresses := make([]string, 0, min(len(ranked), limit))
	for _, e := range ranked[:min(len(ranked), limit)] {
		addresses = append(addresses, strings.TrimSpace(e.address.Email))
	}
	holding, err := st.ContactsHolding(ctx, addresses)
	if err != nil {
		return nil, storeErr(err)
	}
	for _, ct := range holding {
		if !known[ct.AccountID] {
			continue
		}
		for _, e := range ct.Details.Emails {
			if key := strings.ToLower(strings.TrimSpace(e.Value)); key != "" {
				if _, seen := names[key]; !seen {
					names[key] = contactName(ct)
				}
			}
		}
	}
	// Then the contacts' addresses not among them, in the contacts' order, as many as fill the list.
	listed := map[string]bool{}
	for _, e := range ranked {
		listed[strings.ToLower(e.address.Email)] = true
	}
	var fromContacts []model.Address
	var at store.ContactAt
	for more := true; more && len(ranked)+len(fromContacts) < limit; {
		var page []model.Contact
		page, at, more, err = st.ContactsAfter(ctx, nil, "", at, limit)
		if err != nil {
			return nil, storeErr(err)
		}
		for _, ct := range page {
			if !known[ct.AccountID] {
				continue
			}
			name := contactName(ct)
			for _, e := range ct.Details.Emails {
				address := strings.TrimSpace(e.Value)
				key := strings.ToLower(address)
				if key == "" || own[key] || listed[key] {
					continue
				}
				listed[key] = true
				fromContacts = append(fromContacts, model.Address{Name: name, Email: address})
			}
		}
	}
	out := make([]model.Address, 0, min(limit, len(ranked)+len(fromContacts)))
	seen := map[string]bool{}
	for _, e := range ranked {
		key := strings.ToLower(e.address.Email)
		if e.address.Name == "" {
			e.address.Name = names[key]
		}
		seen[key] = true
		out = append(out, e.address)
	}
	for _, p := range fromContacts {
		if key := strings.ToLower(p.Email); !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out[:min(limit, len(out))], nil
}
