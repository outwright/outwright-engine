// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// The attention items the journal gives (accounts.AttentionSource).
const (
	// AttentionMail is the account's newest mail sync, failed: Code its failure.
	AttentionMail = "mail.failed"
	// AttentionSend is the account's newest send, failed: refused for good (FailureRefused, the
	// message back in Drafts), or to be tried again while a send tried waits in the queue.
	AttentionSend = "send.failed"
)

// seedPage is how many entries a page of the store's journal holds while it is read for the
// newest of each account.
const seedPage = 500

// maxPending is the most of an account's queue read to find a send tried and waiting.
const maxPending = 1000

// Attention is what the account's newest mail sync and send say needs the owner's attention:
// the mail sync's failure, and the send's when it was refused for good, or is to be tried again
// while a send tried waits in the queue. Read from what the journal keeps of each account's
// newest entries, and the account's queue only for a send to be tried again; nothing is asked of
// a server.
func (j *Journal) Attention(ctx context.Context, account model.AccountID) ([]model.AttentionItem, error) {
	if err := j.seed(ctx); err != nil {
		return nil, err
	}
	j.mu.Lock()
	mail, hasMail := j.newest[noteKey{account: account, area: AreaMail}]
	send, hasSend := j.newest[noteKey{account: account, area: AreaSend}]
	j.mu.Unlock()
	var items []model.AttentionItem
	if hasMail && mail.Code != "" {
		items = append(items, model.AttentionItem{ID: AttentionMail, Code: mail.Code, Class: mail.Class})
	}
	if !hasSend || send.Code == "" {
		return items, nil
	}
	if send.Class != model.FailureRefused {
		waiting, err := j.sendWaiting(ctx, account)
		if err != nil {
			return nil, err
		}
		if !waiting {
			return items, nil
		}
	}
	return append(items, model.AttentionItem{ID: AttentionSend, Code: send.Code, Class: send.Class}), nil
}

// sendWaiting is whether a send of the account that was tried waits in its queue.
func (j *Journal) sendWaiting(ctx context.Context, account model.AccountID) (bool, error) {
	if j.cfg.Store == nil {
		return false, nil
	}
	list, err := j.cfg.Store.Pending(ctx, account, maxPending)
	if err != nil {
		return false, err
	}
	for _, p := range list {
		if p.Action.Kind == model.ActionSend && p.Attempts > 0 {
			return true, nil
		}
	}
	return false, nil
}

// seed reads, once, each account's newest mail sync and send from the store's journal, for those
// noted before this journal began: an entry noted since is newer, and stays.
func (j *Journal) seed(ctx context.Context) error {
	j.mu.Lock()
	seeded := j.seeded
	j.mu.Unlock()
	if seeded {
		return nil
	}
	found := map[noteKey]Entry{}
	var before int64
	for read := 0; read < j.maxEntries(); read += seedPage {
		page, err := j.Entries(ctx, before, seedPage)
		if err != nil {
			return err
		}
		for _, e := range page {
			key := noteKey{account: e.Account, area: e.Area}
			if _, ok := found[key]; !ok && (e.Area == AreaMail || e.Area == AreaSend) {
				found[key] = e
			}
		}
		if len(page) < seedPage {
			break
		}
		before = page[len(page)-1].ID
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.seeded {
		return nil
	}
	for key, e := range found {
		if _, ok := j.newest[key]; !ok {
			j.newest[key] = e
		}
	}
	j.seeded = true
	return nil
}
