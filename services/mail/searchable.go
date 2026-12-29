// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// What search finds (#237, store/searchable.go): a message on its way in, whose body a pass of
// fetching ahead brings, is searchable once its body is here; a message kept without its body on
// purpose is searchable by what is stored once the pass that would have fetched it settles it.
// The sync marks the rows it stores for fetching ahead (awaitingAhead), by the rule the store
// chooses bodies by (store.BodiesToFetch); the end of each pass settles the rest (settleWaiting).

// awaitingAhead is whether a row the sync stores in folder at now is one fetching ahead brings
// the body of: fetching ahead on, a folder kept up to date but Junk, Trash and Drafts, dated in the
// window and not over the largest message fetched ahead. nil when none is (a row is then
// searchable at once).
func awaitingAhead(ctx context.Context, st *store.Store, folder model.Folder, now time.Time) func(model.MessageRow) bool {
	if slices.Contains([]model.FolderKind{model.FolderJunk, model.FolderTrash, model.FolderDrafts}, folder.Kind) {
		return nil
	}
	settings, err := st.FetchAhead(ctx, folder.Account)
	if err != nil || !settings.On {
		return nil
	}
	if mode, err := st.FolderSyncMode(ctx, folder.ID); err != nil || mode != store.ModeKept {
		return nil
	}
	since, latest, most := now.Add(-syncWindow(ctx, st, folder.Account)), now.Add(store.DatedAhead), int64(settings.MessageMB)<<20
	return func(r model.MessageRow) bool {
		return r.UID > 0 && !r.Date.Before(since) && !r.Date.After(latest) && int64(r.Size) <= most
	}
}

// markAwaiting marks rows a sync stores in folder that fetching ahead brings the bodies of.
func markAwaiting(ctx context.Context, st *store.Store, folder model.Folder, now time.Time, rows []*model.MessageRow) {
	awaits := awaitingAhead(ctx, st, folder, now)
	if awaits == nil {
		return
	}
	for _, r := range rows {
		r.AwaitsBody = awaits(*r)
	}
}

// SettleSearch settles every account's messages waiting to be searchable, as the end of a pass of
// fetching ahead does (settlePass): those no pass would fetch, every one while fetching ahead is
// held off by the owner's settings.
func (c *Coordinator) SettleSearch(ctx context.Context) {
	accounts, err := c.cfg.Store.Accounts(ctx)
	if err != nil {
		return
	}
	now := c.cfg.Now()
	for _, a := range accounts {
		settings, ok := c.aheadNow(ctx, a.ID)
		since := now.Add(-syncWindow(ctx, c.cfg.Store, a.ID))
		c.settleWaiting(ctx, a, store.WaitingRule{Since: since, Now: now, CapMB: settings.MessageMB, All: !ok,
			Refused: c.refusedIDs(a.ID)})
	}
}

// waitingBodies is how many messages holding a body settleWaiting reads at a time.
const waitingBodies = 50

// settleWaiting settles, at the end of a pass of fetching ahead, the account's messages not in the
// search index: every one this pass would not fetch (older than since, too large, its copy's body
// held) or, when all (fetching ahead held off: by the owner's settings, the day's allowance, a
// server whose mail does not hold together), every one is indexed by what is stored; one holding
// its body (moved out of Junk) by its body's words, read as a body fetched ahead is; and Junk's
// entries are taken out.
func (c *Coordinator) settleWaiting(ctx context.Context, a model.Account, rule store.WaitingRule) {
	st := c.cfg.Store
	if err := st.IndexWaiting(ctx, a.ID, rule); err != nil {
		c.log.Info("search index", "account", string(a.ID), "code", asSync(storeErr(err)).Code())
		return
	}
	var last []model.MessageID
	for ctx.Err() == nil {
		ids, err := st.WaitingWithBodies(ctx, a.ID, waitingBodies)
		if err != nil || len(ids) == 0 || slices.Equal(ids, last) {
			return
		}
		last = ids
		texts := make([]store.IndexText, 0, len(ids))
		for _, id := range ids {
			// One whose body cannot be read (let go of meanwhile, not to be opened) is indexed by what
			// is stored, so none holds the others back.
			text := ""
			row, err := st.Message(ctx, id)
			if err == nil {
				if raw, err := st.Body(ctx, id); err == nil && raw != nil {
					facts, _ := c.cfg.Protections.aheadFacts(ctx, a, row, raw)
					text = facts.IndexText
				}
			}
			texts = append(texts, store.IndexText{ID: id, Text: text})
		}
		if err := st.IndexBodies(ctx, texts); err != nil {
			return
		}
	}
}
