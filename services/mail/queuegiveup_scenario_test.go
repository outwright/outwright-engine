// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestAChangeTheServerRefusesIsUndone is what becomes of an owner's change a server will not take:
// one refused for good is undone at once and the message put back where it was, with the changes
// queued behind it carried on from there; one put off is tried again and counted a spacing apart
// until its tries are used; one that failed for the sign-in or something here is never counted.
// The same over IMAP, Graph and JMAP.
func TestAChangeTheServerRefusesIsUndone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Later", "")
	for _, subject := range []string{"first", "second", "third", "fourth"} {
		h.imap.Deliver(msg{subject: subject, id: subject + "@example.org"}.bytes(), "INBOX")
	}
	var mu sync.Mutex
	var told []Change
	now := fixedNow
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return now }, Journal: h.journal, Changes: func(c Change) {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, c)
		}})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	inbox, trash := h.folder(model.FolderInbox).ID, h.folder(model.FolderTrash).ID
	must(t, s.SyncFolder(ctx(), inbox))
	byTitle := map[string]model.MessageRow{}
	for _, r := range h.rows(model.FolderInbox) {
		byTitle[r.Subject] = r
	}

	if !t.Run("a move refused for good puts the message back at its number, told and noted, and the change behind it goes on from there", func(t *testing.T) {
		first, second := byTitle["first"], byTitle["second"]
		h.imap.Refuse("MOVE", "Trash", "NO [CANNOT]", 0)
		h.enqueue(model.Move(first.ID, model.FolderTrash))
		h.enqueue(model.SetFlagged(first.ID, true))
		h.enqueue(model.Move(second.ID, model.FolderTrash))
		h.enqueue(model.Move(second.ID, model.FolderArchive))
		mu.Lock()
		told = nil
		mu.Unlock()
		_ = s.RunActions(ctx())
		h.noneLeft()
		back, held := h.message(first.ID)
		if !held || back.Folder != first.Folder || back.UID != first.UID {
			t.Fatalf("not back in the Inbox: %+v (held %v), was %+v", back, held, first)
		}
		var flagged, archived bool
		for _, m := range h.imap.Messages("INBOX") {
			flagged = flagged || slices.Contains(m.Flags, `\Flagged`)
		}
		archived = len(h.imap.Messages("Archive")) == 1
		if !flagged || !archived {
			t.Fatalf("the later changes did not reach the server: flagged %v, Archive holds %d", flagged, len(h.imap.Messages("Archive")))
		}
		mu.Lock()
		defer mu.Unlock()
		backTold := slices.ContainsFunc(told, func(c Change) bool { return c.Folder == inbox && slices.Contains(c.Added, first.ID) })
		goneTold := slices.ContainsFunc(told, func(c Change) bool { return c.Folder == trash && slices.Contains(c.Removed, first.ID) })
		if !backTold || !goneTold {
			t.Errorf("told %+v: want it removed from Trash and added to the Inbox", told)
		}
		h.journal.saidGivenUp(t, gaveUpNote)
	}) {
		return
	}

	if !t.Run("a move refused for now is counted once a spacing however often it runs, and undone at its last try", func(t *testing.T) {
		third := byTitle["third"]
		must(t, s.SyncFolders(ctx()))
		h.imap.Refuse("MOVE", "Later", "NO [OVERQUOTA]", 0)
		h.enqueue(model.MoveTo(third.ID, h.folderAt("Later").ID))
		for try := 1; try < maxAttempts; try++ {
			// Runs within one spacing count once.
			for range 3 {
				_ = s.RunActions(ctx())
			}
			if r, _ := h.message(third.ID); len(h.pending()) != 1 || r.Folder != h.folderAt("Later").ID {
				t.Fatalf("try %d: undone early (%d queued, in %d)", try, len(h.pending()), r.Folder)
			}
			now = now.Add(2 * time.Minute)
		}
		_ = s.RunActions(ctx())
		h.noneLeft()
		if r, _ := h.message(third.ID); r.Folder != inbox {
			t.Fatalf("not back in the Inbox after its tries: in %d", r.Folder)
		}
	}) {
		return
	}

	if !t.Run("a change that failed for the sign-in or here counts for nothing, however often it is tried", func(t *testing.T) {
		h.enqueue(model.SetFlagged(byTitle["fourth"].ID, true))
		p := h.pending()[0]
		for name, failed := range map[string]error{
			"jmap 401": jmapErr(jmap.ErrAuth), "graph 401": graphErr(graph.ErrUnauthorized),
			"the store": storeErr(errors.New("disk I/O error")), "the keychain": &SyncError{Kind: KindSecrets},
		} {
			for try := range 2 * maxAttempts {
				r, err := newRunner(ctx(), s.host(), h.account, fixedNow.Add(time.Duration(try)*time.Hour), func() bool { return true })
				must(t, err)
				if _, err := r.failChange(p, failed); err != nil {
					t.Fatal(err)
				}
				if len(h.pending()) != 1 {
					t.Fatalf("%s, try %d: the change was given up", name, try)
				}
			}
		}
		must(t, s.RunActions(ctx()))
		h.noneLeft()
	}) {
		return
	}

	if !t.Run("a flag or a delete refused for good is undone, and a delete in Trash brings its message back", func(t *testing.T) {
		h.imap.Deliver(msg{subject: "old", id: "old@example.org"}.bytes(), "Trash")
		must(t, s.SyncFolder(ctx(), trash))
		var old model.MessageRow
		for _, r := range h.rows(model.FolderTrash) {
			if r.Subject == "old" {
				old = r
			}
		}
		fourth := byTitle["fourth"]
		h.imap.RefuseStores()
		h.enqueue(model.SetFlagged(fourth.ID, false))
		h.enqueue(model.Delete(old.ID))
		_ = s.RunActions(ctx())
		h.noneLeft()
		if r, _ := h.message(fourth.ID); !r.IsFlagged {
			t.Error("unflagged here though the server refused it")
		}
		must(t, s.SyncFolder(ctx(), trash))
		if !slices.Contains(subjects(h.rows(model.FolderTrash)), "old") {
			t.Fatalf("Trash holds %v", subjects(h.rows(model.FolderTrash)))
		}
	}) {
		return
	}

	if !t.Run("a refused change never keeps the watch from idling", func(t *testing.T) {
		w := newHarness(t)
		w.imap.Deliver(mail("a"), "INBOX")
		w.imap.Deliver(mail("b"), "INBOX")
		c, r := w.coordinator()
		asked := noBackoff(c)
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		rows := w.rowsIn(w.folderOf(w.account.ID, model.FolderInbox).ID)
		// One refused for now (kept queued), one for good (undone).
		w.imap.Refuse("MOVE", "Trash", "NO [OVERQUOTA]", 0)
		w.enqueue(model.Move(rows[0].ID, model.FolderTrash))
		w.imap.RefuseStores()
		w.enqueue(model.SetFlagged(rows[1].ID, true))
		w.start(c)
		w.idling()
		wait.Until(t, "the account synced", func() bool {
			states := r.stateList()
			return len(states) > 0 && strings.HasPrefix(states[len(states)-1], StateSynced+":") && c.LastError(w.account.ID) == nil
		})
		if n := len(asked); n > 0 {
			t.Fatalf("the watch backed off %d times for a refused change", n)
		}
	}) {
		return
	}

	if !t.Run("over Graph a flag refused is undone, and a folder change put off is never given up but one that keeps failing is", func(t *testing.T) {
		g := newGraphMail(t)
		gnow := fixedNow
		gs := g.clocked(&gnow)
		gid, id := g.inboxMessage(gs, "Lunch")
		g.enqueue(model.SetFlagged(id, true))
		g.graph.FailNextWith(graphserver.Failure{Status: http.StatusForbidden, Code: "ErrorAccessDenied"})
		_ = gs.RunActions(ctx())
		g.noneQueued()
		if r, _ := g.harness.message(id); r.IsFlagged {
			t.Fatal("flagged here though Graph refused it")
		}
		if m, _ := g.graph.HeldMail(gid); m.Flagged {
			t.Fatal("flagged on Graph")
		}
		// A throttle, maintenance or a timeout is never given up: the change waits and goes once
		// Graph takes it.
		for _, status := range []int{503, 429, 408} {
			made := g.makeFolder("Receipts", nil)
			for run := range maxAttempts + 2 {
				for range lasting(status) {
					g.graph.FailNextWith(graphserver.Failure{Status: status})
				}
				_ = gs.RunActions(ctx())
				if len(g.pending()) != 1 {
					t.Fatalf("%d, run %d: given up", status, run)
				}
				gnow = gnow.Add(2 * time.Minute)
			}
			if _, err := g.store.Folder(ctx(), made.ID); err != nil {
				t.Fatalf("%d: the folder went: %v", status, err)
			}
			must(t, gs.RunActions(ctx()))
			g.noneQueued()
			must(t, g.store.DeleteFolder(ctx(), made.ID))
			must(t, gs.RunActions(ctx()))
		}
		// Another 5xx counts once an hour, a 403 a minute apart, and each is given up after its tries.
		g.makeFolder("Failing", nil)
		for run := range 6 * (maxAttempts - 1) {
			g.graph.FailNextWith(graphserver.Failure{Status: 500})
			_ = gs.RunActions(ctx())
			if len(g.pending()) != 1 {
				t.Fatalf("run %d: given up early", run)
			}
			gnow = gnow.Add(10 * time.Minute)
		}
		g.graph.FailNextWith(graphserver.Failure{Status: 500})
		must(t, gs.RunActions(ctx()))
		g.noneQueued()
		g.makeFolder("Forbidden", nil)
		for try := 1; try < maxAttempts; try++ {
			g.graph.FailNextWith(graphserver.Failure{Status: 403})
			_ = gs.RunActions(ctx())
			if len(g.pending()) != 1 {
				t.Fatalf("try %d: given up early", try)
			}
			gnow = gnow.Add(2 * time.Minute)
		}
		g.graph.FailNextWith(graphserver.Failure{Status: 403})
		must(t, gs.RunActions(ctx()))
		g.journal.saidGivenUp(t, folderGaveUpNote)
		g.noneQueued()
	}) {
		return
	}

	t.Run("over JMAP a flag refused is undone, and a folder change the server throttles is never given up", func(t *testing.T) {
		j := newJMAPMail(t)
		j.deliver("Inbox", msg{subject: "Lunch"}.bytes())
		jnow := fixedNow
		js := j.clocked(&jnow)
		must(t, js.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
		id := j.row(model.FolderInbox, "Lunch").ID
		j.srv.RefuseEmailUpdates("forbidden")
		j.enqueue(model.SetFlagged(id, true))
		_ = js.RunActions(ctx())
		j.noneLeft()
		if r, _ := j.message(id); r.IsFlagged {
			t.Fatal("flagged here though the server refused it")
		}
		made := j.makeFolder("Receipts", nil)
		j.srv.Refuse(http.StatusTooManyRequests)
		for run := range maxAttempts + 2 {
			_ = js.RunActions(ctx())
			if len(j.pending()) != 1 {
				t.Fatalf("run %d: given up", run)
			}
			jnow = jnow.Add(2 * time.Minute)
		}
		if _, err := j.store.Folder(ctx(), made.ID); err != nil {
			t.Fatalf("the folder went: %v", err)
		}
		j.srv.Refuse(0)
		must(t, js.RunActions(ctx()))
		var names []string
		for _, b := range j.srv.Mailboxes() {
			names = append(names, b.Name)
		}
		if !slices.Contains(names, "Receipts") {
			t.Fatalf("the server has %q", names)
		}
		j.noneLeft()
	})
}
