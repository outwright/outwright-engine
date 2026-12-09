// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// graphMail is the mail harness's account as a Graph account on a fake Graph, its token held
// with the scopes given, its syncer the coordinator's.
type graphMail struct {
	*harness
	graph   *graphserver.Server
	tokens  *accounts.Tokens
	c       *Coordinator
	r       *recorder
	folders map[string]string
}

// mailConsent is what an account that consented to Graph mail was granted.
var mailConsent = []string{"https://graph.microsoft.com/Mail.ReadWrite", "https://graph.microsoft.com/Mail.Send",
	"https://graph.microsoft.com/Calendars.ReadWrite", "offline_access"}

func newGraphMail(t *testing.T, scopes ...string) *graphMail {
	t.Helper()
	if scopes == nil {
		scopes = mailConsent
	}
	return graphOn(t, newHarness(t), scopes)
}

// graphOn moves the harness's account to Graph mail with the scopes granted.
func graphOn(t *testing.T, h *harness, scopes []string) *graphMail {
	t.Helper()
	return graphOnWith(t, h, scopes, func(tokens *accounts.Tokens) accounts.Provider { return tokenProvider{tokens: tokens} })
}

// graphOnWith is graphOn with the account's provider made from its tokens.
func graphOnWith(t *testing.T, h *harness, scopes []string, provider func(*accounts.Tokens) accounts.Provider) *graphMail {
	t.Helper()
	g := &graphMail{harness: h, graph: graphserver.Start(t), folders: map[string]string{}}
	// Signed in: a refresh token kept, its renewals granted what the token held was.
	g.tokens = &accounts.Tokens{Secrets: h.secrets, Refresher: renewsWith{scopes: scopes}}
	must(t, h.secrets.Set(accounts.RefreshKey(h.account.ID), model.NewSecret("refresh-1")))
	h.accounts.Providers.Register(provider(g.tokens))
	h.account.Auth, h.account.Provider, h.account.MailVia = model.AuthOAuth, oauthProvider, model.MailViaGraph
	must(t, h.store.SaveAccount(ctx(), h.account))
	g.tokens.Hold(h.account.ID, accounts.ResourceGraph, oauth.Tokens{Access: model.NewSecret("graph-access"),
		Expires: time.Now().Add(time.Hour), Scopes: scopes})
	for _, f := range []graphserver.MailFolder{
		{Name: "Inbox", WellKnown: "inbox"}, {Name: "Sent Items", WellKnown: "sentitems"},
		{Name: "Drafts", WellKnown: "drafts"}, {Name: "Deleted Items", WellKnown: "deleteditems"},
		{Name: "Junk Email", WellKnown: "junkemail"}, {Name: "Archive", WellKnown: "archive"},
		{Name: "Outbox", WellKnown: "outbox"},
	} {
		g.folders[f.WellKnown] = g.graph.AddMailFolder(f)
	}
	g.c, g.r = h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.GraphBase = func(model.Account) string { return g.graph.URL }
	})
	must(t, g.c.AccountsChanged(ctx()))
	return g
}

// syncer is the coordinator's syncer of the account.
func (g *graphMail) syncer() mailSyncer {
	g.t.Helper()
	s, ok := g.c.Syncer(g.account.ID)
	if !ok {
		g.t.Fatal("the account has no syncer")
	}
	return s
}

// own is a syncer of the account outside the coordinator, told each change.
func (g *graphMail) own(changes func(Change)) *GraphSyncer {
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, Changes: changes}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	return s
}

// sync reads the folders and syncs the folder of kind.
func (g *graphMail) sync(s mailSyncer, kind model.FolderKind) {
	g.t.Helper()
	must(g.t, s.SyncFolders(ctx()))
	must(g.t, s.SyncFolder(ctx(), g.folder(kind).ID))
}

// other is a client of the fake as another of the owner's apps.
func (g *graphMail) other() *graph.Client {
	g.t.Helper()
	c, err := graph.NewClient(g.graph.URL, func(context.Context) (model.Secret, error) {
		return model.NewSecret("graph-access"), nil
	}, nil)
	must(g.t, err)
	return c
}

// message is a message from ann to the owner received at, with its headers.
func (g *graphMail) message(subject string, at time.Time, extra ...[2]string) graphserver.MailMessage {
	id := "<" + strings.ReplaceAll(strings.ToLower(subject), " ", "-") + "@example.org>"
	headers := [][2]string{{"From", "Ann <ann@example.org>"}, {"To", g.account.Email}, {"Subject", subject},
		{"Date", at.Format(time.RFC1123Z)}, {"Message-ID", id}}
	return graphserver.MailMessage{Subject: subject, From: "ann@example.org", To: []string{g.account.Email},
		InternetMessageID: id, Received: at, Preview: "about " + subject, Headers: append(headers, extra...)}
}

func TestAGraphAccountsInboxIsSynced(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	read := g.message("Lunch", fixedNow.Add(-time.Hour))
	read.IsRead = true
	flagged := g.message("Plans", fixedNow.Add(-2*time.Hour))
	flagged.Flagged = true
	g.graph.PutMail(g.folders["inbox"], read)
	g.graph.PutMail(g.folders["inbox"], flagged)
	g.graph.PutMail(g.folders["inbox"], g.message("Long ago", fixedNow.AddDate(0, 0, -200)))
	var told []Change
	s := g.own(func(c Change) { told = append(told, c) })
	g.sync(s, model.FolderInbox)

	kinds := map[model.FolderKind]bool{}
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for _, f := range folders {
		kinds[f.Kind] = true
		if f.Name == "Outbox" {
			t.Error("the Outbox is shown")
		}
	}
	for _, k := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash,
		model.FolderJunk, model.FolderArchive} {
		if !kinds[k] {
			t.Errorf("no %s folder", k)
		}
	}
	rows := g.rows(model.FolderInbox)
	if got := sortedSubjects(rows); !slices.Equal(got, []string{"Lunch", "Plans"}) {
		t.Fatalf("inbox %v", got)
	}
	for _, r := range rows {
		if r.From.Email != "ann@example.org" || r.UID == 0 || r.Preview == "" {
			t.Errorf("row %+v", r)
		}
		if r.Subject == "Lunch" && (!r.IsRead || r.IsFlagged) || r.Subject == "Plans" && (r.IsRead || !r.IsFlagged) {
			t.Errorf("%s: read %v flagged %v", r.Subject, r.IsRead, r.IsFlagged)
		}
	}
	inbox := g.folder(model.FolderInbox)
	var added []model.MessageID
	for _, c := range told {
		if c.Folder == inbox.ID && c.Synced {
			added = append(added, c.Added...)
		}
	}
	if len(added) != 2 || !slices.Contains(added, rows[0].ID) || !slices.Contains(added, rows[1].ID) {
		t.Errorf("told added %v", added)
	}
	// Synced again, the same rows keep their ids and uids.
	g.sync(s, model.FolderInbox)
	again := g.rows(model.FolderInbox)
	if len(again) != 2 || again[0].ID != rows[0].ID || again[0].UID != rows[0].UID || again[1].ID != rows[1].ID {
		t.Errorf("after a second sync %+v, before %+v", again, rows)
	}
}

func TestDeltaChangesReadAndFlagged(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	id := g.graph.PutMail(g.folders["inbox"], g.message("Lunch", fixedNow.Add(-time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	g.graph.MarkMail(id, true, true)
	g.sync(s, model.FolderInbox)
	rows := g.rows(model.FolderInbox)
	if len(rows) != 1 || !rows[0].IsRead || !rows[0].IsFlagged {
		t.Fatalf("rows %+v", rows)
	}
	if changed := g.r.changed(g.folder(model.FolderInbox).ID); !slices.Contains(changed, rows[0].ID) {
		t.Errorf("told changed %v", changed)
	}
}

func TestDeltaAddedThenRemovedInOneRunLeavesNothing(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.SetMailPageSize(1)
	inbox := g.folders["inbox"]
	g.graph.PutMail(inbox, g.message("Seed", fixedNow.Add(-5*time.Hour)))
	var added string
	s := g.own(func(c Change) {
		// The first new message of the run goes from the server while the run goes on.
		if len(c.Added) > 0 && added != "" {
			g.graph.RemoveMail(added)
			added = ""
		}
	})
	g.sync(s, model.FolderInbox)
	added = g.graph.PutMail(inbox, g.message("Brief", fixedNow.Add(-4*time.Hour)))
	never := g.graph.PutMail(inbox, g.message("Never held", fixedNow.Add(-3*time.Hour)))
	g.graph.RemoveMail(never)
	g.graph.PutMail(inbox, g.message("Stays", fixedNow.Add(-2*time.Hour)))
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Seed", "Stays"}) {
		t.Fatalf("inbox %v", got)
	}
}

func TestAFirstSyncCutShortResumes(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.SetMailPageSize(1)
	for i, subject := range []string{"One", "Two", "Three"} {
		g.graph.PutMail(g.folders["inbox"], g.message(subject, fixedNow.Add(-time.Duration(i+1)*time.Hour)))
	}
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	s := g.own(func(c Change) {
		if len(c.Added) > 0 {
			cancel()
		}
	})
	must(t, s.SyncFolders(ctx()))
	inbox := g.folder(model.FolderInbox).ID
	if err := s.SyncFolder(run, inbox); err == nil {
		t.Fatal("a sync cut short worked")
	}
	if n := len(g.rows(model.FolderInbox)); n != 1 {
		t.Fatalf("%d held after the first page", n)
	}
	must(t, s.SyncFolder(ctx(), inbox))
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"One", "Three", "Two"}) {
		t.Fatalf("inbox %v", got)
	}
	firsts := 0
	for _, r := range g.graph.Requests() {
		if strings.Contains(r.Path, "/messages/delta") && !strings.Contains(r.Path, "token=") {
			firsts++
		}
	}
	if firsts != 1 {
		t.Errorf("the delta was started %d times", firsts)
	}
}

func TestAnExpiredDeltaLinkStartsOver(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	gone := g.graph.PutMail(inbox, g.message("Gone", fixedNow.Add(-3*time.Hour)))
	g.graph.PutMail(inbox, g.message("Kept", fixedNow.Add(-2*time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	g.graph.RemoveMail(gone)
	g.graph.PutMail(inbox, g.message("New", fixedNow.Add(-time.Hour)))
	g.graph.FailNextWith(graphserver.Failure{Status: 410, Code: "SyncStateNotFound"})
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Kept", "New"}) {
		t.Fatalf("inbox %v", got)
	}
}

func TestASentItemWithoutHeadersJoinsItsThread(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	first := g.message("Plan", fixedNow.Add(-3*time.Hour))
	first.ConversationID = "conversation-1"
	g.graph.PutMail(g.folders["inbox"], first)
	g.graph.PutMail(g.folders["sentitems"], graphserver.MailMessage{
		Subject: "Re: Plan", From: g.account.Email, To: []string{"ann@example.org"}, Cc: []string{"bo@example.org"},
		InternetMessageID: "<reply-1@example.org>", ConversationID: "conversation-1", Received: fixedNow.Add(-time.Hour),
	})
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderSent).ID))
	inbox, sent := g.rows(model.FolderInbox), g.rows(model.FolderSent)
	if len(inbox) != 1 || len(sent) != 1 {
		t.Fatalf("inbox %+v sent %+v", inbox, sent)
	}
	r := sent[0]
	if !strings.EqualFold(r.From.Email, g.account.Email) || len(r.To) != 1 || r.To[0].Email != "ann@example.org" ||
		len(r.Cc) != 1 || r.Subject != "Re: Plan" || !r.Date.Equal(fixedNow.Add(-time.Hour)) || r.MessageIDHeader == "" {
		t.Errorf("sent row %+v", r)
	}
	if r.Thread != inbox[0].Thread {
		t.Errorf("thread %q, the Inbox's %q", r.Thread, inbox[0].Thread)
	}
}

func TestAUnnumberedDraftIsAdoptedNotDoubled(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.syncer()
	must(t, s.SyncFolders(ctx()))
	draft := g.localDraft(0, draftData(t, ""), "draft1@example.org")
	g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Plans", From: g.account.Email,
		To: []string{"bo@example.org"}, InternetMessageID: "<draft1@example.org>", Received: fixedNow, IsDraft: true})
	drafts := g.folder(model.FolderDrafts).ID
	must(t, s.SyncFolder(ctx(), drafts))
	n, err := g.store.HeldIn(ctx(), []model.FolderID{drafts})
	must(t, err)
	rows := g.rows(model.FolderDrafts)
	if n != 1 || len(rows) != 1 || rows[0].ID != draft {
		t.Fatalf("%d held, numbered %+v, the draft %d", n, rows, draft)
	}
}

func TestARenamedGraphFolderKeepsItsRow(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	projects := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Projects"})
	year := g.graph.AddMailFolder(graphserver.MailFolder{Name: "2026", Parent: projects})
	g.graph.PutMail(year, g.message("Budget", fixedNow.Add(-time.Hour)))
	s := g.syncer()
	must(t, s.SyncFolders(ctx()))
	top, under := g.folderAt("Projects"), g.folderAt("Projects/2026")
	_, err := g.c.SetFavorite(ctx(), top.ID, true)
	must(t, err)
	must(t, s.SyncFolder(ctx(), under.ID))
	held := g.rowsIn(under.ID)
	if len(held) != 1 {
		t.Fatalf("held %+v", held)
	}
	must(t, g.other().RenameMailFolder(ctx(), projects, "Work"))
	must(t, s.SyncFolders(ctx()))
	renamed, moved := g.folderAt("Work"), g.folderAt("Work/2026")
	if renamed.ID != top.ID || renamed.Name != "Work" || !renamed.IsFavorite {
		t.Errorf("renamed %+v, was %+v", renamed, top)
	}
	if moved.ID != under.ID {
		t.Errorf("the folder under it %+v, was %+v", moved, under)
	}
	must(t, s.SyncFolder(ctx(), moved.ID))
	if now := g.rowsIn(moved.ID); len(now) != 1 || now[0].ID != held[0].ID {
		t.Errorf("its mail %+v, was %+v", now, held)
	}
}

func TestAnIMAPSyncedAccountKeepsItsFavoriteFoldersOnGraph(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.AddMailFolder(graphserver.MailFolder{Name: "Projects"})
	g.graph.PutMail(g.folders["inbox"], g.message("Over Graph", fixedNow.Add(-time.Hour)))
	// The folders as the account's IMAP sync left them.
	must(t, g.store.ReplaceFolders(ctx(), g.account.ID, []model.Folder{
		{Path: "INBOX", Name: "INBOX", Kind: model.FolderInbox, UIDValidity: 7, Delimiter: "/"},
		{Path: "Sent", Name: "Sent", Kind: model.FolderSent, UIDValidity: 7, IsFavorite: true, Delimiter: "/"},
		{Path: "Projects", Name: "Projects", Kind: model.FolderOther, UIDValidity: 7, IsFavorite: true, Delimiter: "/"},
		{Path: "Old", Name: "Old", Kind: model.FolderOther, UIDValidity: 7, Delimiter: "/"},
	}))
	before := map[string]model.Folder{}
	for _, p := range []string{"INBOX", "Sent", "Projects"} {
		before[p] = g.folderAt(p)
	}
	ids, err := g.store.UpsertMessages(ctx(), before["INBOX"].ID, []model.MessageRow{{UID: 5, Thread: "t",
		Subject: "Over IMAP", Date: fixedNow, InboxClass: model.InboxFocused, ThreadCount: 1}})
	must(t, err)
	g.enqueue(model.SetRead(ids[0], true))

	s := g.syncer()
	g.sync(s, model.FolderInbox)
	for path, kind := range map[string]model.FolderKind{"INBOX": model.FolderInbox, "Sent": model.FolderSent} {
		now := g.folder(kind)
		if now.ID != before[path].ID || now.IsFavorite != before[path].IsFavorite {
			t.Errorf("%s now %+v, was %+v", path, now, before[path])
		}
	}
	if p := g.folderAt("Projects"); p.ID != before["Projects"].ID || !p.IsFavorite {
		t.Errorf("Projects now %+v", p)
	}
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for _, f := range folders {
		if f.Path == "Old" {
			t.Error("a folder Graph has not is kept")
		}
		if f.UIDValidity != graphUIDValidity {
			t.Errorf("%s keeps uid validity %d", f.Path, f.UIDValidity)
		}
	}
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Over Graph"}) {
		t.Errorf("inbox %v", got)
	}
	if p := g.pending(); len(p) != 0 {
		t.Errorf("queued %+v", p)
	}
}

func TestMailOutsideTheWindowFollowsTheServer(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	g.graph.PutMail(inbox, g.message("Recent", fixedNow.Add(-time.Hour)))
	old := map[string]string{}
	for i, subject := range []string{"Marked", "Moved", "Deleted"} {
		old[subject] = g.graph.PutMail(inbox, g.message(subject, fixedNow.AddDate(0, 0, -200-i)))
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	if _, err := s.Older(ctx(), g.folder(model.FolderInbox).ID, 10); err != nil {
		t.Fatal(err)
	}
	if got := sortedSubjects(g.rows(model.FolderInbox)); len(got) != 4 {
		t.Fatalf("inbox %v", got)
	}
	g.graph.MarkMail(old["Marked"], true, true)
	if _, err := g.other().MoveMessage(ctx(), old["Moved"], g.folders["archive"]); err != nil {
		t.Fatal(err)
	}
	g.graph.RemoveMail(old["Deleted"])
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	rows := g.rows(model.FolderInbox)
	if got := sortedSubjects(rows); !slices.Equal(got, []string{"Marked", "Recent"}) {
		t.Fatalf("inbox %v", got)
	}
	for _, r := range rows {
		if r.Subject == "Marked" && (!r.IsRead || !r.IsFlagged) {
			t.Errorf("marked %+v", r)
		}
	}
	if got := sortedSubjects(g.rows(model.FolderArchive)); !slices.Equal(got, []string{"Moved"}) {
		t.Errorf("archive %v", got)
	}
}

func TestGraphBodyIsReadAsMIME(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	m := g.message("Lunch", fixedNow.Add(-time.Hour))
	m.MIME = []byte("From: Ann <ann@example.org>\r\nTo: " + g.account.Email + "\r\nSubject: Lunch\r\n" +
		"Message-ID: <lunch@example.org>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nShall we meet at noon?\r\n")
	g.graph.PutMail(g.folders["inbox"], m)
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	rows := g.rows(model.FolderInbox)
	if len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
	must(t, s.FetchBody(ctx(), rows[0].ID))
	body, err := g.store.Body(ctx(), rows[0].ID)
	must(t, err)
	if !strings.Contains(string(body), "Shall we meet at noon?") {
		t.Errorf("body %q", body)
	}
	if row, err := g.store.Message(ctx(), rows[0].ID); err != nil || !row.HasBody {
		t.Errorf("row %+v, %v", row, err)
	}
}

// TestGraphOlderFetchesMessagesSharingTheLastSecond: a migrated mailbox with more messages
// received in one second than one batch brings them all in, and then says nothing is left.
func TestGraphOlderFetchesMessagesSharingTheLastSecond(t *testing.T) {
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	at := fixedNow.AddDate(0, 0, -200)
	for i := range 120 {
		g.graph.PutMail(inbox, g.message(fmt.Sprintf("Migrated %d", i), at))
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	var more bool
	for range 3 {
		var err error
		more, err = s.Older(ctx(), g.folder(model.FolderInbox).ID, 50)
		must(t, err)
	}
	if got := len(g.rows(model.FolderInbox)); got != 120 {
		t.Errorf("%d of 120 held", got)
	}
	if more {
		t.Error("more older mail after every message is held")
	}
}

// TestGraphOlderEndsWhenTheLastMessageHasNoDate: messages Graph gives no received time never send
// looking for older mail round for ever, and are brought in too.
func TestGraphOlderEndsWhenTheLastMessageHasNoDate(t *testing.T) {
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	g.graph.PutMail(inbox, g.message("Older A", fixedNow.AddDate(0, 0, -200)))
	g.graph.PutMail(inbox, g.message("Older B", fixedNow.AddDate(0, 0, -201)))
	for _, subject := range []string{"Undated A", "Undated B"} {
		m := g.message(subject, fixedNow.AddDate(0, 0, -300))
		m.Received = time.Time{}
		g.graph.PutMail(inbox, m)
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	more, calls := true, 0
	for more && calls < 10 {
		var err error
		more, err = s.Older(ctx(), g.folder(model.FolderInbox).ID, 1)
		must(t, err)
		calls++
	}
	if more {
		t.Errorf("still more older mail after %d calls", calls)
	}
	want := []string{"Older A", "Older B", "Undated A", "Undated B"}
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, want) {
		t.Errorf("inbox %v", got)
	}
}

func TestGraphOlderAndSearchRowsHaveHeaders(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Recent", fixedNow.Add(-time.Hour)))
	start := g.message("Kickoff", fixedNow.AddDate(0, 0, -300))
	g.graph.PutMail(g.folders["inbox"], start)
	g.graph.PutMail(g.folders["inbox"], g.message("Re: Kickoff", fixedNow.AddDate(0, 0, -200),
		[2]string{"In-Reply-To", start.InternetMessageID}, [2]string{"References", start.InternetMessageID}))
	g.graph.PutMail(g.folders["archive"], g.message("Quarterly numbers", fixedNow.AddDate(-1, 0, 0)))
	g.graph.PutMail(g.folders["archive"], g.message("Quarterly plans", fixedNow.AddDate(0, 0, -120)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)

	more, err := s.Older(ctx(), g.folder(model.FolderInbox).ID, 1)
	must(t, err)
	if !more {
		t.Error("no more older mail after the first")
	}
	if _, err := s.Older(ctx(), g.folder(model.FolderInbox).ID, 5); err != nil {
		t.Fatal(err)
	}
	var reply, kickoff model.MessageRow
	for _, r := range g.rows(model.FolderInbox) {
		switch r.Subject {
		case "Re: Kickoff":
			reply = r
		case "Kickoff":
			kickoff = r
		}
	}
	if reply.From.Email != "ann@example.org" || reply.Thread != kickoff.Thread || kickoff.ID == 0 {
		t.Errorf("reply %+v, kickoff %+v", reply, kickoff)
	}

	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"quarterly"}, Before: fixedNow.AddDate(0, -6, 0)}, 10)
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	row, err := g.store.Message(ctx(), found[0])
	must(t, err)
	if row.Subject != "Quarterly numbers" || row.From.Email != "ann@example.org" || row.MessageIDHeader == "" {
		t.Errorf("found %+v", row)
	}
}

// #107 on Graph: a server search asks Graph what the search says and brings in only what matches
// it, whatever of it KQL cannot say. The days are asked two days wide, as IMAP's are; the
// coordinator keeps to the days.
func TestAGraphServerSearchBringsInOnlyWhatTheSearchSays(t *testing.T) {
	t.Parallel()
	day := fixedNow.AddDate(0, 0, -350)
	yes, no := true, false
	for _, c := range []struct {
		what         string
		q            ServerQuery
		match, other func(m *graphserver.MailMessage)
	}{
		{what: "words", q: ServerQuery{Words: []string{"budget", "plan"}},
			match: func(m *graphserver.MailMessage) { m.Subject = "plan for the budget" },
			other: func(m *graphserver.MailMessage) { m.Subject = "budget" }},
		{what: "subject", q: ServerQuery{Subject: []string{"eval"}},
			match: func(m *graphserver.MailMessage) { m.Subject = "eval notes" },
			other: func(m *graphserver.MailMessage) { m.Subject, m.Preview = "newsletter", "all about eval" }},
		{what: "from", q: ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionFrom},
			match: func(m *graphserver.MailMessage) { m.From = "bo@example.org" },
			other: func(m *graphserver.MailMessage) { m.To = []string{"bo@example.org"} }},
		{what: "to", q: ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionTo},
			match: func(m *graphserver.MailMessage) { m.Cc = []string{"bo@example.org"} },
			other: func(m *graphserver.MailMessage) { m.From = "bo@example.org" }},
		{what: "after", q: ServerQuery{After: day},
			match: func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, 5) },
			other: func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, -5) }},
		{what: "before", q: ServerQuery{Words: []string{"budget"}, Before: day},
			match: func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, -5) },
			other: func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, 5) }},
		{what: "unread", q: ServerQuery{Words: []string{"budget"}, Unread: &yes},
			match: func(m *graphserver.MailMessage) {},
			other: func(m *graphserver.MailMessage) { m.IsRead = true }},
		{what: "read", q: ServerQuery{Words: []string{"budget"}, Unread: &no},
			match: func(m *graphserver.MailMessage) { m.IsRead = true },
			other: func(m *graphserver.MailMessage) {}},
		{what: "flagged", q: ServerQuery{Words: []string{"budget"}, Flagged: &yes},
			match: func(m *graphserver.MailMessage) { m.Flagged = true },
			other: func(m *graphserver.MailMessage) {}},
		// Only read or flag state: nothing KQL can ask, so Graph is asked by filter.
		{what: "only unread", q: ServerQuery{Unread: &yes},
			match: func(m *graphserver.MailMessage) {},
			other: func(m *graphserver.MailMessage) { m.IsRead = true }},
		{what: "only read", q: ServerQuery{Unread: &no},
			match: func(m *graphserver.MailMessage) { m.IsRead = true },
			other: func(m *graphserver.MailMessage) {}},
		{what: "only flagged", q: ServerQuery{Flagged: &yes},
			match: func(m *graphserver.MailMessage) { m.Flagged = true },
			other: func(m *graphserver.MailMessage) {}},
		{what: "only unread and flagged", q: ServerQuery{Unread: &yes, Flagged: &yes},
			match: func(m *graphserver.MailMessage) { m.Flagged = true },
			other: func(m *graphserver.MailMessage) { m.IsRead, m.Flagged = true, true }},
	} {
		t.Run(c.what, func(t *testing.T) {
			g := newGraphMail(t)
			match, other := g.message("budget match", day.AddDate(0, 0, -20)), g.message("budget other", day.AddDate(0, 0, 20))
			c.match(&match)
			c.other(&other)
			g.graph.PutMail(g.folders["inbox"], match)
			g.graph.PutMail(g.folders["inbox"], other)
			s := g.syncer()
			g.sync(s, model.FolderInbox)
			found, err := s.SearchServer(ctx(), c.q, 10)
			must(t, err)
			if len(found) != 1 {
				t.Fatalf("found %v", found)
			}
			row, err := g.store.Message(ctx(), found[0])
			must(t, err)
			if row.MessageIDHeader != strings.Trim(match.InternetMessageID, "<>") {
				t.Errorf("found %q", row.MessageIDHeader)
			}
		})
	}
}

// A server search that finds a message already kept brings in nothing: Graph's $search answers
// with the message's regular id though immutable ones are asked for, and the message is still
// known by its immutable id.
func TestAGraphServerSearchKnowsAMessageAlreadyKept(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("budget plan", fixedNow.Add(-time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}}, 10)
	must(t, err)
	if len(found) != 0 {
		t.Errorf("brought in %v again", found)
	}
	if rows := g.rows(model.FolderInbox); len(rows) != 1 {
		t.Errorf("the Inbox holds %d rows", len(rows))
	}
}

// A message an earlier search kept a second time, under Graph's regular id, is let go of once the
// folder is synced: the folder holds it once, under its immutable id.
func TestAMessageHeldTwiceUnderGraphsTwoIdsIsHeldOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	gid := g.graph.PutMail(g.folders["inbox"], g.message("budget plan", fixedNow.Add(-time.Hour)))
	g.sync(g.own(nil), model.FolderInbox)
	inbox := g.folder(model.FolderInbox)
	kept := g.rows(model.FolderInbox)[0]
	uid, err := g.store.NextGraphUID(ctx(), inbox.ID)
	must(t, err)
	twin := kept
	twin.ID, twin.UID = 0, uid
	_, err = g.store.UpsertGraphMessages(ctx(), inbox.ID, []store.GraphRow{{Row: twin, GraphID: graphserver.RegularID(gid)}})
	must(t, err)
	if n := len(g.rows(model.FolderInbox)); n != 2 {
		t.Fatalf("the twin was not stored: %d rows", n)
	}
	g.sync(g.own(nil), model.FolderInbox)
	rows := g.rows(model.FolderInbox)
	if len(rows) != 1 || rows[0].ID != kept.ID {
		t.Errorf("rows %v, want only %v", rows, kept.ID)
	}
}

// A signed message Graph says has no attachments is not fetched for its paperclip.
func TestAGraphSignedMessageWithoutAttachmentsIsNotFetched(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	m := g.message("Signed", fixedNow.Add(-time.Hour),
		[2]string{"Content-Type", "multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\""})
	m.MIME = []byte("Subject: Signed\r\n\r\nx")
	g.graph.PutMail(g.folders["inbox"], m)
	g.sync(g.syncer(), model.FolderInbox)
	for _, r := range g.graph.Requests() {
		if strings.HasSuffix(r.Path, "/$value") {
			t.Errorf("fetched %s", r.Path)
		}
	}
}

// Graph says a signed message has attachments for its signature alone: the list's paperclip is
// the message's own files, as reading it shows them, before it is read.
func TestAGraphSignedMessagesPaperclipIsItsFilesBeforeItIsRead(t *testing.T) {
	t.Parallel()
	signed := func(inner string) []byte {
		return []byte("From: Ann <ann@example.org>\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" +
			"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
			"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG\r\n--s--\r\n")
	}
	g := newGraphMail(t)
	for subject, inner := range map[string]string{
		"Only text": "Content-Type: text/plain; charset=utf-8\r\n\r\nHello.",
		"With a file": "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nThe numbers.\r\n--m\r\n" +
			"Content-Type: text/csv; name=\"data.csv\"\r\nContent-Disposition: attachment; filename=\"data.csv\"\r\n\r\na,b\r\n--m--",
	} {
		m := g.message(subject, fixedNow.Add(-time.Hour),
			[2]string{"Content-Type", "multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\""})
		m.HasAttachments, m.MIME = true, signed(inner)
		g.graph.PutMail(g.folders["inbox"], m)
	}
	g.sync(g.syncer(), model.FolderInbox)
	got := map[string]bool{}
	for _, r := range g.rows(model.FolderInbox) {
		got[r.Subject] = r.HasAttachment
	}
	if got["Only text"] || !got["With a file"] {
		t.Errorf("paperclips %v", got)
	}
}

// A server search of an account with more folders than a search takes asks Graph in at most that
// many, as IMAP's does.
func TestAGraphServerSearchAsksInAtMostMaxFolders(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for i := range maxFolders + 5 {
		folders = append(folders, model.Folder{Path: fmt.Sprintf("Many %d", i), Name: fmt.Sprintf("Many %d", i), Kind: model.FolderOther})
	}
	must(t, g.store.ReplaceFolders(ctx(), g.account.ID, folders))
	folders, err = g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for _, f := range folders {
		if strings.HasPrefix(f.Path, "Many ") {
			must(t, g.store.SetGraphFolder(ctx(), f.ID, g.graph.AddMailFolder(graphserver.MailFolder{Name: f.Name}), ""))
		}
	}
	before := len(g.graph.Requests())
	_, err = s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}}, 10)
	must(t, err)
	asked := 0
	for _, r := range g.graph.Requests()[before:] {
		if strings.Contains(r.Path, "/messages?") && strings.Contains(r.Path, "search=") {
			asked++
		}
	}
	if asked == 0 || asked > maxFolders {
		t.Fatalf("asked in %d folders", asked)
	}
}

// refreshed runs one refresh of the account through the coordinator and is how it went.
func (g *graphMail) refreshed() AccountRefresh {
	g.t.Helper()
	must(g.t, g.c.StartPaused(ctx()))
	r, err := g.c.RefreshAccount(ctx(), g.account.ID, time.Now().Add(time.Minute))
	must(g.t, err)
	return r
}

func TestA403WithoutMailConsentAsksToSignInAgain(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t, "https://graph.microsoft.com/Calendars.ReadWrite", "offline_access")
	g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	r := g.refreshed()
	if !r.Failed || r.Code != "needs_sign_in" {
		t.Errorf("refresh %+v", r)
	}
	if state, _, err := g.c.SyncState(ctx(), g.account.ID); err != nil || state != StateSignInNeeded {
		t.Errorf("state %q, %v", state, err)
	}
}

func TestMailBlockedLeavesCalendarsAlone(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.AddCalendar(graphserver.Calendar{Name: "Calendar", Default: true})
	g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	r := g.refreshed()
	if !r.Failed || r.Code != "graph.mail_blocked" {
		t.Errorf("refresh %+v", r)
	}
	if state, _, err := g.c.SyncState(ctx(), g.account.ID); err != nil || state == StateSignInNeeded {
		t.Errorf("state %q, %v", state, err)
	}
	// The account's Graph sign-in still works for its calendars.
	c, err := accounts.GraphClient(ctx(), g.accounts, g.account, g.graph.URL, nil)
	must(t, err)
	cals, err := c.Calendars(ctx())
	if err != nil || len(cals) != 1 {
		t.Errorf("calendars %+v, %v", cals, err)
	}
}

// A folder synced over IMAP starts over on Graph whatever its UIDVALIDITY, 1 too: its IMAP mail
// never stays beside the same mail synced over Graph.
func TestAnIMAPFolderWithUIDValidityOneStartsOverOnGraph(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Over Graph", fixedNow.Add(-time.Hour)))
	must(t, g.store.ReplaceFolders(ctx(), g.account.ID, []model.Folder{
		{Path: "INBOX", Name: "INBOX", Kind: model.FolderInbox, UIDValidity: 1, Delimiter: "/"},
	}))
	_, err := g.store.UpsertMessages(ctx(), g.folderAt("INBOX").ID, []model.MessageRow{{UID: 5, Thread: "t",
		Subject: "Over IMAP", Date: fixedNow, InboxClass: model.InboxFocused, ThreadCount: 1}})
	must(t, err)
	g.sync(g.syncer(), model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Over Graph"}) {
		t.Errorf("inbox %v", got)
	}
}

// A draft or a sent item Graph gives no sender is the owner's.
func TestADraftWithoutASenderIsTheOwners(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Plans", To: []string{"bo@example.org"},
		InternetMessageID: "<plans@example.org>", Received: fixedNow.Add(-time.Hour), IsDraft: true})
	g.graph.PutMail(g.folders["sentitems"], graphserver.MailMessage{Subject: "Lunch", To: []string{"bo@example.org"},
		InternetMessageID: "<lunch@example.org>", Received: fixedNow.Add(-time.Hour)})
	s := g.syncer()
	g.sync(s, model.FolderDrafts)
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderSent).ID))
	for _, kind := range []model.FolderKind{model.FolderDrafts, model.FolderSent} {
		rows := g.rows(kind)
		if len(rows) != 1 || !strings.EqualFold(rows[0].From.Email, g.account.Email) {
			t.Errorf("%s holds %+v", kind, rows)
		}
	}
}

// A message the delta names both changed and removed stays when Graph could not say where it is.
func TestAMessageChangedAndRemovedStaysWhenGraphCannotSay(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	gid := g.graph.PutMail(g.folders["inbox"], g.message("Lunch", fixedNow.Add(-time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	held := g.rows(model.FolderInbox)
	// Moved away and back: the delta has it removed and changed.
	_, err := g.other().MoveMessage(ctx(), gid, g.folders["archive"])
	must(t, err)
	_, err = g.other().MoveMessage(ctx(), gid, g.folders["inbox"])
	must(t, err)
	g.graph.FailSubRequestFor(gid, graphserver.Failure{Status: 500})
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	if rows := g.rows(model.FolderInbox); len(rows) != 1 || rows[0].ID != held[0].ID {
		t.Fatalf("inbox %+v, held %+v", rows, held)
	}
}

// renewsWith is a refresher whose every renewal is granted scopes.
type renewsWith struct{ scopes []string }

func (r renewsWith) Refresh(context.Context, model.Secret, accounts.Resource) (oauth.Tokens, error) {
	return oauth.Tokens{Access: model.NewSecret("graph-access-renewed"), Refresh: model.NewSecret("refresh-2"),
		Expires: time.Now().Add(time.Hour), Scopes: r.scopes}, nil
}

// Mail consent taken back while the token held still names it: a 403 is read from a fresh
// token's scopes, so the owner is asked to sign in again rather than told mail is blocked.
func TestConsentRevokedWithinATokensLifeAsksToSignInAgain(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.tokens.Refresher = renewsWith{scopes: []string{"https://graph.microsoft.com/Calendars.ReadWrite", "offline_access"}}
	g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	r := g.refreshed()
	if !r.Failed || r.Code != "needs_sign_in" {
		t.Errorf("refresh %+v", r)
	}
}

// A sync cut short right after it stored new rows leaves none without its Graph id, and the next
// sync stores no second row of the same message.
func TestASyncCutShortAfterStoringLeavesNoDouble(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Lunch", fixedNow.Add(-time.Hour)))
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	s := g.own(nil)
	must(t, s.SyncFolders(ctx()))
	inbox := g.folder(model.FolderInbox).ID
	s.afterRows = cancel
	_ = s.SyncFolder(run, inbox)
	s.afterRows = nil
	for _, r := range g.rows(model.FolderInbox) {
		if _, ok, err := g.store.GraphIDOf(ctx(), r.ID); err != nil || !ok {
			t.Errorf("%s held without its Graph id (%v)", r.Subject, err)
		}
	}
	must(t, s.SyncFolder(ctx(), inbox))
	if n, err := g.store.HeldIn(ctx(), []model.FolderID{inbox}); err != nil || n != 1 {
		t.Fatalf("%d held, %v", n, err)
	}
}

// subjectsIn is the subjects of the folder's numbered rows, sorted.
func (g *graphMail) subjectsIn(folder model.FolderID) []string {
	g.t.Helper()
	return sortedSubjects(g.rowsIn(folder))
}

// Two folders that swap names on the server keep their rows: each its mail and its mark.
func TestGraphFoldersSwappingNamesKeepTheirMail(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	a := g.graph.AddMailFolder(graphserver.MailFolder{Name: "A"})
	b := g.graph.AddMailFolder(graphserver.MailFolder{Name: "B"})
	g.graph.PutMail(a, g.message("In A", fixedNow.Add(-time.Hour)))
	g.graph.PutMail(b, g.message("In B", fixedNow.Add(-2*time.Hour)))
	s := g.syncer()
	must(t, s.SyncFolders(ctx()))
	fa, fb := g.folderAt("A"), g.folderAt("B")
	_, err := g.c.SetFavorite(ctx(), fa.ID, true)
	must(t, err)
	must(t, s.SyncFolder(ctx(), fa.ID))
	must(t, s.SyncFolder(ctx(), fb.ID))
	other := g.other()
	must(t, other.RenameMailFolder(ctx(), a, "Swap"))
	must(t, other.RenameMailFolder(ctx(), b, "A"))
	must(t, other.RenameMailFolder(ctx(), a, "B"))
	must(t, s.SyncFolders(ctx()))
	nowB, nowA := g.folderAt("B"), g.folderAt("A")
	if nowB.ID != fa.ID || !nowB.IsFavorite || nowA.ID != fb.ID || nowA.IsFavorite {
		t.Fatalf("B is %+v (was A %+v), A is %+v (was B %+v)", nowB, fa, nowA, fb)
	}
	must(t, s.SyncFolder(ctx(), nowA.ID))
	must(t, s.SyncFolder(ctx(), nowB.ID))
	if got := g.subjectsIn(nowB.ID); !slices.Equal(got, []string{"In A"}) {
		t.Errorf("B holds %v", got)
	}
	if got := g.subjectsIn(nowA.ID); !slices.Equal(got, []string{"In B"}) {
		t.Errorf("A holds %v", got)
	}
}

// Folders renamed one into the next's old name (A to B, B to C) keep their rows.
func TestGraphFoldersShiftingNamesKeepTheirMail(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	a := g.graph.AddMailFolder(graphserver.MailFolder{Name: "A"})
	b := g.graph.AddMailFolder(graphserver.MailFolder{Name: "B"})
	g.graph.PutMail(a, g.message("In A", fixedNow.Add(-time.Hour)))
	g.graph.PutMail(b, g.message("In B", fixedNow.Add(-2*time.Hour)))
	s := g.syncer()
	must(t, s.SyncFolders(ctx()))
	fa, fb := g.folderAt("A"), g.folderAt("B")
	_, err := g.c.SetFavorite(ctx(), fb.ID, true)
	must(t, err)
	must(t, s.SyncFolder(ctx(), fa.ID))
	must(t, s.SyncFolder(ctx(), fb.ID))
	other := g.other()
	must(t, other.RenameMailFolder(ctx(), b, "C"))
	must(t, other.RenameMailFolder(ctx(), a, "B"))
	must(t, s.SyncFolders(ctx()))
	nowB, nowC := g.folderAt("B"), g.folderAt("C")
	if nowB.ID != fa.ID || nowB.IsFavorite || nowC.ID != fb.ID || !nowC.IsFavorite {
		t.Fatalf("B is %+v (was A %+v), C is %+v (was B %+v)", nowB, fa, nowC, fb)
	}
	must(t, s.SyncFolder(ctx(), nowB.ID))
	must(t, s.SyncFolder(ctx(), nowC.ID))
	if got := g.subjectsIn(nowB.ID); !slices.Equal(got, []string{"In A"}) {
		t.Errorf("B holds %v", got)
	}
	if got := g.subjectsIn(nowC.ID); !slices.Equal(got, []string{"In B"}) {
		t.Errorf("C holds %v", got)
	}
}

// folderNamed is the account's folder with the name.
func (g *graphMail) folderNamed(name string) model.Folder {
	g.t.Helper()
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(g.t, err)
	for _, f := range folders {
		if f.Name == name {
			return f
		}
	}
	g.t.Fatalf("no folder named %s", name)
	return model.Folder{}
}

// A folder whose name holds the path's delimiter is one folder, never one under another, here
// and on the server through moves and renames.
func TestAGraphFolderNameWithASlashIsOneFolder(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.AddMailFolder(graphserver.MailFolder{Name: "Q1"})
	q := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Q1/Q2"})
	work := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Work"})
	s := g.queueOn(nil)
	all, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	q1, slashed := g.folderNamed("Q1"), g.folderNamed("Q1/Q2")
	if q1.ID == slashed.ID {
		t.Fatal("one folder for both")
	}
	if parent, ok := ParentOf(slashed, all); ok {
		t.Fatalf("Q1/Q2 is under %d", parent)
	}
	_, err = g.c.MoveFolder(ctx(), slashed.ID, &[]model.FolderID{g.folderNamed("Work").ID}[0])
	must(t, err)
	must(t, s.RunActions(ctx()))
	listed, err := g.other().MailFolders(ctx())
	must(t, err)
	for _, f := range listed {
		if f.ID == q && (f.DisplayName != "Q1/Q2" || f.ParentID != work) {
			t.Fatalf("on the server %+v", f)
		}
	}
	must(t, s.SyncFolders(ctx()))
	all, err = g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	moved := g.folderNamed("Q1/Q2")
	if parent, ok := ParentOf(moved, all); !ok || parent != g.folderNamed("Work").ID || moved.ID != slashed.ID {
		t.Fatalf("moved %+v under %d (%v)", moved, parent, ok)
	}
	_, err = g.c.RenameFolder(ctx(), moved.ID, "Kvartal två")
	must(t, err)
	must(t, s.RunActions(ctx()))
	listed, err = g.other().MailFolders(ctx())
	must(t, err)
	for _, f := range listed {
		if f.ID == q && f.DisplayName != "Kvartal två" {
			t.Fatalf("renamed on the server %+v", f)
		}
	}
}

// countedRenewals is a refresher granted scopes that counts its renewals.
type countedRenewals struct {
	scopes []string
	n      *atomic.Int32
}

func (r countedRenewals) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.n.Add(1)
	return renewsWith{scopes: r.scopes}.Refresh(ctx, refresh, res)
}

// An account whose organization blocks its mail is told so on every sync, but its token is
// renewed to read its scopes at most once a while: each renewal drops the token its calendars use.
func TestABlockedAccountRenewsItsTokenAtMostOnceAWhile(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	renewals := &atomic.Int32{}
	g.tokens.Refresher = countedRenewals{scopes: mailConsent, n: renewals}
	now := fixedNow
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return now }}, g.graph.URL)
	t.Cleanup(s.Retire)
	blocked := func() {
		t.Helper()
		g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
		if err := s.SyncFolders(ctx()); !errors.Is(err, ErrMailBlocked) {
			t.Fatalf("SyncFolders: %v", err)
		}
	}
	for range 5 {
		blocked()
		now = now.Add(time.Minute)
	}
	if n := renewals.Load(); n != 1 {
		t.Fatalf("renewed %d times", n)
	}
	now = now.Add(24 * time.Hour)
	blocked()
	if n := renewals.Load(); n != 2 {
		t.Fatalf("renewed %d times after a day", n)
	}
}

// A folder Graph no longer has, giving way to one renamed to its path, tells the mail it drops.
func TestAFolderGivingWayTellsTheMailItDrops(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	receipts := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Receipts"})
	bills := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Bills"})
	g.graph.PutMail(receipts, g.message("Paid", fixedNow.Add(-time.Hour)))
	var told []Change
	s := g.own(func(c Change) { told = append(told, c) })
	must(t, s.SyncFolders(ctx()))
	held := g.folderAt("Receipts")
	must(t, s.SyncFolder(ctx(), held.ID))
	rows, err := g.store.FolderIndexRange(ctx(), held.ID, 1, math.MaxUint32, math.MaxInt)
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("Receipts holds %v", rows)
	}
	must(t, g.other().DeleteMailFolder(ctx(), receipts))
	must(t, g.other().RenameMailFolder(ctx(), bills, "Receipts"))
	told = nil
	must(t, s.SyncFolders(ctx()))
	for _, id := range rows {
		if !slices.ContainsFunc(told, func(c Change) bool { return c.Folder == held.ID && slices.Contains(c.Removed, id) }) {
			t.Fatalf("%d dropped untold: %+v", id, told)
		}
	}
}

// Several held messages' states changed on Graph at once all land at the next sync, and a mark
// Graph does not carry (phishing) is kept.
func TestDeltaStatesChangedTogetherAllLand(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	read := g.graph.PutMail(g.folders["inbox"], g.message("Read", fixedNow.Add(-time.Hour)))
	both := g.graph.PutMail(g.folders["inbox"], g.message("Both", fixedNow.Add(-2*time.Hour)))
	g.graph.PutMail(g.folders["inbox"], g.message("Alone", fixedNow.Add(-3*time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	var bothID model.MessageID
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == "Both" {
			bothID = r.ID
		}
	}
	held, err := g.store.FlagsOf(ctx(), []model.MessageID{bothID})
	must(t, err)
	must(t, g.store.SetHeldFlags(ctx(), map[model.MessageID]store.FlagWrite{bothID: {Was: held[bothID], To: store.HeldFlags{Phishing: true}}}))
	g.graph.MarkMail(read, true, false)
	g.graph.MarkMail(both, true, true)
	g.sync(s, model.FolderInbox)
	want := map[string][3]bool{"Read": {true, false, false}, "Both": {true, true, true}, "Alone": {false, false, false}}
	var changed []model.MessageID
	for _, r := range g.rows(model.FolderInbox) {
		if got := [3]bool{r.IsRead, r.IsFlagged, r.IsPhishing}; got != want[r.Subject] {
			t.Errorf("%s: read, flagged, phishing %v, want %v", r.Subject, got, want[r.Subject])
		}
		if r.Subject != "Alone" {
			changed = append(changed, r.ID)
		}
	}
	told := g.r.changed(g.folder(model.FolderInbox).ID)
	for _, id := range changed {
		if !slices.Contains(told, id) {
			t.Errorf("%v not told changed (told %v)", id, told)
		}
	}
}

// A delta page of several new messages, then one of several removed and changed, all land: each
// new one under a uid of its own, each removed one gone, each changed one changed.
func TestDeltaPagesOfSeveralAllLand(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	ids := map[string]string{}
	for i, subject := range []string{"A", "B", "C", "D", "E"} {
		ids[subject] = g.graph.PutMail(inbox, g.message(subject, fixedNow.Add(-time.Duration(i+1)*time.Hour)))
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	uids := map[uint32]bool{}
	for _, r := range g.rows(model.FolderInbox) {
		uids[r.UID] = true
	}
	if len(uids) != 5 || uids[0] {
		t.Fatalf("uids %v", uids)
	}
	g.graph.RemoveMail(ids["A"])
	g.graph.RemoveMail(ids["C"])
	g.graph.MarkMail(ids["B"], true, false)
	g.graph.MarkMail(ids["E"], false, true)
	g.sync(s, model.FolderInbox)
	got := map[string][2]bool{}
	for _, r := range g.rows(model.FolderInbox) {
		got[r.Subject] = [2]bool{r.IsRead, r.IsFlagged}
	}
	want := map[string][2]bool{"B": {true, false}, "D": {false, false}, "E": {false, true}}
	if !maps.Equal(got, want) {
		t.Errorf("held %v, want %v", got, want)
	}
}

// TestGraphOlderDoesNotListHeldPagesTwice: a look for older mail that runs out of pages with
// fewer new messages than asked leaves the cursor past the held pages it listed, so the next look
// starts where the listing stopped instead of listing them all again.
func TestGraphOlderDoesNotListHeldPagesTwice(t *testing.T) {
	g := newGraphMail(t)
	inbox := g.folders["inbox"]
	for i := range 210 {
		g.graph.PutMail(inbox, g.message(fmt.Sprintf("Held %d", i), fixedNow.Add(-time.Hour-time.Duration(i)*time.Minute)))
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	folder := g.folder(model.FolderInbox).ID
	must(t, g.store.SetHeldSince(ctx(), folder, fixedNow.Add(-10*time.Minute)))
	g.graph.PutMail(inbox, g.message("New", fixedNow.Add(-30*time.Minute)))
	g.graph.PutMail(inbox, g.message("Old", fixedNow.AddDate(0, 0, -200)))
	g.graph.SetMailPageSize(1)
	before := len(g.graph.Requests())
	more, err := s.Older(ctx(), folder, 5)
	must(t, err)
	first := len(g.graph.Requests()) - before
	if !more {
		t.Fatal("no more older mail after a listing cut short")
	}
	before = len(g.graph.Requests())
	_, err = s.Older(ctx(), folder, 5)
	must(t, err)
	if second := len(g.graph.Requests()) - before; second*4 > first {
		t.Errorf("%d requests, then %d: the held pages were listed again", first, second)
	}
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Contains(got, "Old") || !slices.Contains(got, "New") {
		t.Errorf("held %d, without New or Old", len(got))
	}
}
