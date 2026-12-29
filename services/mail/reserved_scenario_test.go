// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// reservedExample is a name a build keeps for itself, as an example.
const reservedExample = "Outwright Vault"

// reserving is a coordinator shape keeping reservedExample.
func reserving(cfg *CoordinatorConfig) { cfg.Reserved = []string{reservedExample} }

// storedPaths is every folder path the store holds for the account.
func (h *harness) storedPaths(id model.AccountID) []string {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), id)
	must(h.t, err)
	var out []string
	for _, f := range folders {
		out = append(out, f.Path)
	}
	return out
}

// holdsReserved is whether any stored folder is named reservedExample, case aside.
func holdsReserved(paths []string) bool {
	return slices.ContainsFunc(paths, func(p string) bool {
		return strings.EqualFold(p, reservedExample) || strings.HasSuffix(strings.ToLower(p), "."+strings.ToLower(reservedExample))
	})
}

// TestFoldersTheBuildKeepsForItself is a folder at the top of the mailbox named as a name the build
// reserves: never listed, over every protocol and whatever its case, the Inbox still is; one of
// the owner's further down keeps the name; the hooks the build adds run once for each account a
// refresh brings in step, behind the refresh.
func TestFoldersTheBuildKeepsForItself(t *testing.T) {
	t.Parallel()
	if !t.Run("a reserved folder at the top is never listed over IMAP, JMAP or Graph, and one further down is", func(t *testing.T) {
		h := newHarness(t)
		h.imap.AddFolder("_Outwright", "")
		h.imap.AddFolder("Archive", `\Archive`)
		h.imap.AddFolder("Archive/"+reservedExample, "")
		c, _ := h.coordinator(reserving)
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		paths := h.storedPaths(h.account.ID)
		if holdsReserved(paths) || !slices.Contains(paths, "INBOX") ||
			!slices.Contains(paths, "Archive/"+reservedExample) {
			t.Fatalf("IMAP folders %v", paths)
		}
		under := newHarness(t, harnessOptions{bare: true})
		under.imap.KeepFoldersUnderInbox(true)
		under.imap.AddFolder("INBOX.Sent", `\Sent`)
		under.imap.AddFolder("INBOX."+reservedExample, "")
		uc, _ := under.coordinator(reserving)
		must(t, uc.AccountsChanged(ctx()))
		uc.RefreshAll(ctx())
		if paths := under.storedPaths(under.account.ID); holdsReserved(paths) || !slices.Contains(paths, "INBOX") {
			t.Fatalf("IMAP folders under the Inbox %v", paths)
		}
		j := newJMAPMail(t)
		j.srv.AddMailbox(reservedExample, "")
		jc, _ := j.coordinator(reserving)
		must(t, jc.AccountsChanged(ctx()))
		jc.RefreshAll(ctx())
		if paths := j.storedPaths(j.account.ID); holdsReserved(paths) || !slices.Contains(paths, "Inbox") {
			t.Fatalf("JMAP folders %v", paths)
		}
		g := newGraphMail(t)
		g.graph.AddMailFolder(graphserver.MailFolder{Name: reservedExample})
		g.graph.AddMailFolder(graphserver.MailFolder{Name: reservedExample, Parent: g.folders["archive"]})
		gc, _ := g.coordinator(reserving, func(cfg *CoordinatorConfig) {
			cfg.GraphBase = func(model.Account) string { return g.graph.URL }
		})
		must(t, gc.AccountsChanged(ctx()))
		gc.RefreshAll(ctx())
		paths = g.storedPaths(g.account.ID)
		if holdsReserved(paths) || !slices.Contains(paths, "Inbox") || !slices.Contains(paths, "Archive/"+reservedExample) {
			t.Fatalf("Graph folders %v", paths)
		}
	}) {
		return
	}

	if !t.Run("each after-refresh hook runs once per account a refresh brings in step, behind the refresh", func(t *testing.T) {
		h := newHarness(t)
		other, _ := h.anotherAccount("other@example.org")
		var mu sync.Mutex
		var ran []model.AccountID
		hold := make(chan struct{})
		c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
			cfg.AfterRefresh = []func(context.Context, model.AccountID){func(_ context.Context, id model.AccountID) {
				<-hold
				mu.Lock()
				defer mu.Unlock()
				ran = append(ran, id)
			}}
		})
		t.Cleanup(func() {
			select {
			case <-hold:
			default:
				close(hold)
			}
		})
		must(t, c.AccountsChanged(ctx()))
		// A refresh answers while its hooks are held.
		wait.Returns(t, "RefreshAll answers while its hooks are held", func() { c.RefreshAll(ctx()) })
		close(hold)
		c.Wait()
		mu.Lock()
		got := slices.Clone(ran)
		ran = nil
		mu.Unlock()
		slices.Sort(got)
		want := []model.AccountID{h.account.ID, other.ID}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("after RefreshAll: %v, want %v", got, want)
		}
		c.RefreshAccounts(ctx(), []model.AccountID{other.ID}, true, nil)
		c.Wait()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(ran, []model.AccountID{other.ID}) {
			t.Fatalf("after RefreshAccounts: %v", ran)
		}
	}) {
		return
	}

	t.Run("names and hooks a composition gives after the coordinator is made count as the config's", func(t *testing.T) {
		h := newHarness(t)
		h.imap.AddFolder(reservedExample, "")
		c, _ := h.coordinator()
		var mu sync.Mutex
		var ran []model.AccountID
		c.Extend([]string{reservedExample}, []func(context.Context, model.AccountID){func(_ context.Context, id model.AccountID) {
			mu.Lock()
			defer mu.Unlock()
			ran = append(ran, id)
		}})
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		c.Wait()
		if paths := h.storedPaths(h.account.ID); holdsReserved(paths) {
			t.Errorf("folders %v", paths)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(ran, []model.AccountID{h.account.ID}) {
			t.Errorf("hooks ran for %v", ran)
		}
	})
}

func reservedSeeds(_ testing.TB, add func(path, prefix, delimiter, name, parent string)) {
	add("INBOX."+reservedExample, "INBOX.", ".", reservedExample, "")
	add("Archive/"+reservedExample, "", "/", reservedExample, "archive")
	add("_OUT", "INBOX.Sent.", "", "", "loop")
	add("\xff/\x00", "\xff", "\xff", "\xff", "\xff")
}

// checkReserved feeds a server's folder path, prefix and delimiter, and a folder's name and
// parent, to every reading of reserved folders: none may panic, and a top-level folder named as a
// reserved name is never listed.
func checkReserved(t *testing.T, path, prefix, delimiter, name, parent string) {
	reserved := []string{reservedExample, name}
	_ = reservedIMAPPath(reserved, path, prefix, delimiter)
	listed := listedFolders([]graph.MailFolder{
		{ID: "a", DisplayName: name, ParentID: parent}, {ID: parent, DisplayName: path, ParentID: "a"},
		{ID: "top", DisplayName: name},
	}, reserved)
	boxes := jmapFolders([]jmap.Mailbox{
		{ID: "a", Name: name, ParentID: parent}, {ID: parent, Name: path, ParentID: "a"}, {ID: "top", Name: name},
	}, reserved)
	// The top folder is checked when it is one folder of its own with a name to reserve.
	if name == "" || parent == "a" || parent == "top" {
		return
	}
	if slices.ContainsFunc(listed, func(f listedFolder) bool { return f.ID == "top" }) ||
		slices.ContainsFunc(boxes, func(b jmapListed) bool { return b.ID == "top" }) {
		t.Errorf("a reserved folder at the top was listed: %+v, %+v", listed, boxes)
	}
}
