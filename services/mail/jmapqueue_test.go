// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// A delete for good queued from Trash destroys the Email only while Trash is its one mailbox: one
// restored from Trash meanwhile (by another of the owner's apps) is left where it went, and one
// filed in Trash and elsewhere only leaves Trash.
func TestJMAPDeleteForGoodDestroysOnlyWhatIsInTrashAlone(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	restored := j.deliver("Trash", msg{subject: "restored"}.bytes())
	both := j.deliver("Trash", msg{subject: "both"}.bytes())
	s := j.own()
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderTrash).ID))
	j.enqueue(model.Delete(j.row(model.FolderTrash, "restored").ID))
	j.enqueue(model.Delete(j.row(model.FolderTrash, "both").ID))

	trash, inbox, archive := j.srv.MailboxID("Trash"), j.srv.MailboxID("Inbox"), j.srv.MailboxID("Archive")
	_, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{
		restored: {Mailboxes: map[string]bool{trash: false, inbox: true}},
		both:     {Mailboxes: map[string]bool{archive: true}},
	}, nil)
	must(t, err)

	must(t, s.RunActions(ctx()))
	if e, ok := j.email(restored); !ok || !slices.Equal(e.MailboxIDs, []string{inbox}) {
		t.Fatalf("the Email restored to the Inbox: %+v (kept %v)", e, ok)
	}
	if e, ok := j.email(both); !ok || !slices.Equal(e.MailboxIDs, []string{archive}) {
		t.Fatalf("the Email in Trash and Archive: %+v (kept %v)", e, ok)
	}
	if len(j.pending()) != 0 {
		t.Fatalf("left queued %+v", j.pending())
	}
}

// An account over JMAP pointed at another mailbox (another user name here) has the new server asked
// whether it offers JMAP, as an account added has, and its mail comes in from the new server's
// window: nothing of the old server's numbering is carried over.
func TestAnAccountPointedAtAnotherMailboxAsksItsServerAgain(t *testing.T) {
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "old", id: "o@example.org"}.bytes(), daysAgo(1), "")
	other := jmapserver.New(t)
	const user = "other@example.org"
	other.AcceptPassword(user, imapserver.Password)
	other.DeliverAt("Inbox", msg{subject: "new", id: "n@example.org"}.bytes(), daysAgo(1))
	old := m.srv
	m.accounts.JMAPHost = func(a model.Account) string {
		if a.User == user {
			return other.URL()
		}
		return old.URL()
	}
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	c.RefreshAll(ctx())
	if m.via() != model.MailViaJMAP || !slices.Equal(subjects(m.rows(model.FolderInbox)), []string{"old"}) {
		t.Fatalf("never moved to JMAP: %s, %v", m.via(), subjects(m.rows(model.FolderInbox)))
	}
	m.start(c)

	must(t, m.store.ChangeAccount(ctx(), m.account.ID, func(a model.Account) (model.Account, error) {
		a.User = user
		return a, nil
	}))
	must(t, c.AccountsChanged(ctx()))
	wait.Until(t, "the new mailbox's Inbox over JMAP", func() bool {
		return slices.Equal(subjects(m.rows(model.FolderInbox)), []string{"new"}) && m.via() == model.MailViaJMAP
	})
}

// Mail received in the same second as where a cut window, or a batch of older mail, ends is still
// brought in: the bound is inclusive, and what is held already is not taken twice.
func TestJMAPMailInTheSameSecondAsTheBoundIsBroughtIn(t *testing.T) {
	was := maxJMAPWindow
	maxJMAPWindow = 3
	t.Cleanup(func() { maxJMAPWindow = was })
	j := newJMAPMail(t)
	at := fixedNow.Add(-time.Hour)
	for i := range 6 {
		j.srv.DeliverAt("Inbox", mail("same "+strconv.Itoa(i)), at)
	}
	for i := range 4 {
		j.srv.DeliverAt("Inbox", mail("older "+strconv.Itoa(i)), at.Add(-time.Hour))
	}
	s := j.synced()
	for range 20 {
		more, err := s.Older(ctx(), j.folder(model.FolderInbox).ID, 2)
		must(t, err)
		if !more {
			break
		}
	}
	if got := len(j.rows(model.FolderInbox)); got != 10 {
		t.Fatalf("%d of 10 held: %v", got, subjects(j.rows(model.FolderInbox)))
	}
}

// A draft saved again over JMAP is one Email in Drafts whatever a try met: an Email/import whose
// answer was lost is the copy kept (found by its Message-ID and its content), and a destroy of
// the copy saved before that failed is made by the next try.
func TestJMAPDraftSavedAgainLeavesNoOrphan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fault func(j *jmapMail, fail *atomic.Bool)
	}{
		{"lost import answer", func(j *jmapMail, _ *atomic.Bool) { j.srv.LoseAnswer("Email/import") }},
		{"failed destroy", func(_ *jmapMail, fail *atomic.Bool) { fail.Store(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJMAPMail(t)
			var fail atomic.Bool
			j.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil && fail.Load() {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					if bytes.Contains(body, []byte(`"destroy"`)) && fail.CompareAndSwap(true, false) {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: r}, nil
					}
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			s := j.synced()
			draft := j.localDraft(0, draftData(t, ""), "draft1@example.org")
			j.enqueue(model.SaveDraft(draft))
			must(t, s.RunActions(ctx()))
			j.enqueue(model.SaveDraft(draft))
			tc.fault(j, &fail)
			if err := s.RunActions(ctx()); err == nil {
				t.Fatal("the try that met the fault succeeded")
			}
			must(t, s.RunActions(ctx()))
			if drafts := j.inMailbox("Drafts"); len(drafts) != 1 {
				t.Fatalf("%d drafts on the server", len(drafts))
			}
			if len(j.pending()) != 0 {
				t.Fatalf("left queued %+v", j.pending())
			}
		})
	}
}

// A change to an Email older than what the folder holds (its keywords set by another app) brings
// it in no more than a sync does: the folder keeps to its window and to what Older brought in.
func TestJMAPAChangeToMailOlderThanTheWindowBringsNothingIn(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "recent"}.bytes())
	old := j.srv.DeliverAt("Inbox", msg{subject: "long ago"}.bytes(), fixedNow.AddDate(-2, 0, 0))
	s := j.synced()
	if got := subjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("the window holds %v", got)
	}
	_, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{old: {Keywords: map[string]bool{"$flagged": true}}}, nil)
	must(t, err)
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	if got := subjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("after a change to an older Email the Inbox holds %v", got)
	}
}

// Fetching ahead leaves a request of the session's free: the owner's open of another message is
// served at once, not after a download fetching ahead started first.
func TestJMAPFetchingAheadLeavesTheOwnerARequest(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t, jmapserver.Limits{MaxConcurrentRequests: 2})
	for _, subject := range []string{"A", "B", "C", "D", "E", "F", "Mine"} {
		j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	s := j.synced()
	var ahead []model.MessageID
	for _, r := range j.rows(model.FolderInbox) {
		if r.Subject != "Mine" {
			ahead = append(ahead, r.ID)
		}
	}
	// Fetching ahead's downloads are held until the owner's open is done; the open's own passes.
	var owner atomic.Bool
	downloads := newGate(t)
	j.accounts.ForgetJMAP(j.account.ID)
	j.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "download") && !owner.Load() {
			downloads.pass()
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	done := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(ctx(), j.folder(model.FolderInbox).ID, ahead, aheadAsk{Limit: 1 << 20})
		done <- err
	}()
	downloads.whenReached(t, "fetching ahead's download")
	owner.Store(true)
	var err error
	wait.Returns(t, "the owner's open, which waited behind fetching ahead's downloads", func() {
		_, err = s.TakeBody(ctx(), j.row(model.FolderInbox, "Mine").ID)
	})
	must(t, err)
	downloads.open()
	must(t, wait.Recv(t, "fetching ahead", done))
}

// Fetching ahead over JMAP writes the bodies that came in groups, as over IMAP: the writes do not
// grow with the messages.
func TestJMAPFetchingAheadWritesInGroups(t *testing.T) {
	commitsFor := func(n int) int64 {
		j := jmapMailOn(t, newHarness(t, harnessOptions{store: stillClock}), jmapserver.Limits{MaxConcurrentRequests: 4})
		for i := range n {
			j.deliver("Inbox", msg{subject: "Minutes " + strconv.Itoa(i)}.bytes())
		}
		s := j.synced()
		var ids []model.MessageID
		for _, r := range j.rows(model.FolderInbox) {
			ids = append(ids, r.ID)
		}
		before := j.store.Commits()
		kept, err := s.FetchAhead(ctx(), j.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20})
		must(t, err)
		if kept != n {
			t.Fatalf("kept %d of %d", kept, n)
		}
		return j.store.Commits() - before
	}
	few, many := commitsFor(2), commitsFor(12)
	if many != few {
		t.Errorf("fetching 2 ahead took %d writes, 12 %d: the writes grow with the messages", few, many)
	}
}

// A server search over JMAP is asked outside the account's turn: a change queued meanwhile reaches
// the server without waiting for a slow search's answer.
func TestJMAPASlowSearchHoldsUpNoQueuedChange(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	id := j.deliver("Inbox", msg{subject: "read me"}.bytes())
	s := j.synced()
	asked := make(chan struct{}, 1)
	release := make(chan struct{})
	j.accounts.ForgetJMAP(j.account.ID)
	j.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte("quarterly")) {
				select {
				case asked <- struct{}{}:
				default:
				}
				<-release
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	searched := make(chan error, 1)
	go func() {
		_, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"quarterly"}}, 10)
		searched <- err
	}()
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()
	wait.Recv(t, "the search to ask the server", asked)
	j.enqueue(model.SetRead(j.row(model.FolderInbox, "read me").ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	// The search's answer is held: a change that waited behind it would never run.
	must(t, wait.Recv(t, "the queued change, which waited behind the search", ran))
	letGo()
	must(t, <-searched)
	if e, ok := j.email(id); !ok || !slices.Contains(e.Keywords, "$seen") {
		t.Fatalf("the read mark did not reach the server: %+v", e)
	}
}
