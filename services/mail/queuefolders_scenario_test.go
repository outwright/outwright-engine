// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// TestFolderChangesReachTheServer is the owner's folder changes over IMAP: made, renamed and
// deleted offline, shown at once, carried to the server in order with the mail changes behind
// them, and what the server refuses undone, put off or given up.
func TestFolderChangesReachTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	now := fixedNow
	told := &folderTold{}
	s := h.clockedSyncer(&now, told)
	inbox := h.folder(model.FolderInbox).ID
	run := func() { must(t, s.RunActions(ctx())) }
	has := func(path string) bool { return slices.Contains(h.serverPaths(), path) }
	folderOf := func(id model.FolderID) model.Folder {
		t.Helper()
		f, err := h.store.Folder(ctx(), id)
		must(t, err)
		return f
	}
	gone := func(id model.FolderID) bool {
		_, err := h.store.Folder(ctx(), id)
		return errors.Is(err, store.ErrNoSuchFolder)
	}
	refusals := func() []store.FolderRefusal {
		got, err := h.store.FolderRefusals(ctx(), h.account.ID)
		must(t, err)
		return got
	}
	// filed is a message in the Inbox, delivered and synced, its row.
	filed := func(subject string) model.MessageRow {
		t.Helper()
		h.imap.Deliver(msg{subject: subject, id: strings.ReplaceAll(subject, " ", "-") + "@example.org"}.bytes(), "INBOX")
		must(t, s.SyncFolder(ctx(), inbox))
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == subject {
				return r
			}
		}
		t.Fatalf("%s not synced", subject)
		return model.MessageRow{}
	}
	rename := func(id model.FolderID, name string) {
		t.Helper()
		_, err := h.store.RenameFolder(ctx(), id, name, name, nil, "")
		must(t, err)
	}
	refused := func(command, path, answer string) { h.imap.Refuse(command, path, answer, 0) }

	if !t.Run("a folder made offline reaches the server subscribed, its name encoded once, and is told", func(t *testing.T) {
		receipts := h.makeFolder("Receipts", nil)
		_, err := h.store.CreateFolder(ctx(), h.account.ID, "Ränta", "R&AOQ-nta", nil, "")
		must(t, err)
		run()
		if !has("Receipts") || !has("R&AOQ-nta") || !slices.Contains(h.imap.Subscribed(), "Receipts") {
			t.Fatalf("server %q, subscribed %q", h.serverPaths(), h.imap.Subscribed())
		}
		h.noneLeft()
		if !slices.Contains(told.changed(), receipts.ID) {
			t.Errorf("the made folder was not told: %v", told.changed())
		}
		// A refused SUBSCRIBE is no failure of the create.
		refused("SUBSCRIBE", "Plain", "NO")
		h.makeFolder("Plain", nil)
		run()
		if !has("Plain") {
			t.Errorf("server %q", h.serverPaths())
		}
	}) {
		return
	}

	if !t.Run("mail filed into a folder made offline, or into one renamed behind it, follows it there", func(t *testing.T) {
		row := filed("file me")
		box := h.makeFolder("Box", nil)
		h.enqueue(model.MoveTo(row.ID, box.ID))
		run()
		if len(h.imap.Messages("Box")) != 1 {
			t.Fatalf("the server's Box holds %d", len(h.imap.Messages("Box")))
		}
		// A move into a folder, the folder renamed, a flag after: all in one run.
		h.imap.AddFolder("Desk", "")
		must(t, s.SyncFolders(ctx()))
		desk := h.folderAt("Desk")
		row = filed("then flag me")
		h.enqueue(model.MoveTo(row.ID, desk.ID))
		rename(desk.ID, "Bench")
		h.enqueue(model.SetFlagged(row.ID, true))
		run()
		got := h.imap.Messages("Bench")
		if len(got) != 1 || !slices.Contains(got[0].Flags, `\Flagged`) || has("Desk") {
			t.Fatalf("the server's Bench: %+v, folders %q", got, h.serverPaths())
		}
		h.noneLeft()
	}) {
		return
	}

	if !t.Run("a folder list with changes queued shows them, and a folder under a changed one waits", func(t *testing.T) {
		listed := []model.Folder{folderAt(0, "INBOX", "", 1), folderAt(0, "Projects", "", 1), folderAt(0, "Projects/2026", "", 1),
			folderAt(0, "ProjectsOld", "", 1), folderAt(0, "Old", "", 1), folderAt(0, "Old/Deep", "", 1)}
		known := []model.Folder{folderAt(7, "Work", "", 5), folderAt(8, "Work/2026", "2026", 6)}
		queued := []model.Action{model.RenameFolder(7, "Projects", "Work"),
			model.DeleteFolder(3, []model.FolderPath{{ID: 3, Path: "Old"}}), model.CreateFolder(9)}
		var paths []string
		for _, f := range project(listed, append(known, folderAt(9, "Receipts", "", 0)), queued) {
			paths = append(paths, f.Path)
			if f.Path == "Work" && (f.UIDValidity != 5 || f.Name != "Work") {
				t.Errorf("the renamed folder lost what it was: %+v", f)
			}
		}
		if want := []string{"INBOX", "Work", "Work/2026", "ProjectsOld", "Receipts"}; !slices.Equal(paths, want) {
			t.Errorf("paths %q, want %q", paths, want)
		}
		if got := project(listed, nil, []model.Action{model.SetRead(4, true)}); len(got) != len(listed) {
			t.Errorf("a mark changed the list: %d of %d", len(got), len(listed))
		}
		if !waits(folderAt(9, "Receipts", "", 0), queued) || !waits(folderAt(8, "Work/2026", "", 1), queued) ||
			waits(folderAt(4, "Workshop", "", 1), queued) {
			t.Error("a folder waits for its own create or a rename above it, and for nothing beside")
		}
	}) {
		return
	}

	if !t.Run("a rename moves its subfolders and subscriptions, and syncs through while it waits", func(t *testing.T) {
		h.imap.AddFolder("Projects", "")
		h.imap.AddFolder("Projects/2026", "")
		h.imap.Deliver(mail("plans"), "Projects/2026")
		must(t, s.SyncFolders(ctx()))
		parent, child := h.folderAt("Projects"), h.folderAt("Projects/2026")
		must(t, s.SyncFolder(ctx(), child.ID))
		side := h.side("INBOX")
		must(t, side.Subscribe(ctx(), "Projects"))
		must(t, side.Subscribe(ctx(), "Projects/2026"))
		rename(parent.ID, "Work")
		// Two folder syncs while the rename waits: the server still lists the old paths.
		must(t, s.SyncFolders(ctx()))
		must(t, s.SyncFolders(ctx()))
		if folderOf(parent.ID).Path != "Work" || folderOf(child.ID).Path != "Work/2026" || len(h.rowsIn(child.ID)) != 1 {
			t.Fatalf("while it waits: %+v and %+v", folderOf(parent.ID), folderOf(child.ID))
		}
		run()
		must(t, s.SyncFolders(ctx()))
		must(t, s.SyncFolder(ctx(), child.ID))
		subscribed := h.imap.Subscribed()
		if !has("Work/2026") || has("Projects") || len(h.rowsIn(child.ID)) != 1 ||
			!slices.Contains(subscribed, "Work") || !slices.Contains(subscribed, "Work/2026") || slices.Contains(subscribed, "Projects/2026") {
			t.Fatalf("server %q, subscribed %q, the subfolder holds %d", h.serverPaths(), subscribed, len(h.rowsIn(child.ID)))
		}
	}) {
		return
	}

	if !t.Run("a folder deleted takes its subfolders, deepest first, listed or not", func(t *testing.T) {
		for _, p := range []string{"Old", "Old/Deep", "Old/Deep/Deeper", "Stale"} {
			h.imap.AddFolder(p, "")
		}
		must(t, s.SyncFolders(ctx()))
		// Another client makes a subfolder the daemon never listed.
		h.imap.AddFolder("Stale/Theirs", "")
		must(t, h.store.DeleteFolder(ctx(), h.folderAt("Old").ID))
		must(t, h.store.DeleteFolder(ctx(), h.folderAt("Stale").ID))
		run()
		for _, p := range h.serverPaths() {
			if strings.HasPrefix(p, "Old") || strings.HasPrefix(p, "Stale") {
				t.Fatalf("server %q", h.serverPaths())
			}
		}
		h.noneLeft()
	}) {
		return
	}

	if !t.Run("a rename the server already did, or one it refuses while the folder is selected, still ends right", func(t *testing.T) {
		h.imap.AddFolder("Done", "")
		h.imap.AddFolder("Selected", "")
		must(t, s.SyncFolders(ctx()))
		done, selected := h.folderAt("Done"), h.folderAt("Selected")
		rename(done.ID, "Finished")
		must(t, h.side("INBOX").Rename(ctx(), "Done", "Finished"))
		run()
		if !slices.Contains(h.imap.Subscribed(), "Finished") {
			t.Errorf("subscribed %q", h.imap.Subscribed())
		}
		h.imap.RefuseInUse()
		must(t, s.SyncFolder(ctx(), selected.ID))
		rename(selected.ID, "Chosen")
		run()
		if !has("Chosen") || has("Selected") {
			t.Fatalf("server %q", h.serverPaths())
		}
		// Leaving the folder by selecting the Inbox, which the server refuses, waits for the next
		// run, undone by nothing.
		h.imap.AddFolder("Parked", "")
		h.imap.WithholdUnselect()
		must(t, s.SyncFolders(ctx()))
		parked := h.folderAt("Parked")
		must(t, s.SyncFolder(ctx(), parked.ID))
		rename(parked.ID, "Shelf")
		h.imap.Refuse("SELECT", "INBOX", "NO", 1)
		_ = s.RunActions(ctx())
		if folderOf(parked.ID).Path != "Shelf" || len(h.pending()) != 1 {
			t.Fatalf("folder %+v, %d queued", folderOf(parked.ID), len(h.pending()))
		}
		run()
		if !has("Shelf") {
			t.Errorf("server %q", h.serverPaths())
		}
	}) {
		return
	}

	if !t.Run("a rename or delete the server refuses is undone, told, and kept for the owner", func(t *testing.T) {
		h.imap.AddFolder("Keep", "")
		h.imap.AddFolder("R&AOQ-nta2", "")
		must(t, s.SyncFolders(ctx()))
		keep, accent := h.folderAt("Keep"), h.folderAt("R&AOQ-nta2")
		refused("RENAME", "Keep", "NO")
		rename(keep.ID, "Lose")
		before := len(told.changed())
		_ = s.RunActions(ctx())
		h.journal.saidGivenUp(t, folderGaveUpNote)
		if f := folderOf(keep.ID); f.Path != "Keep" || f.Name != "Keep" || len(h.pending()) != 0 {
			t.Fatalf("folder %+v, %d queued", f, len(h.pending()))
		}
		if len(told.changed()) == before || !slices.Contains(told.changed()[before:], keep.ID) {
			t.Errorf("the undone rename was not told")
		}
		var named []string
		for _, r := range refusals() {
			if r.Account != h.account.ID || r.GaveUp {
				t.Errorf("refusal %+v", r)
			}
			named = append(named, r.Name)
		}
		if !slices.Contains(named, "Lose") {
			t.Errorf("refusals %v, the owner's name for it is missing", named)
		}
		// A delete refused brings the folder back under its own name, decoded.
		must(t, h.store.DeleteFolder(ctx(), accent.ID))
		refused("DELETE", "R&AOQ-nta2", "NO")
		_ = s.RunActions(ctx())
		if back := folderOf(accent.ID); back.Path != "R&AOQ-nta2" || back.Name != "R&AOQ-nta2" && back.Name != "Ränta2" {
			t.Fatalf("restored %+v", back)
		}
	}) {
		return
	}

	if !t.Run("a create the server refuses returns the mail filed into it, and takes the folders under it along", func(t *testing.T) {
		row := filed("file me elsewhere")
		box := h.makeFolder("Refused", nil)
		year := h.makeFolder("2026", &box.ID)
		h.enqueue(model.MoveTo(row.ID, box.ID))
		refused("CREATE", "Refused", "NO")
		run()
		h.journal.saidGivenUp(t, folderGaveUpNote)
		if back, ok := h.message(row.ID); !ok || back.Folder != inbox {
			t.Fatalf("the message: %+v %v", back, ok)
		}
		for _, id := range []model.FolderID{box.ID, year.ID} {
			if !gone(id) {
				t.Errorf("folder %d stays", id)
			}
		}
		if has("Refused") || has("Refused/2026") || len(h.pending()) != 0 {
			t.Errorf("server %q, %d queued", h.serverPaths(), len(h.pending()))
		}
		if !slices.ContainsFunc(refusals(), func(r store.FolderRefusal) bool { return r.Name == "Refused" }) {
			t.Errorf("refusals %+v", refusals())
		}
		// The run stopped after the refusal and before the folder under it: next run still
		// refuses it, and never makes it under a parent the server lacks.
		base := h.makeFolder("Stopped", nil)
		h.makeFolder("2027", &base.ID)
		queued := h.pending()
		must(t, h.store.UndoFolderCreate(ctx(), base.ID, queued[0].ID,
			&store.FolderRefusal{Change: queued[0].ID, Account: h.account.ID, Name: "Stopped"}))
		_ = s.RunActions(ctx())
		if has("Stopped") || has("Stopped/2027") || len(h.pending()) != 0 {
			t.Errorf("server %q, %d queued", h.serverPaths(), len(h.pending()))
		}
	}) {
		return
	}

	if !t.Run("a change the server keeps putting off is never given up, and the changes behind it wait", func(t *testing.T) {
		for _, code := range []string{"UNAVAILABLE", "LIMIT", "INUSE"} {
			name := "Put" + code
			box := h.makeFolder(name, nil)
			h.imap.Refuse("CREATE", name, "NO ["+code+"]", (maxAttempts+2)*lastingNo)
			for run := range maxAttempts + 2 {
				_ = s.RunActions(ctx())
				if len(h.pending()) != 1 {
					t.Fatalf("%s, run %d: given up", code, run)
				}
				now = now.Add(2 * time.Minute)
			}
			if gone(box.ID) {
				t.Fatalf("%s: the folder went", code)
			}
			run()
			if !has(name) || len(h.pending()) != 0 {
				t.Fatalf("%s: server %q, %d queued", code, h.serverPaths(), len(h.pending()))
			}
		}
		// A change made behind one put off waits for it, and they reach the server in order.
		h.makeFolder("First", nil)
		h.makeFolder("Second", nil)
		h.imap.Refuse("CREATE", "First", "NO [UNAVAILABLE]", lastingNo)
		_ = s.RunActions(ctx())
		if has("First") || has("Second") || len(h.pending()) != 2 {
			t.Fatalf("after the first run: server %q, %d queued", h.serverPaths(), len(h.pending()))
		}
		run()
		if !has("First") || !has("Second") {
			t.Fatalf("after the second run: server %q", h.serverPaths())
		}
	}) {
		return
	}

	if !t.Run("a change that keeps failing counts hourly or a minute apart and is given up after its tries", func(t *testing.T) {
		// A failure that may be lasting (SERVERBUG) counts once an hour: tried every ten minutes,
		// it is given up at the last count.
		box := h.makeFolder("Failing", nil)
		refused("CREATE", "Failing", "NO [SERVERBUG]")
		for run := range 6 * (maxAttempts - 1) {
			_ = s.RunActions(ctx())
			if len(h.pending()) != 1 {
				t.Fatalf("run %d: given up early", run)
			}
			now = now.Add(10 * time.Minute)
		}
		_ = s.RunActions(ctx())
		if !gone(box.ID) || len(h.pending()) != 0 {
			t.Fatalf("never given up: gone %v, %d queued", gone(box.ID), len(h.pending()))
		}
		if !slices.ContainsFunc(refusals(), func(r store.FolderRefusal) bool { return r.Name == "Failing" && r.GaveUp }) {
			t.Errorf("refusals %+v, want Failing given up", refusals())
		}
		// A NO for now that does not ask to wait keeps a rename's tries, a minute apart.
		h.imap.AddFolder("Quota", "")
		must(t, s.SyncFolders(ctx()))
		quota := h.folderAt("Quota")
		refused("RENAME", "Quota", "NO [OVERQUOTA]")
		rename(quota.ID, "Roomy")
		for try := 1; try < maxAttempts; try++ {
			_ = s.RunActions(ctx())
			if f := folderOf(quota.ID); f.Path != "Roomy" || len(h.pending()) != 1 {
				t.Fatalf("try %d: undone early: %+v", try, f)
			}
			now = now.Add(2 * time.Minute)
		}
		_ = s.RunActions(ctx())
		if f := folderOf(quota.ID); f.Path != "Quota" || len(h.pending()) != 0 {
			t.Fatalf("not undone after its tries: %+v", f)
		}
		// A delete waiting for an earlier change to mail in its folder is no failure of the
		// server's: its tries count a minute apart and it is given up after them.
		h.imap.AddFolder("Waiting", "")
		h.imap.Deliver(mail("keep me"), "Waiting")
		must(t, s.SyncFolders(ctx()))
		waiting := h.folderAt("Waiting")
		must(t, s.SyncFolder(ctx(), waiting.ID))
		h.imap.Refuse("SELECT", "Waiting", "NO [UNAVAILABLE]", 0)
		h.enqueue(model.MoveTo(h.rowsIn(waiting.ID)[0].ID, inbox))
		must(t, h.store.DeleteFolder(ctx(), waiting.ID))
		for try := 1; try < maxAttempts; try++ {
			_ = s.RunActions(ctx())
			if len(h.pending()) != 2 {
				t.Fatalf("try %d: given up early", try)
			}
			now = now.Add(2 * time.Minute)
		}
		_ = s.RunActions(ctx())
		if _, err := h.store.Folder(ctx(), waiting.ID); err != nil || len(h.pending()) != 1 {
			t.Fatalf("the delete never given up: %v, %d queued", err, len(h.pending()))
		}
	}) {
		return
	}

	if !t.Run("a folder delete behind a move given up is refused, never done with the message in it", func(t *testing.T) {
		h.imap.AddFolder("Heavy", "")
		h.imap.Deliver(msg{subject: "stay with me"}.bytes(), "Heavy")
		h.keepUpToDate("Heavy")
		c, _ := h.coordinator()
		c.RefreshAll(ctx())
		heavy := h.folderAt("Heavy")
		row := h.rowsIn(heavy.ID)[0]
		_, err := c.Queue().Do(ctx(), model.MoveTo(row.ID, inbox))
		must(t, err)
		// The server numbers the folder anew: without a Message-ID the move can't find its message.
		h.imap.Renumber("Heavy", 99)
		queue := func() { _ = c.Queue().Run(ctx(), h.account.ID) }
		queue()
		queue()
		must(t, c.DeleteFolder(ctx(), heavy.ID))
		for range maxAttempts {
			queue()
		}
		if gone(heavy.ID) || !has("Heavy") || len(h.imap.Messages("Heavy")) != 1 {
			t.Fatalf("the folder or its message went: server %q", h.serverPaths())
		}
	}) {
		return
	}

	t.Run("servers that keep folders under the Inbox, or under a namespace, get new top folders there", func(t *testing.T) {
		under := newHarness(t, harnessOptions{bare: true})
		under.imap.KeepFoldersUnderInbox(true)
		uc, _ := under.coordinator()
		uc.RefreshAll(ctx())
		// Offline too, once synced: the namespace is known from the server's listing.
		under.imap.StopAnswering()
		made, err := uc.CreateFolder(ctx(), under.account.ID, "Receipts", nil)
		must(t, err)
		if made.Path != "INBOX.Receipts" {
			t.Fatalf("made at %q", made.Path)
		}
		// A top folder under the namespace is made though the namespace is no folder held.
		must(t, h.store.SetAccountSetting(ctx(), h.account.ID, store.SettingFolderPrefix, `"Personal/"`))
		personal, err := h.store.CreateFolder(ctx(), h.account.ID, "Box", "Box", nil, "Personal/")
		must(t, err)
		if !strings.HasPrefix(personal.Path, "Personal/") {
			t.Fatalf("made at %q", personal.Path)
		}
		_ = s.RunActions(ctx())
		if !has("Personal/Box") {
			t.Errorf("server %q", h.serverPaths())
		}
	})
}
