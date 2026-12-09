// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// anotherAccount adds an account at address on a fake IMAP server of its own (with the usual
// Sent, Drafts and Trash) to the harness's store, and answers it and its server.
func (h *harness) anotherAccount(address string) (model.Account, *imapserver.Server) {
	h.t.Helper()
	srv := imapserver.Start(h.t, imapserver.Options{})
	srv.AddFolder("Sent", `\Sent`)
	srv.AddFolder("Drafts", `\Drafts`)
	srv.AddFolder("Trash", `\Trash`)
	a := model.NewAccount(model.NewAccountID(), address,
		model.Endpoint{Host: srv.Host(), Port: srv.Port(), Security: h.account.IMAP.Security}, h.account.SMTP)
	a.User = imapserver.User
	must(h.t, h.store.SaveAccount(ctx(), a))
	must(h.t, h.secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)))
	return a, srv
}

// foundSubjects is the subjects of the messages ids name, sorted.
func (h *harness) foundSubjects(ids []model.MessageID) []string {
	h.t.Helper()
	var out []string
	for _, id := range ids {
		row, err := h.store.Message(ctx(), id)
		must(h.t, err)
		out = append(out, row.Subject)
	}
	slices.Sort(out)
	return out
}

// #170: the accounts are asked at the same time, so a search takes as long as the slowest
// account, not the sum of them all.
func TestAServerSearchAsksTheAccountsAtTheSameTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget one", date: daysAgo(400)}.bytes(), "INBOX")
	servers := []*imapserver.Server{h.imap}
	for i, address := range []string{"two@example.org", "three@example.org"} {
		_, srv := h.anotherAccount(address)
		srv.Deliver(msg{subject: []string{"budget two", "budget three"}[i], date: daysAgo(400)}.bytes(), "INBOX")
		servers = append(servers, srv)
	}
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	// Every server holds its SEARCH until all three are asked: asked one after another, the
	// second would never be.
	for _, srv := range servers {
		srv.HoldSearches()
		defer srv.ReleaseSearches()
	}
	searched := make(chan ServerSearch, 1)
	go func() { searched <- co.SearchServer(ctx(), query(t, "budget"), 10, SearchWatch{}) }()
	wait.Until(t, "every account asked at the same time", func() bool {
		for _, srv := range servers {
			if srv.PeakSearching() == 0 {
				return false
			}
		}
		return true
	})
	for _, srv := range servers {
		srv.ReleaseSearches()
	}
	got := wait.Recv(t, "the search", searched)
	if want := []string{"budget one", "budget three", "budget two"}; !slices.Equal(h.foundSubjects(got.Found), want) {
		t.Errorf("found %v, want %v", h.foundSubjects(got.Found), want)
	}
	if len(got.TimedOut) != 0 {
		t.Errorf("timed out %v", got.TimedOut)
	}
}

// #170: an account that does not answer within the search's time limit holds no other back: the
// others' finds come, with what it found before the limit, and it is told timed out, not failed.
func TestAnAccountPastTheSearchLimitIsToldTimedOut(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget mine", date: daysAgo(400)}.bytes(), "INBOX")
	slow, srv := h.anotherAccount("slow@example.org")
	srv.Deliver(msg{subject: "budget slow inbox", date: daysAgo(400)}.bytes(), "INBOX")
	srv.Deliver(msg{subject: "budget slow sent", from: "slow@example.org", to: "bo@example.org", date: daysAgo(400)}.bytes(), "Sent")
	// The search's time limit runs out when the test says, once the other account is done and the
	// slow one has its Inbox's find, its Sent held.
	limits := &searchLimits{}
	co, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.SearchWithin = limits.within })
	co.RefreshAll(ctx())
	srv.ForgetServedCommands()
	srv.HoldSelects("Sent")
	defer srv.ReleaseSelects()
	var mu sync.Mutex
	done := map[model.AccountID]bool{}
	searched := make(chan ServerSearch, 1)
	go func() {
		searched <- co.SearchServer(ctx(), query(t, "budget"), 10, SearchWatch{Done: func(f AccountFinds) {
			mu.Lock()
			defer mu.Unlock()
			done[f.Account] = true
		}})
	}()
	wait.Until(t, "the other account done, the slow one's Inbox found and its Sent held", func() bool {
		mu.Lock()
		mine := done[h.account.ID]
		mu.Unlock()
		// The slow account's Inbox search done (its find kept, its connection given back).
		ss, ok := co.Syncer(slow.ID)
		if !ok {
			return false
		}
		_, _, _, searching := ss.(*Syncer).brokerNow().counts()
		return mine && len(h.storedFolder(slow.ID, model.FolderInbox)) == 1 && searching == 1 &&
			countServed(srv.ServedCommands(), `SELECT "SENT"`) > 0
	})
	limits.runOut()
	// Sent's SELECT is still held: a search that waited for it would not answer.
	got := wait.Recv(t, "the search past its limit", searched)
	if want := []string{"budget mine", "budget slow inbox"}; !slices.Equal(h.foundSubjects(got.Found), want) {
		t.Errorf("found %v, want %v", h.foundSubjects(got.Found), want)
	}
	if !slices.Equal(got.TimedOut, []model.AccountID{slow.ID}) {
		t.Errorf("timed out %v, want %v", got.TimedOut, slow.ID)
	}
	if err := co.LastError(slow.ID); err != nil {
		t.Errorf("the slow account is recorded failed: %v", err)
	}
}

// #170: every account asked is told as it is done with a search, so a client knows which are
// still being asked: one that found something, one that found nothing, and one that failed.
func TestEveryAccountIsToldAsItIsDoneWithASearch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget mine", date: daysAgo(400)}.bytes(), "INBOX")
	empty, _ := h.anotherAccount("empty@example.org")
	failing, srv := h.anotherAccount("failing@example.org")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	srv.Stop()
	var told []AccountFinds
	co.SearchServer(ctx(), query(t, "budget"), 10, SearchWatch{Done: func(a AccountFinds) { told = append(told, a) }})
	var accounts []model.AccountID
	for _, a := range told {
		accounts = append(accounts, a.Account)
		if a.Account != h.account.ID && len(a.Found) != 0 {
			t.Errorf("%s told it found %v", a.Account, a.Found)
		}
	}
	slices.Sort(accounts)
	want := []model.AccountID{h.account.ID, empty.ID, failing.ID}
	slices.Sort(want)
	if !slices.Equal(accounts, want) {
		t.Errorf("told %v, want %v", accounts, want)
	}
}

// #170: a search on the servers tells, before it asks, exactly the accounts it asks: an account the
// search's account: or folder: leaves out is neither told asked nor told done.
func TestAServerSearchTellsTheAccountsItAsks(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	two, _ := h.anotherAccount("two@example.org")
	three, srv := h.anotherAccount("three@example.org")
	srv.AddFolder("Projects", "")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	all := []model.AccountID{h.account.ID, two.ID, three.ID}
	slices.Sort(all)
	for _, c := range []struct {
		query string
		want  []model.AccountID
	}{
		{"budget", all},
		{"budget account:two@example.org", []model.AccountID{two.ID}},
		{"budget folder:Projects", []model.AccountID{three.ID}},
	} {
		var asking, done []model.AccountID
		calls := 0
		co.SearchServer(ctx(), query(t, c.query), 10, SearchWatch{
			Asking: func(ids []model.AccountID) {
				calls++
				if len(done) != 0 {
					t.Errorf("%q: told asked after %v were done", c.query, done)
				}
				asking = slices.Clone(ids)
			},
			Done: func(a AccountFinds) { done = append(done, a.Account) },
		})
		slices.Sort(asking)
		slices.Sort(done)
		if calls != 1 || !slices.Equal(asking, c.want) {
			t.Errorf("%q: told asking %v (%d times), want %v once", c.query, asking, calls, c.want)
		}
		if !slices.Equal(done, c.want) {
			t.Errorf("%q: told done %v, want %v", c.query, done, c.want)
		}
	}
}

// #170: an account whose server fails a search is told failed, as it is done and in the answer,
// not timed out; the others' finds still come.
func TestAnAccountThatFailsASearchIsToldFailed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget mine", date: daysAgo(400)}.bytes(), "INBOX")
	failing, srv := h.anotherAccount("failing@example.org")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	srv.Stop()
	failed := map[model.AccountID]bool{}
	got := co.SearchServer(ctx(), query(t, "budget"), 10, SearchWatch{Done: func(a AccountFinds) { failed[a.Account] = a.Failed }})
	if want := []string{"budget mine"}; !slices.Equal(h.foundSubjects(got.Found), want) {
		t.Errorf("found %v, want %v", h.foundSubjects(got.Found), want)
	}
	if !slices.Equal(got.Failed, []model.AccountID{failing.ID}) {
		t.Errorf("failed %v, want %v", got.Failed, failing.ID)
	}
	if len(got.TimedOut) != 0 {
		t.Errorf("timed out %v", got.TimedOut)
	}
	if !failed[failing.ID] || failed[h.account.ID] {
		t.Errorf("told failed %v, want only %v", failed, failing.ID)
	}
}

// #170: asked at the same time, the accounts together still bring in no more than the limit;
// what goes past it is let go again, in the owner's order of the accounts.
func TestAServerSearchKeepsToItsLimitAcrossTheAccounts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget mine", date: daysAgo(400)}.bytes(), "INBOX")
	other, srv := h.anotherAccount("other@example.org")
	srv.Deliver(msg{subject: "budget other", date: daysAgo(400)}.bytes(), "INBOX")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	got := co.SearchServer(ctx(), query(t, "budget"), 1, SearchWatch{})
	if want := []string{"budget mine"}; !slices.Equal(h.foundSubjects(got.Found), want) {
		t.Errorf("found %v, want %v", h.foundSubjects(got.Found), want)
	}
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	for _, f := range folders {
		if rows := h.rowsIn(f.ID); len(rows) != 0 {
			t.Errorf("%s holds %v", f.Path, subjects(rows))
		}
	}
}

// #170: a Gmail search cut short by its time limit still answers a mail in the Inbox and in All
// Mail once, as a whole search does, and lets the copy it left out go.
func TestAGmailSearchCutShortFindsAMailOnce(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.Deliver(msg{subject: "Zebra crossing", date: daysAgo(200), body: "stripes"}.bytes(), "INBOX")
	s := h.synced()
	// All Mail, asked after the Inbox, is held (Gmail asks no other folder): the search's time
	// limit runs out there.
	h.imap.ForgetServedCommands()
	h.imap.HoldSelects(imapserver.GmailAllMail)
	defer h.imap.ReleaseSelects()
	within, cancel := context.WithCancel(ctx())
	defer cancel()
	type searched struct {
		found []model.MessageID
		err   error
	}
	done := make(chan searched, 1)
	go func() {
		found, err := s.SearchServer(within, ServerQuery{Words: []string{"zebra"}}, 5)
		done <- searched{found, err}
	}()
	// The Inbox's search done (its find kept, its connection given back), All Mail's at the server.
	wait.Until(t, "the Inbox's search done, and the search at All Mail", func() bool {
		_, _, _, searching := s.brokerNow().counts()
		return len(h.rows(model.FolderInbox)) == 1 && searching == 1 &&
			countServed(h.imap.ServedCommands(), `SELECT "[GMAIL]/ALL MAIL"`) > 0
	})
	cancel()
	r := wait.Recv(t, "the search cut short", done)
	found, err := r.found, r.err
	if !errors.Is(err, ErrCancelled) {
		t.Errorf("err %v, want it cancelled", err)
	}
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderInbox).ID {
		t.Errorf("found %+v", row)
	}
	if n := len(h.rows(model.FolderArchive)); n != 0 {
		t.Errorf("%d kept in All Mail", n)
	}
}

// Older mail for every Inbox is asked of every account at once: one whose server is slow holds up
// none of the others.
func TestFetchOlderStartsEveryAccountAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "old here", date: daysAgo(150)}.bytes(), "INBOX")
	other, srv := h.anotherAccount("bo@example.org")
	srv.Deliver(msg{subject: "old there", date: daysAgo(150)}.bytes(), "INBOX")
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	// The account asked first is the slow one.
	slow, fast := h.imap, other.ID
	if c.order(ctx())[0] == other.ID {
		slow, fast = srv, h.account.ID
	}
	slow.HoldSelects("INBOX")
	defer slow.ReleaseSelects()
	done := make(chan OlderMail, 1)
	go func() { done <- c.FetchOlder(ctx(), AllInboxes(), 10) }()
	// The slow server's SELECT is held: an account that waited for it would never bring its own.
	wait.Until(t, "the other account's older mail, which waited for the slow server", func() bool {
		return len(h.storedFolder(fast, model.FolderInbox)) == 1
	})
	slow.ReleaseSelects()
	if more := wait.Recv(t, "the older mail", done); more != OlderNoneLeft {
		t.Errorf("got %v", more)
	}
	if n := len(h.storedFolder(h.account.ID, model.FolderInbox)) + len(h.storedFolder(other.ID, model.FolderInbox)); n != 2 {
		t.Errorf("%d old messages brought in, not 2", n)
	}
}

// storedFolder is what the store holds of the account's folder of kind.
func (h *harness) storedFolder(account model.AccountID, kind model.FolderKind) []model.MessageRow {
	h.t.Helper()
	return h.rowsIn(h.folderOf(account, kind).ID)
}
