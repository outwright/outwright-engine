// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// oweRest keeps the rest of an owner's change as owed (store.Rest) before the change answers, and
// pays it in the background (payRest): a pause or the engine's end leaves it owed, and the next run
// pays it (payOwed). A rest the store could not keep is paid all the same, only not kept.
func (c *Coordinator) oweRest(ctx context.Context, r store.Rest) {
	id, err := c.cfg.Store.OweRest(ownersOwn(context.WithoutCancel(ctx)), r)
	if err != nil {
		c.log.Info("owe rest", "kind", string(r.Kind), "code", asSync(storeErr(err)).Code())
	}
	r.ID = id
	c.payRest(context.WithoutCancel(ctx), r)
}

// payOwed pays every rest owed, as a run begins.
func (c *Coordinator) payOwed(run context.Context) {
	owed, err := c.cfg.Store.OwedRests(run)
	if err != nil {
		c.log.Info("owed rests", "code", asSync(storeErr(err)).Code())
		return
	}
	for _, r := range owed {
		c.payRest(store.OwnerFirst(context.WithoutCancel(run)), r)
	}
}

// payRest pays the rest r in the background, as the owners' rest (after the owner's next change,
// before the background's), under base's values: the coordinator's own work, which Pause and Stop
// end between two groups and wait for. Once done it is forgotten as owed; cut short, it stays owed
// for the next run. A rest already being paid, or one asked for while Stop or a Pause waits, waits.
func (c *Coordinator) payRest(base context.Context, r store.Rest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.mayBegin() || (r.ID != 0 && c.owing[r.ID]) {
		return
	}
	if r.ID != 0 {
		c.owing[r.ID] = true
	}
	rest, cancel := context.WithCancel(store.OwnersRest(base))
	ends := []context.Context{c.stopped}
	if c.run != nil {
		ends = append(ends, c.run)
	}
	// Under c.mu: the goroutine that ends the coordinator takes it last, so this never adds to a
	// WaitGroup already waited out.
	c.wg.Go(func() {
		defer cancel()
		for _, end := range ends {
			defer context.AfterFunc(end, cancel)()
		}
		defer func() {
			c.mu.Lock()
			delete(c.owing, r.ID)
			c.mu.Unlock()
		}()
		err := c.pay(rest, r)
		if err == nil && r.ID != 0 {
			err = storeErr(c.cfg.Store.RestPaid(rest, r.ID))
		}
		if err != nil && rest.Err() == nil {
			c.log.Info("owed rest", "kind", string(r.Kind), "code", asSync(err).Code())
		}
	})
}

// pay does the rest r.
func (c *Coordinator) pay(ctx context.Context, r store.Rest) error {
	switch r.Kind {
	case store.RestRead:
		return c.markRestRead(ctx, r.Folder, r.Held)
	case store.RestSort:
		return storeErr(c.cfg.Store.SortRest(ctx, r.Sender, r.Class, c.focusTold))
	}
	// A kind this engine does not know (kept by a newer one) is forgotten.
	return nil
}

// markRestRead marks read the unread messages of folder (0: every Inbox) held when mark all read
// answered (an id up to held), page after page, each in groups.
func (c *Coordinator) markRestRead(ctx context.Context, folder model.FolderID, held model.MessageID) error {
	below := held + 1
	for {
		ids, err := c.cfg.Store.UnreadHeld(ctx, folder, below, restRead)
		if err != nil {
			return storeErr(err)
		}
		if len(ids) == 0 {
			return nil
		}
		rest := make([]model.Action, len(ids))
		for i, id := range ids {
			rest[i] = model.SetRead(id, true)
		}
		if err := c.Queue().doInGroups(ctx, rest); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		below = ids[len(ids)-1]
	}
}

// restRead is how many messages one page of mark all read's rest reads.
const restRead = 10_000
