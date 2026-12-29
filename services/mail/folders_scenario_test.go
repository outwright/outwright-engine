// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"maps"
	"net"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// foldersEvent is one Folders told.
type foldersEvent struct {
	account                 model.AccountID
	added, changed, removed []model.FolderID
}

func (r *recorder) Folders(account model.AccountID, added, changed, removed []model.FolderID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.folders = append(r.folders, foldersEvent{account: account, added: added, changed: changed, removed: removed})
}

func (r *recorder) foldersTold() []foldersEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.folders)
}

// sameIDs is whether a and b hold the same ids, in any order.
func sameIDs(a, b []model.FolderID) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// shownPathSeeds are FuzzShownPath's seeds.
func shownPathSeeds(_ testing.TB, add func(path string, delimiter string)) {
	add("R&AOQ-nta/2026", "/")
	add("&", ".")
	add("", "")
}

func checkShownPath(t *testing.T, path string, delimiter string) {
	folder := model.Folder{Path: path, Delimiter: delimiter}
	_ = ShownPath(folder)
	_, _ = ParentOf(folder, []model.Folder{folder})
	_ = lastPart(path, delimiter)
}

// TestAnAccountsFolders is the folder list the owner sees and edits through the coordinator: what
// the server gains, changes and loses is told once, an edit is made here at once with every folder
// it moved told, what deleting takes is counted, a refusal is kept until the owner has seen it,
// and a new top folder goes where the server keeps them.
func TestAnAccountsFolders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	told := func(since int) []foldersEvent { return r.foldersTold()[since:] }
	refresh := func() []foldersEvent {
		before := len(r.foldersTold())
		c.RefreshAll(ctx())
		return told(before)
	}

	if !t.Run("a folder the server gained is told added once, and a list that did not change tells nothing", func(t *testing.T) {
		h.imap.AddFolder("Projects", "")
		got := refresh()
		if len(got) != 1 || !slices.Equal(got[0].added, []model.FolderID{h.folderAt("Projects").ID}) ||
			len(got[0].changed)+len(got[0].removed) != 0 || got[0].account != h.account.ID {
			t.Fatalf("told %+v", got)
		}
		if got := refresh(); len(got) != 0 {
			t.Fatalf("an unchanged list told %+v", got)
		}
	}) {
		return
	}

	if !t.Run("a folder whose use changed keeps its id and takes the place of the one made here", func(t *testing.T) {
		h.imap.AddFolder("Box", "")
		refresh()
		box, made := h.folderAt("Box").ID, h.folder(model.FolderArchive).ID
		h.imap.AddFolder("Box", `\Archive`)
		got := refresh()
		if len(got) != 1 || !slices.Equal(got[0].changed, []model.FolderID{box}) || len(got[0].added) != 0 ||
			!slices.Equal(got[0].removed, []model.FolderID{made}) {
			t.Fatalf("told %+v (Box %d, the made Archive %d)", got, box, made)
		}
	}) {
		return
	}

	if !t.Run("a folder the server no longer lists is told removed", func(t *testing.T) {
		h.imap.AddFolder("Gone", "")
		refresh()
		gone := h.folderAt("Gone").ID
		h.imap.LeaveOutOfList("Gone")
		got := refresh()
		if len(got) != 1 || !slices.Equal(got[0].removed, []model.FolderID{gone}) || len(got[0].added)+len(got[0].changed) != 0 {
			t.Fatalf("told %+v", got)
		}
	}) {
		return
	}

	if !t.Run("a rename and a move take the subfolders along, queue behind each other and reach the server", func(t *testing.T) {
		h.imap.AddFolder("Work", "")
		h.imap.AddFolder("Work/2026", "")
		h.imap.AddFolder("Parking", "")
		refresh()
		work, year, parking := h.folderAt("Work"), h.folderAt("Work/2026"), h.folderAt("Parking")
		before := len(r.foldersTold())
		renamed, err := c.RenameFolder(ctx(), work.ID, "Jobs")
		must(t, err)
		if renamed.ID != work.ID || renamed.Path != "Jobs" {
			t.Fatalf("renamed %+v", renamed)
		}
		got := told(before)
		if len(got) != 1 || !sameIDs(got[0].changed, []model.FolderID{work.ID, year.ID}) {
			t.Fatalf("told %+v", got)
		}
		if f, err := h.store.Folder(ctx(), year.ID); err != nil || f.Path != "Jobs/2026" {
			t.Fatalf("the subfolder %+v, %v", f, err)
		}
		// A second change queues behind the first, which still waits for the server.
		moved, err := c.MoveFolder(ctx(), work.ID, &parking.ID)
		must(t, err)
		if moved.Name != "Jobs" || moved.Path != "Parking/Jobs" {
			t.Fatalf("moved %+v", moved)
		}
		accounts, refused, err := c.FolderChanges(ctx(), "")
		must(t, err)
		if !slices.Equal(accounts, []model.AccountID{h.account.ID}) || len(refused) != 0 {
			t.Fatalf("changes waiting %v, refused %v", accounts, refused)
		}
		c.RefreshAll(ctx())
		if accounts, _, err := c.FolderChanges(ctx(), ""); err != nil || len(accounts) != 0 {
			t.Fatalf("still waiting after a refresh: %v, %v", accounts, err)
		}
		if got := h.serverPaths(); !slices.Contains(got, "Parking/Jobs/2026") || slices.Contains(got, "Work") {
			t.Fatalf("server %q", got)
		}
		top, err := c.MoveFolder(ctx(), work.ID, nil)
		must(t, err)
		if top.Path != "Jobs" {
			t.Fatalf("moved to the top %+v", top)
		}
	}) {
		return
	}

	if !t.Run("a change the store refuses is told as its kind", func(t *testing.T) {
		h.imap.AddFolder("Home", "")
		refresh()
		jobs := h.folderAt("Jobs")
		for _, k := range []struct {
			what string
			got  error
			want error
		}{
			{"a name taken", second(c.RenameFolder(ctx(), jobs.ID, "Home")), ErrFolderTaken},
			{"the Inbox", second(c.RenameFolder(ctx(), h.folder(model.FolderInbox).ID, "Post")), ErrFolderProtected},
			{"no such folder renamed", second(c.RenameFolder(ctx(), 99999, "X")), ErrNoSuchFolder},
			{"no such folder moved", second(c.MoveFolder(ctx(), 99999, nil)), ErrNoSuchFolder},
			{"no such folder deleted", c.DeleteFolder(ctx(), 99999), ErrNoSuchFolder},
			{"no such folder counted", second(c.FolderDeletion(ctx(), 99999)), ErrNoSuchFolder},
			{"a blank name", second(c.CreateFolder(ctx(), h.account.ID, "  ", nil)), ErrFolderName},
		} {
			if !errors.Is(k.got, k.want) {
				t.Errorf("%s: %v, want %v", k.what, k.got, k.want)
			}
		}
	}) {
		return
	}

	if !t.Run("what deleting a folder takes is counted, held and on the server, and the folders go", func(t *testing.T) {
		h.imap.AddFolder("Old", "")
		h.imap.AddFolder("Old/Deep", "")
		h.imap.AddFolder("Older", "")
		h.imap.Deliver(mail("one"), "Old")
		h.imap.Deliver(mail("two"), "Old/Deep")
		h.imap.Deliver(mail("three"), "Old/Deep")
		h.imap.Deliver(mail("elsewhere"), "Older")
		refresh()
		for _, p := range []string{"Old", "Old/Deep", "Older"} {
			must(t, h.store.SetFolderSyncMode(ctx(), h.folderAt(p).ID, store.ModeKept))
		}
		c.RefreshAll(ctx())
		old, deep := h.folderAt("Old"), h.folderAt("Old/Deep")
		d, err := c.FolderDeletion(ctx(), old.ID)
		must(t, err)
		want := []model.FolderPath{{ID: old.ID, Path: "Old"}, {ID: deep.ID, Path: "Old/Deep"}}
		if !slices.Equal(d.Folders, want) || d.Held != 3 || !d.Counted || d.Server != 3 {
			t.Fatalf("deletion %+v", d)
		}
		again, err := c.FolderDeletion(ctx(), old.ID)
		must(t, err)
		if !again.Same(d) || !d.Same(Deletion{Folders: want, Held: 3}) {
			t.Fatalf("the same deletion differs: %+v", again)
		}
		h.imap.Deliver(mail("four"), "Old/Deep")
		later, err := c.FolderDeletion(ctx(), old.ID)
		must(t, err)
		if later.Same(d) || later.Server != 4 {
			t.Fatalf("mail came on the server, still the same: %+v", later)
		}
		if (Deletion{Folders: want, Held: 3}).Same(d) {
			t.Error("a deletion not counted matches one counted")
		}
		must(t, c.DeleteFolder(ctx(), old.ID))
		for _, id := range []model.FolderID{old.ID, deep.ID} {
			if _, err := h.store.Folder(ctx(), id); !errors.Is(err, store.ErrNoSuchFolder) {
				t.Errorf("folder %d left: %v", id, err)
			}
		}
	}) {
		return
	}

	if !t.Run("a refusal of the server is kept until the owner has seen it, then dismissed once", func(t *testing.T) {
		h.imap.AddFolder("Stuck", "")
		refresh()
		h.imap.Refuse("RENAME", "Stuck", "NO", 0)
		_, err := c.RenameFolder(ctx(), h.folderAt("Stuck").ID, "Free")
		must(t, err)
		c.RefreshAll(ctx())
		waiting, refused, err := c.FolderChanges(ctx(), h.account.ID)
		must(t, err)
		if len(waiting) != 0 || len(refused) != 1 || refused[0].Account != h.account.ID {
			t.Fatalf("waiting %v, refused %+v", waiting, refused)
		}
		must(t, c.DismissFolderRefusal(ctx(), refused[0].Change))
		if err := c.DismissFolderRefusal(ctx(), refused[0].Change); !errors.Is(err, ErrNoSuchRefusal) {
			t.Fatalf("dismissed twice: %v", err)
		}
		if _, refused, _ := c.FolderChanges(ctx(), ""); len(refused) != 0 {
			t.Fatalf("still refused %+v", refused)
		}
	}) {
		return
	}

	if !t.Run("a path is shown decoded and its parent found among the folders", func(t *testing.T) {
		f := model.Folder{ID: 3, Path: "R&AOQ-nta/2026", Delimiter: "/"}
		if got := ShownPath(f); got != "Ränta/2026" {
			t.Errorf("shown %q", got)
		}
		if got := ShownPath(model.Folder{Path: "R&AOQ-nta"}); got != "Ränta" {
			t.Errorf("shown without a delimiter %q", got)
		}
		if got := ShownPath(model.Folder{Path: "&bad", Delimiter: "/"}); got != "&bad" {
			t.Errorf("a part that is no modified UTF-7 %q", got)
		}
		all := []model.Folder{{ID: 1, Path: "R&AOQ-nta", Delimiter: "/"}, f}
		if id, ok := ParentOf(f, all); !ok || id != 1 {
			t.Errorf("parent %d, %v", id, ok)
		}
		for _, orphan := range []model.Folder{{Path: "Top", Delimiter: "/"}, {Path: "/Lead", Delimiter: "/"},
			{Path: "Gone/Child", Delimiter: "/"}, {Path: "Flat"}} {
			if _, ok := ParentOf(orphan, all); ok {
				t.Errorf("%q has a parent", orphan.Path)
			}
		}
	}) {
		return
	}

	if !t.Run("a new top folder goes where the server keeps them", func(t *testing.T) {
		under := newHarness(t, harnessOptions{bare: true})
		under.imap.AddFolder("INBOX/Sent", `\Sent`)
		under.imap.AddFolder("INBOX/Work", "")
		uc, _ := under.coordinator()
		under.synced()
		top := newHarness(t)
		tc, _ := top.coordinator()
		top.synced()
		prefixed := newHarness(t)
		pc, _ := prefixed.coordinator()
		prefixed.synced()
		must(t, prefixed.store.SetAccountSetting(ctx(), prefixed.account.ID, store.SettingFolderPrefix, `"Mail/"`))
		fresh := newHarness(t)
		fc, _ := fresh.coordinator()
		for _, k := range []struct {
			name string
			h    *harness
			c    *Coordinator
			want string
		}{{"under the Inbox", under, uc, "INBOX/Receipts"}, {"at the top", top, tc, "Receipts"},
			{"the prefix kept", prefixed, pc, "Mail/Receipts"}, {"nothing synced yet", fresh, fc, "Receipts"}} {
			made, err := k.c.CreateFolder(ctx(), k.h.account.ID, "Receipts", nil)
			if err == nil && made.Path != k.want {
				t.Errorf("%s: made at %q, want %q", k.name, made.Path, k.want)
			}
		}
	}) {
		return
	}

	t.Run("deleting is not counted while the server cannot be reached", func(t *testing.T) {
		off := newHarness(t)
		off.imap.AddFolder("Old", "")
		off.imap.Deliver(mail("one"), "Old")
		off.synced()
		must(t, off.syncer().SyncFolder(ctx(), off.folderAt("Old").ID))
		l, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		off.account.IMAP.Port = uint16(l.Addr().(*net.TCPAddr).Port)
		must(t, l.Close())
		must(t, off.store.SaveAccount(ctx(), off.account))
		oc, _ := off.coordinator()
		d, err := oc.FolderDeletion(ctx(), off.folderAt("Old").ID)
		must(t, err)
		if d.Counted || d.Held != 1 {
			t.Fatalf("deletion %+v", d)
		}
		if n, ok := oc.FolderMessages(ctx(), 99999); ok || n != 0 {
			t.Errorf("no such folder counted %d, %v", n, ok)
		}
	})
}

// second is the error of a call that answers a value and an error.
func second[T any](_ T, err error) error { return err }

// TestAnAccountOnAnotherMailboxHasItsFoldersToldChanged: an account now signed in to another
// mailbox (another user name or IMAP host) has every folder told changed: what was held of the old
// mailbox went with the change, and the lists shown are read again; a change of the port alone
// tells nothing.
func TestAnAccountOnAnotherMailboxHasItsFoldersToldChanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	edit := func(change func(*model.Account)) []foldersEvent {
		t.Helper()
		before := len(r.foldersTold())
		must(t, h.store.ChangeAccount(ctx(), h.account.ID, func(a model.Account) (model.Account, error) {
			change(&a)
			return a, nil
		}))
		must(t, c.AccountsChanged(ctx()))
		return r.foldersTold()[before:]
	}
	if got := edit(func(a *model.Account) { a.IMAP.Port++ }); len(got) != 0 {
		t.Errorf("the same mailbox told %+v", got)
	}
	folders, err := h.store.Folders(ctx(), h.account.ID)
	if err != nil || len(folders) == 0 {
		t.Fatalf("folders %v, %v", folders, err)
	}
	got := edit(func(a *model.Account) { a.User = "someone-else" })
	if len(got) != 1 || got[0].account != h.account.ID || len(got[0].changed) != len(folders) {
		t.Fatalf("told %+v of %d folders", got, len(folders))
	}
}

// TestTheServerNamesItself is the IMAP server's ID (RFC 2971): asked on the account's own
// connection, and on a connection of its own, before any sign-in, for an account whose mail comes
// over JMAP.
func TestTheServerNamesItself(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	got, err := s.ServerID(ctx())
	if err != nil || len(got) != 0 || h.imap.IDRequests() != 0 {
		t.Fatalf("without ID: %v, %v, %d asked", got, err, h.imap.IDRequests())
	}
	h.imap.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
	s = h.synced()
	got, err = s.ServerID(ctx())
	must(t, err)
	if !maps.Equal(got, map[string]string{"name": "Dovecot", "version": "2.4.1"}) {
		t.Errorf("got %v", got)
	}

	j := newJMAPMail(t)
	none, err := j.own().ServerID(ctx())
	if err != nil || len(none) != 0 || j.imap.IDRequests() != 0 {
		t.Fatalf("a JMAP account's server without ID: %v, %v, %d asked", none, err, j.imap.IDRequests())
	}
	wait.Until(t, "every connection to the server closed", func() bool { return j.imap.OpenSessions() == 0 })
	j.imap.Identify(map[string]string{"name": "Stalwart", "version": "1.0.0"})
	logins := j.imap.LoginAttempts()
	named, err := j.own().ServerID(ctx())
	must(t, err)
	if !maps.Equal(named, map[string]string{"name": "Stalwart", "version": "1.0.0"}) || j.imap.LoginAttempts() != logins {
		t.Errorf("got %v, %d sign-ins attempted for it", named, j.imap.LoginAttempts()-logins)
	}
	wait.Until(t, "every connection to the server closed", func() bool { return j.imap.OpenSessions() == 0 })
}
