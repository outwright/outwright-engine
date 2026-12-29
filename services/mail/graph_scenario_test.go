// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/outwright/outwright-engine/adapters/retry"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// ownPaged is a syncer of the account outside the coordinator whose Graph client follows at most
// pages pages of a listing.
func (g *graphMail) ownPaged(pages int) *GraphSyncer {
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, graphPages: pages}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	return s
}

// ownSized is a syncer of the account outside the coordinator, following outside messages at a
// time before the window.
func (g *graphMail) ownSized(outside int) *GraphSyncer {
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, outsideWindow: outside}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	return s
}

// TestAGraphAccountsMail is an account whose mail is Graph's: its folders, its Inbox and what
// changes in it, mail from before the window, searching the server, and what a sync cut short or
// answered with a failure leaves.
func TestAGraphAccountsMail(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	inbox, archive := g.folders["inbox"], g.folders["archive"]
	var told []Change
	var onChange func(Change)
	s := g.own(func(c Change) {
		told = append(told, c)
		if onChange != nil {
			onChange(c)
		}
	})
	inboxID := func() model.FolderID { return g.folder(model.FolderInbox).ID }

	// 1. A first sync reads the folders (no Outbox) and the Inbox within the window, newest first
	// with each one's read and flag, and tells what it added; synced again, the rows keep their
	// ids and uids.
	read := g.message("Lunch", fixedNow.Add(-time.Hour))
	read.IsRead = true
	flagged := g.message("Plans", fixedNow.Add(-2*time.Hour))
	flagged.Flagged = true
	first := g.message("Plan", fixedNow.Add(-3*time.Hour))
	first.ConversationID = "conversation-1"
	lunch := g.graph.PutMail(inbox, read)
	plansGraph := g.graph.PutMail(inbox, flagged)
	g.graph.PutMail(inbox, first)
	g.graph.PutMail(inbox, g.message("Long ago", fixedNow.AddDate(0, 0, -200)))
	g.sync(s, model.FolderInbox)
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	kinds := map[model.FolderKind]bool{}
	for _, f := range folders {
		kinds[f.Kind] = true
		if f.Name == "Outbox" {
			t.Error("the Outbox is shown")
		}
	}
	for _, k := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash, model.FolderJunk, model.FolderArchive} {
		if !kinds[k] {
			t.Errorf("no %s folder", k)
		}
	}
	rows := g.rows(model.FolderInbox)
	if got := sortedSubjects(rows); !slices.Equal(got, []string{"Lunch", "Plan", "Plans"}) {
		t.Fatalf("inbox %v", got)
	}
	for _, r := range rows {
		if r.From.Email != "ann@example.org" || r.UID == 0 || r.Preview == "" ||
			r.Subject == "Lunch" && (!r.IsRead || r.IsFlagged) || r.Subject == "Plans" && (r.IsRead || !r.IsFlagged) {
			t.Errorf("row %+v", r)
		}
	}
	var added []model.MessageID
	for _, c := range told {
		if c.Folder == inboxID() && c.Synced {
			added = append(added, c.Added...)
		}
	}
	if len(added) != 3 {
		t.Errorf("told added %v", added)
	}
	g.sync(s, model.FolderInbox)
	if again := g.rows(model.FolderInbox); len(again) != 3 || again[0].ID != rows[0].ID || again[0].UID != rows[0].UID || again[2].ID != rows[2].ID {
		t.Errorf("after a second sync %+v, before %+v", again, rows)
	}

	// 2. A sent item without headers joins its thread, with the owner as sender; a draft or a sent
	// item Graph gives no sender is the owner's; a draft with no number of its own is adopted.
	g.graph.PutMail(g.folders["sentitems"], graphserver.MailMessage{Subject: "Re: Plan", From: g.account.Email,
		To: []string{"ann@example.org"}, Cc: []string{"bo@example.org"}, InternetMessageID: "<reply-1@example.org>",
		ConversationID: "conversation-1", Received: fixedNow.Add(-time.Hour)})
	g.graph.PutMail(g.folders["sentitems"], graphserver.MailMessage{Subject: "Lunch plans", To: []string{"bo@example.org"},
		InternetMessageID: "<lunch-plans@example.org>", Received: fixedNow.Add(-90 * time.Minute)})
	g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Unsent", To: []string{"bo@example.org"},
		InternetMessageID: "<unsent@example.org>", Received: fixedNow.Add(-time.Hour), IsDraft: true})
	local := g.localDraft(0, draftData(t, ""), "draft1@example.org")
	g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Plans", From: g.account.Email,
		To: []string{"bo@example.org"}, InternetMessageID: "<draft1@example.org>", Received: fixedNow, IsDraft: true})
	for _, kind := range []model.FolderKind{model.FolderSent, model.FolderDrafts} {
		must(t, s.SyncFolder(ctx(), g.folder(kind).ID))
	}
	sent := g.rows(model.FolderSent)
	if len(sent) != 2 {
		t.Fatalf("sent %+v", sent)
	}
	var planThread model.ThreadID
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == "Plan" {
			planThread = r.Thread
		}
	}
	for _, r := range sent {
		if !strings.EqualFold(r.From.Email, g.account.Email) {
			t.Errorf("sent row %+v", r)
		}
		if r.Subject == "Re: Plan" && (len(r.To) != 1 || r.To[0].Email != "ann@example.org" || len(r.Cc) != 1 ||
			!r.Date.Equal(fixedNow.Add(-time.Hour)) || r.MessageIDHeader == "" || r.Thread != planThread) {
			t.Errorf("reply %+v", r)
		}
	}
	drafts := g.rows(model.FolderDrafts)
	if held, err := g.store.HeldIn(ctx(), []model.FolderID{g.folder(model.FolderDrafts).ID}); err != nil || held != 2 || len(drafts) != 2 ||
		!slices.ContainsFunc(drafts, func(r model.MessageRow) bool { return r.ID == local }) {
		t.Fatalf("drafts held %d (%v): %+v, the local one %d", held, err, drafts, local)
	}

	// 3. Delta: a message marked and flagged elsewhere is told changed; a mark Graph does not carry
	// (phishing) is kept; several states at once, and pages of several new, removed and changed,
	// all land; a message added and removed in one run is left out; an expired delta link starts
	// over; a message Graph says changed and removed stays when it cannot say where it is.
	g.graph.SetMailPageSize(2)
	var plansID model.MessageID
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == "Plans" {
			plansID = r.ID
		}
	}
	held, err := g.store.FlagsOf(ctx(), []model.MessageID{plansID})
	must(t, err)
	must(t, g.store.SetHeldFlags(ctx(), map[model.MessageID]store.FlagWrite{plansID: {Was: held[plansID], To: store.HeldFlags{Phishing: true, Flagged: true}}}))
	g.graph.MarkMail(lunch, true, true)
	g.graph.MarkMail(plansGraph, true, true)
	var fresh []string
	for i, subject := range []string{"New A", "New B", "New C"} {
		fresh = append(fresh, g.graph.PutMail(inbox, g.message(subject, fixedNow.Add(-time.Duration(i+10)*time.Minute))))
	}
	g.sync(s, model.FolderInbox)
	want := map[string][3]bool{"Lunch": {true, true, false}, "Plans": {true, true, true}, "Plan": {false, false, false},
		"New A": {false, false, false}, "New B": {false, false, false}, "New C": {false, false, false}}
	uids := map[uint32]bool{}
	for _, r := range g.rows(model.FolderInbox) {
		uids[r.UID] = true
		if got := [3]bool{r.IsRead, r.IsFlagged, r.IsPhishing}; got != want[r.Subject] {
			t.Errorf("%s: read, flagged, phishing %v, want %v", r.Subject, got, want[r.Subject])
		}
	}
	if len(uids) != 6 || uids[0] {
		t.Errorf("uids %v", uids)
	}
	if changed := told[len(told)-1:]; !slices.ContainsFunc(told, func(c Change) bool { return c.Folder == inboxID() && len(c.Changed) >= 2 }) {
		t.Errorf("told %+v", changed)
	}
	g.graph.RemoveMail(fresh[0])
	g.graph.RemoveMail(fresh[2])
	g.graph.MarkMail(fresh[1], true, false)
	g.sync(s, model.FolderInbox)
	got := map[string][2]bool{}
	for _, r := range g.rows(model.FolderInbox) {
		got[r.Subject] = [2]bool{r.IsRead, r.IsFlagged}
	}
	if got["New A"] != [2]bool{} || len(got) != 4 || got["New B"] != [2]bool{true, false} {
		t.Errorf("held %v", got)
	}
	// Added and removed within one run: gone when the run is over, never left half held.
	g.graph.SetMailPageSize(1)
	var brief string
	onChange = func(c Change) {
		if len(c.Added) > 0 && brief != "" {
			g.graph.RemoveMail(brief)
			brief = ""
		}
	}
	brief = g.graph.PutMail(inbox, g.message("Brief", fixedNow.Add(-20*time.Minute)))
	never := g.graph.PutMail(inbox, g.message("Never held", fixedNow.Add(-21*time.Minute)))
	g.graph.RemoveMail(never)
	g.graph.PutMail(inbox, g.message("Stays", fixedNow.Add(-22*time.Minute)))
	must(t, s.SyncFolder(ctx(), inboxID()))
	must(t, s.SyncFolder(ctx(), inboxID()))
	onChange = nil
	g.graph.SetMailPageSize(2)
	if subjects := sortedSubjects(g.rows(model.FolderInbox)); slices.Contains(subjects, "Brief") || slices.Contains(subjects, "Never held") || !slices.Contains(subjects, "Stays") {
		t.Errorf("inbox %v", subjects)
	}
	// An expired delta link: started over, what is gone is gone and what is new comes.
	gone := g.graph.PutMail(inbox, g.message("Gone", fixedNow.Add(-30*time.Minute)))
	must(t, s.SyncFolder(ctx(), inboxID()))
	g.graph.RemoveMail(gone)
	g.graph.PutMail(inbox, g.message("After expiry", fixedNow.Add(-31*time.Minute)))
	g.graph.FailNextWith(graphserver.Failure{Status: 410, Code: "SyncStateNotFound"})
	must(t, s.SyncFolder(ctx(), inboxID()))
	if subjects := g.subjectsIn(inboxID()); slices.Contains(subjects, "Gone") || !slices.Contains(subjects, "After expiry") {
		t.Errorf("inbox %v", subjects)
	}
	// Moved away and back, Graph cannot say where the message is: it stays.
	held2 := g.rows(model.FolderInbox)
	_, err = g.other().MoveMessage(ctx(), lunch, archive)
	must(t, err)
	_, err = g.other().MoveMessage(ctx(), lunch, inbox)
	must(t, err)
	g.graph.FailSubRequestFor(lunch, graphserver.Failure{Status: 500})
	must(t, s.SyncFolder(ctx(), inboxID()))
	if rows := g.rows(model.FolderInbox); len(rows) != len(held2) {
		t.Fatalf("inbox %d rows, held %d", len(rows), len(held2))
	}
	g.graph.SetMailPageSize(0)

	// 4. The body is read as MIME; a signed message without attachments is not fetched for its
	// paperclip, one Graph says has files only for its signature has the message's own.
	const signedType = "multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\""
	signed := func(inner string) []byte {
		return []byte("From: Ann <ann@example.org>\r\nSubject: s\r\nMIME-Version: 1.0\r\nContent-Type: " + signedType + "\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" +
			"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
			"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG\r\n--s--\r\n")
	}
	mimed := g.message("Noon", fixedNow.Add(-40*time.Minute))
	mimed.MIME = []byte("From: Ann <ann@example.org>\r\nTo: " + g.account.Email + "\r\nSubject: Noon\r\n" +
		"Message-ID: <noon@example.org>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nShall we meet at noon?\r\n")
	g.graph.PutMail(inbox, mimed)
	for subject, inner := range map[string]string{
		"Only text": "Content-Type: text/plain; charset=utf-8\r\n\r\nHello.",
		"With a file": "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nThe numbers.\r\n--m\r\n" +
			"Content-Type: text/csv; name=\"data.csv\"\r\nContent-Disposition: attachment; filename=\"data.csv\"\r\n\r\na,b\r\n--m--",
	} {
		m := g.message(subject, fixedNow.Add(-45*time.Minute), [2]string{"Content-Type", signedType})
		m.HasAttachments, m.MIME = true, signed(inner)
		g.graph.PutMail(inbox, m)
	}
	unfiles := g.message("Signed bare", fixedNow.Add(-46*time.Minute), [2]string{"Content-Type", signedType})
	unfiles.MIME = []byte("Subject: Signed\r\n\r\nx")
	g.graph.PutMail(inbox, unfiles)
	valueFetches := func() int {
		n := 0
		for _, r := range g.graph.Requests() {
			if strings.HasSuffix(r.Path, "/$value") {
				n++
			}
		}
		return n
	}
	must(t, s.SyncFolder(ctx(), inboxID()))
	clips := map[string]bool{}
	var noon model.MessageID
	for _, r := range g.rows(model.FolderInbox) {
		clips[r.Subject] = r.HasAttachment
		if r.Subject == "Noon" {
			noon = r.ID
		}
	}
	if clips["Only text"] || !clips["With a file"] || clips["Signed bare"] {
		t.Errorf("paperclips %v", clips)
	}
	if valueFetches() != 2 {
		t.Errorf("%d bodies fetched for the paperclips, want the two with attachments", valueFetches())
	}
	must(t, s.FetchBody(ctx(), noon))
	if body, err := g.store.Body(ctx(), noon); err != nil || !strings.Contains(string(body), "Shall we meet at noon?") {
		t.Errorf("body %q, %v", body, err)
	}

	// 5. A folder renamed on the server keeps its row, its favorite mark and the mail and folder
	// under it; two swapping names keep theirs; one giving way to another renamed to its path tells
	// the mail it drops.
	projects := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Projects"})
	year := g.graph.AddMailFolder(graphserver.MailFolder{Name: "2026", Parent: projects})
	g.graph.PutMail(year, g.message("Budget", fixedNow.Add(-time.Hour)))
	a := g.graph.AddMailFolder(graphserver.MailFolder{Name: "A"})
	b := g.graph.AddMailFolder(graphserver.MailFolder{Name: "B"})
	g.graph.PutMail(a, g.message("In A", fixedNow.Add(-time.Hour)))
	g.graph.PutMail(b, g.message("In B", fixedNow.Add(-2*time.Hour)))
	receipts := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Receipts"})
	bills := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Bills"})
	g.graph.PutMail(receipts, g.message("Paid", fixedNow.Add(-time.Hour)))
	must(t, s.SyncFolders(ctx()))
	top, under, fa, fb, held3 := g.folderAt("Projects"), g.folderAt("Projects/2026"), g.folderAt("A"), g.folderAt("B"), g.folderAt("Receipts")
	for _, f := range []model.Folder{top, fa} {
		_, err := g.c.SetFavorite(ctx(), f.ID, true)
		must(t, err)
	}
	for _, f := range []model.Folder{under, fa, fb, held3} {
		must(t, s.SyncFolder(ctx(), f.ID))
	}
	heldBudget := g.rowsIn(under.ID)
	if len(heldBudget) != 1 {
		t.Fatalf("held %+v", heldBudget)
	}
	receiptRows, err := g.store.FolderIndexRange(ctx(), held3.ID, 1, math.MaxUint32, math.MaxInt)
	must(t, err)
	other := g.other()
	must(t, other.RenameMailFolder(ctx(), projects, "Work"))
	must(t, other.RenameMailFolder(ctx(), a, "Swap"))
	must(t, other.RenameMailFolder(ctx(), b, "A"))
	must(t, other.RenameMailFolder(ctx(), a, "B"))
	must(t, other.DeleteMailFolder(ctx(), receipts))
	must(t, other.RenameMailFolder(ctx(), bills, "Receipts"))
	told = nil
	must(t, s.SyncFolders(ctx()))
	if renamed, moved := g.folderAt("Work"), g.folderAt("Work/2026"); renamed.ID != top.ID || !renamed.IsFavorite || moved.ID != under.ID {
		t.Errorf("renamed %+v (was %+v), the folder under it %+v", renamed, top, moved)
	}
	must(t, s.SyncFolder(ctx(), under.ID))
	if now := g.rowsIn(under.ID); len(now) != 1 || now[0].ID != heldBudget[0].ID {
		t.Errorf("its mail %+v, was %+v", now, heldBudget)
	}
	nowB, nowA := g.folderAt("B"), g.folderAt("A")
	if nowB.ID != fa.ID || !nowB.IsFavorite || nowA.ID != fb.ID || nowA.IsFavorite {
		t.Fatalf("B is %+v (was A %+v), A is %+v (was B %+v)", nowB, fa, nowA, fb)
	}
	must(t, s.SyncFolder(ctx(), nowA.ID))
	must(t, s.SyncFolder(ctx(), nowB.ID))
	if g.subjectsIn(nowB.ID)[0] != "In A" || g.subjectsIn(nowA.ID)[0] != "In B" {
		t.Errorf("B holds %v, A holds %v", g.subjectsIn(nowB.ID), g.subjectsIn(nowA.ID))
	}
	for _, id := range receiptRows {
		if !slices.ContainsFunc(told, func(c Change) bool { return c.Folder == held3.ID && slices.Contains(c.Removed, id) }) {
			t.Fatalf("%d dropped untold: %+v", id, told)
		}
	}

	// 6. A first sync cut short after its first page resumes from there with the delta started
	// once; one cut short right after it stored rows leaves none without its Graph id and no
	// double.
	reports := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Reports"})
	for i, subject := range []string{"One", "Two", "Three"} {
		g.graph.PutMail(reports, g.message(subject, fixedNow.Add(-time.Duration(i+1)*time.Hour)))
	}
	must(t, s.SyncFolders(ctx()))
	g.graph.SetMailPageSize(1)
	cutShort, cancel := context.WithCancel(ctx())
	defer cancel()
	onChange = func(c Change) {
		if len(c.Added) > 0 {
			cancel()
		}
	}
	rep := g.folderAt("Reports").ID
	if err := s.SyncFolder(cutShort, rep); err == nil {
		t.Fatal("a sync cut short worked")
	}
	onChange = nil
	if n := len(g.rowsIn(rep)); n != 1 {
		t.Fatalf("%d held after the first page", n)
	}
	must(t, s.SyncFolder(ctx(), rep))
	if got := g.subjectsIn(rep); !slices.Equal(got, []string{"One", "Three", "Two"}) {
		t.Fatalf("reports %v", got)
	}
	g.graph.SetMailPageSize(0)
	starts := 0
	for _, r := range g.graph.Requests() {
		if strings.Contains(r.Path, reports+"/messages/delta") && !strings.Contains(r.Path, "token=") {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("the delta was started %d times", starts)
	}
	g.graph.PutMail(reports, g.message("Four", fixedNow.Add(-4*time.Hour)))
	storedCut, cancelStored := context.WithCancel(ctx())
	defer cancelStored()
	s.afterRows = cancelStored
	_ = s.SyncFolder(storedCut, rep)
	s.afterRows = nil
	for _, r := range g.rowsIn(rep) {
		if _, ok, err := g.store.GraphIDOf(ctx(), r.ID); err != nil || !ok {
			t.Errorf("%s held without its Graph id (%v)", r.Subject, err)
		}
	}
	must(t, s.SyncFolder(ctx(), rep))
	if n, err := g.store.HeldIn(ctx(), []model.FolderID{rep}); err != nil || n != 4 {
		t.Fatalf("%d held, %v", n, err)
	}

	// 7. Mail from before the window: Older brings it a page at a time, newest first, to the end;
	// messages sharing the last second all come; messages Graph gives no received time end the
	// search and are brought too; what Graph marked, moved or removed meanwhile is followed, a part
	// of the held mail each sync, the oldest too; a look that ran out of pages does not list the
	// held pages again.
	archiveID := g.folder(model.FolderArchive).ID
	g.graph.PutMail(archive, g.message("Recent", fixedNow.Add(-time.Hour)))
	oldIDs := map[string]string{}
	for i, subject := range []string{"Marked", "Moved", "Deleted"} {
		oldIDs[subject] = g.graph.PutMail(archive, g.message(subject, fixedNow.AddDate(0, 0, -200-i)))
	}
	same := fixedNow.AddDate(0, 0, -250)
	for i := range 5 {
		g.graph.PutMail(archive, g.message(fmt.Sprintf("Migrated %d", i), same))
	}
	for _, subject := range []string{"Undated A", "Undated B"} {
		m := g.message(subject, fixedNow.AddDate(0, 0, -300))
		m.Received = time.Time{}
		g.graph.PutMail(archive, m)
	}
	g.graph.SetMailPageSize(2)
	must(t, s.SyncFolder(ctx(), archiveID))
	if got := g.subjectsIn(archiveID); !slices.Equal(got, []string{"Recent"}) {
		t.Fatalf("archive %v", got)
	}
	more, err := s.Older(ctx(), archiveID, 1)
	must(t, err)
	if !more || len(g.rowsIn(archiveID)) != 2 || g.subjectsIn(archiveID)[0] != "Marked" {
		t.Fatalf("a first look brought %v, more %v", g.subjectsIn(archiveID), more)
	}
	for calls := 0; more && calls < 20; calls++ {
		more, err = s.Older(ctx(), archiveID, 2)
		must(t, err)
	}
	if more || len(g.rowsIn(archiveID)) != 11 {
		t.Fatalf("%d of 11 held, more %v", len(g.rowsIn(archiveID)), more)
	}
	g.graph.MarkMail(oldIDs["Marked"], true, true)
	_, err = g.other().MoveMessage(ctx(), oldIDs["Moved"], inbox)
	must(t, err)
	g.graph.RemoveMail(oldIDs["Deleted"])
	must(t, s.SyncFolder(ctx(), archiveID))
	for _, r := range g.rowsIn(archiveID) {
		if r.Subject == "Marked" && (!r.IsRead || !r.IsFlagged) || r.Subject == "Deleted" {
			t.Errorf("followed %+v", r)
		}
	}
	if !slices.Contains(g.subjectsIn(inboxID()), "Moved") {
		t.Errorf("the message moved to the Inbox is not there: %v", g.subjectsIn(inboxID()))
	}
	// A walk through held mail from before the window, a part a sync: the oldest, removed, goes
	// within as many syncs as the parts, not at the first.
	work := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Old work"})
	var oldest string
	for i := range 7 {
		oldest = g.graph.PutMail(work, g.message(fmt.Sprintf("Old %d", i), fixedNow.AddDate(0, 0, -200).Add(-time.Duration(i)*time.Minute)))
	}
	must(t, s.SyncFolders(ctx()))
	oldWork := g.folderAt("Old work").ID
	small := g.ownSized(3)
	for more, calls := true, 0; more && calls < 20; calls++ {
		more, err = small.Older(ctx(), oldWork, 3)
		must(t, err)
	}
	if n := len(g.rowsIn(oldWork)); n != 7 {
		t.Fatalf("%d of 7 held", n)
	}
	g.graph.RemoveMail(oldest)
	must(t, small.SyncFolder(ctx(), oldWork))
	if n := len(g.rowsIn(oldWork)); n != 7 {
		t.Errorf("the oldest was followed at once: %d held after one sync", n)
	}
	for range 2 {
		must(t, small.SyncFolder(ctx(), oldWork))
	}
	if n := len(g.rowsIn(oldWork)); n != 6 {
		t.Errorf("%d held after three syncs, the oldest removed on Graph is still held", n)
	}
	// A look that runs out of pages (Graph's listing ends after its pages) with fewer new messages than
	// asked starts the next where the listing stopped, not at the held pages again.
	paged := g.ownPaged(3)
	bulk := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Bulk"})
	for i := range 6 {
		g.graph.PutMail(bulk, g.message(fmt.Sprintf("Held %d", i), fixedNow.Add(-time.Hour-time.Duration(i)*time.Minute)))
	}
	must(t, s.SyncFolders(ctx()))
	bulkID := g.folderAt("Bulk").ID
	must(t, s.SyncFolder(ctx(), bulkID))
	must(t, g.store.SetHeldSince(ctx(), bulkID, fixedNow.Add(-10*time.Minute)))
	g.graph.PutMail(bulk, g.message("New in bulk", fixedNow.Add(-30*time.Minute)))
	g.graph.PutMail(bulk, g.message("Older in bulk", fixedNow.AddDate(0, 0, -400)))
	g.graph.SetMailPageSize(1)
	more, err = paged.Older(ctx(), bulkID, 5)
	must(t, err)
	if !more {
		t.Fatal("no more older mail after a listing cut short")
	}
	// Each look goes on from where the last stopped: the held pages are passed once, so the
	// mail past them is reached within as many looks as there are pages to pass.
	for looks := 0; more; looks++ {
		if looks == 4 {
			t.Fatal("the looks list the held pages again and never reach the older mail")
		}
		more, err = paged.Older(ctx(), bulkID, 5)
		must(t, err)
	}
	g.graph.SetMailPageSize(0)
	if subjects := g.subjectsIn(bulkID); !slices.Contains(subjects, "Older in bulk") || !slices.Contains(subjects, "New in bulk") {
		t.Errorf("held %d, without the new or the older", len(subjects))
	}

	// 8. A message held twice under Graph's two ids is held once after the folder is synced; a
	// server search knows a message already kept by its immutable id.
	twinOf := g.graph.PutMail(inbox, g.message("budget plan", fixedNow.Add(-50*time.Minute)))
	must(t, s.SyncFolder(ctx(), inboxID()))
	var kept model.MessageRow
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == "budget plan" {
			kept = r
		}
	}
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}}, 10)
	must(t, err)
	if len(found) != 0 {
		t.Errorf("brought in %v again", found)
	}
	uid, err := g.store.NextGraphUID(ctx(), inboxID())
	must(t, err)
	twin := kept
	twin.ID, twin.UID = 0, uid
	_, err = g.store.UpsertGraphMessages(ctx(), inboxID(), []store.GraphRow{{Row: twin, GraphID: graphserver.RegularID(twinOf)}})
	must(t, err)
	if n := len(slices.DeleteFunc(g.rows(model.FolderInbox), func(r model.MessageRow) bool { return r.Subject != "budget plan" })); n != 2 {
		t.Fatalf("the twin was not stored: %d rows", n)
	}
	must(t, g.own(nil).SyncFolder(ctx(), inboxID()))
	if rows := slices.DeleteFunc(g.rows(model.FolderInbox), func(r model.MessageRow) bool { return r.Subject != "budget plan" }); len(rows) != 1 || rows[0].ID != kept.ID {
		t.Errorf("rows %v, want only %v", rows, kept.ID)
	}

	// 9. A server search of an account with more folders than a search takes asks Graph in at most
	// that many.
	all, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for i := range maxFolders + 5 {
		all = append(all, model.Folder{Path: fmt.Sprintf("Many %d", i), Name: fmt.Sprintf("Many %d", i), Kind: model.FolderOther})
	}
	must(t, g.store.ReplaceFolders(ctx(), g.account.ID, all))
	all, err = g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	for _, f := range all {
		if strings.HasPrefix(f.Path, "Many ") {
			must(t, g.store.SetGraphFolder(ctx(), f.ID, g.graph.AddMailFolder(graphserver.MailFolder{Name: f.Name}), ""))
		}
	}
	before := len(g.graph.Requests())
	_, err = s.SearchServer(ctx(), ServerQuery{Words: []string{"nothing"}}, 10)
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

	// Bodies fetched ahead are requests that can wait (spaced on a server that asked to); the
	// owner's own open is not.
	var mu sync.Mutex
	paced := map[bool]int{}
	answersFirst(s, func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "/$value") {
			mu.Lock()
			paced[retry.IsPaced(r.Context())]++
			mu.Unlock()
		}
		return nil
	})
	_, ahead := g.messageIn(s, "inbox", "Fetched ahead")
	_, opened := g.messageIn(s, "inbox", "Opened")
	fetched, err := s.FetchAhead(ctx(), g.folder(model.FolderInbox).ID, []model.MessageID{ahead}, aheadAsk{Limit: 1 << 20})
	must(t, err)
	must(t, s.FetchBody(ctx(), opened))
	mu.Lock()
	defer mu.Unlock()
	if fetched != 1 || paced[true] != 1 || paced[false] != 1 {
		t.Errorf("kept %d, bodies asked for spaced %d and at once %d, want 1 and 1", fetched, paced[true], paced[false])
	}
}

// TestAGraphServerSearchBringsInOnlyWhatTheSearchSays: a search on the server asks Graph what the
// search says and brings in only what matches it, whatever of it Graph's query language cannot
// say. The days are asked two days wide, as IMAP's are.
func TestAGraphServerSearchBringsInOnlyWhatTheSearchSays(t *testing.T) {
	t.Parallel()
	day := fixedNow.AddDate(0, 0, -350)
	yes, no := true, false
	type change = func(m *graphserver.MailMessage)
	for _, c := range []struct {
		what         string
		q            ServerQuery
		match, other change
	}{
		{"words", ServerQuery{Words: []string{"budget", "plan"}},
			func(m *graphserver.MailMessage) { m.Subject = "plan for the budget" }, func(m *graphserver.MailMessage) { m.Subject = "budget" }},
		{"subject", ServerQuery{Subject: []string{"eval"}},
			func(m *graphserver.MailMessage) { m.Subject = "eval notes" }, func(m *graphserver.MailMessage) { m.Subject, m.Preview = "newsletter", "all about eval" }},
		{"from", ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionFrom},
			func(m *graphserver.MailMessage) { m.From = "bo@example.org" }, func(m *graphserver.MailMessage) { m.To = []string{"bo@example.org"} }},
		{"to", ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionTo},
			func(m *graphserver.MailMessage) { m.Cc = []string{"bo@example.org"} }, func(m *graphserver.MailMessage) { m.From = "bo@example.org" }},
		{"after", ServerQuery{After: day},
			func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, 5) }, func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, -5) }},
		{"before", ServerQuery{Words: []string{"budget"}, Before: day},
			func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, -5) }, func(m *graphserver.MailMessage) { m.Received = day.AddDate(0, 0, 5) }},
		{"unread", ServerQuery{Words: []string{"budget"}, Unread: &yes},
			func(m *graphserver.MailMessage) {}, func(m *graphserver.MailMessage) { m.IsRead = true }},
		{"read", ServerQuery{Words: []string{"budget"}, Unread: &no},
			func(m *graphserver.MailMessage) { m.IsRead = true }, func(m *graphserver.MailMessage) {}},
		{"flagged", ServerQuery{Words: []string{"budget"}, Flagged: &yes},
			func(m *graphserver.MailMessage) { m.Flagged = true }, func(m *graphserver.MailMessage) {}},
		// Only read or flag state: nothing the query language can ask, so Graph is asked by filter.
		{"only unread and flagged", ServerQuery{Unread: &yes, Flagged: &yes},
			func(m *graphserver.MailMessage) { m.Flagged = true }, func(m *graphserver.MailMessage) { m.IsRead, m.Flagged = true, true }},
	} {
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
			t.Errorf("%s: found %v", c.what, found)
			continue
		}
		row, err := g.store.Message(ctx(), found[0])
		must(t, err)
		if row.MessageIDHeader != strings.Trim(match.InternetMessageID, "<>") {
			t.Errorf("%s: found %q", c.what, row.MessageIDHeader)
		}
	}
	// Older mail and a search find a message with its headers: the sender, and the thread the
	// reply it carries joins.
	g := newGraphMail(t)
	start := g.message("Kickoff", fixedNow.AddDate(0, 0, -300))
	g.graph.PutMail(g.folders["inbox"], g.message("Recent", fixedNow.Add(-time.Hour)))
	g.graph.PutMail(g.folders["inbox"], start)
	g.graph.PutMail(g.folders["inbox"], g.message("Re: Kickoff", fixedNow.AddDate(0, 0, -200),
		[2]string{"In-Reply-To", start.InternetMessageID}, [2]string{"References", start.InternetMessageID}))
	g.graph.PutMail(g.folders["archive"], g.message("Quarterly numbers", fixedNow.AddDate(-1, 0, 0)))
	g.graph.PutMail(g.folders["archive"], g.message("Quarterly plans", fixedNow.AddDate(0, 0, -120)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	_, err := s.Older(ctx(), g.folder(model.FolderInbox).ID, 5)
	must(t, err)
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
	if row, err := g.store.Message(ctx(), found[0]); err != nil || row.Subject != "Quarterly numbers" || row.From.Email != "ann@example.org" || row.MessageIDHeader == "" {
		t.Errorf("found %+v, %v", row, err)
	}
}

// TestAGraphAccountsConsentAndBlocks: what a refusal of the account's mail means: consent not
// given or taken back is a sign-in again, a block of the organization's is held and leaves the
// calendars alone, and the token is renewed to find out at most once a while.
func TestAGraphAccountsConsentAndBlocks(t *testing.T) {
	t.Parallel()

	// 1. A 403 without the mail consent asks to sign in again.
	calendarsOnly := []string{"https://graph.microsoft.com/Calendars.ReadWrite", "offline_access"}
	g := newGraphMail(t, calendarsOnly...)
	g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	r := g.refreshed()
	if state, _, err := g.c.SyncState(ctx(), g.account.ID); !r.Failed || r.Code != "needs_sign_in" || err != nil || state != StateSignInNeeded {
		t.Errorf("refresh %+v, state %q, %v", r, state, err)
	}

	// 2. Consent taken back within a token's life: a 403 is read from a fresh token's scopes, so the
	// owner is asked to sign in again rather than told mail is blocked.
	revoked := newGraphMail(t)
	revoked.tokens.Refresher = renewsWith{scopes: calendarsOnly}
	revoked.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	if r := revoked.refreshed(); !r.Failed || r.Code != "needs_sign_in" {
		t.Errorf("refresh %+v", r)
	}

	// 3. Mail the organization blocks is held, not a sign-in; the calendars still work.
	b := newGraphMail(t)
	b.graph.AddCalendar(graphserver.Calendar{Name: "Calendar", Default: true})
	b.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	r = b.refreshed()
	if state, _, err := b.c.SyncState(ctx(), b.account.ID); !r.Failed || r.Code != "graph.mail_blocked" || err != nil || state == StateSignInNeeded {
		t.Errorf("refresh %+v, state %q, %v", r, state, err)
	}
	c, err := accounts.GraphClient(ctx(), b.accounts, b.account, b.graph.URL, nil)
	must(t, err)
	if cals, err := c.Calendars(ctx()); err != nil || len(cals) != 1 {
		t.Errorf("calendars %+v, %v", cals, err)
	}

	// 4. A blocked account is told so on every sync, its token renewed to read its scopes at most
	// once a while: each renewal drops the token its calendars use.
	renewals := &atomic.Int32{}
	b.tokens.Refresher = countedRenewals{scopes: mailConsent, n: renewals}
	now := fixedNow
	s := NewGraphSyncer(Config{Account: b.account, Store: b.store, Accounts: b.accounts, Lock: b.lock,
		Now: func() time.Time { return now }}, b.graph.URL)
	t.Cleanup(s.Retire)
	blocked := func() {
		t.Helper()
		b.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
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

// draftNamed is a draft of its own in Drafts, never saved to the server, its Message-ID id.
func (g *graphMail) draftNamed(id string) model.MessageID {
	g.t.Helper()
	return g.localDraft(0, draftData(g.t, id), id)
}

// lastReport is the report Graph was last given.
func (g *graphMail) lastReport() graphserver.MailReport {
	g.t.Helper()
	all := g.graph.MailReports()
	if len(all) == 0 {
		g.t.Fatal("no report was made")
	}
	return all[len(all)-1]
}

// TestChangesReachGraph is the owner's queued changes over Graph: marks, moves, deletes, reports,
// folders, drafts and sends, each shown at once and replayed in order.
func TestChangesReachGraph(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clockedWith(&now, func(c *Config) { c.reportTries = 3 })
	inboxID := g.folder(model.FolderInbox).ID

	// 1. Read and flagged reach Graph; a folder sync sends the queue first and never takes the
	// server's old state back.
	lunchGraph, lunch := g.inboxMessage(s, "Lunch")
	g.enqueue(model.SetRead(lunch, true))
	g.enqueue(model.SetFlagged(lunch, true))
	must(t, s.RunActions(ctx()))
	if m, ok := g.graph.HeldMail(lunchGraph); !ok || !m.IsRead || !m.Flagged {
		t.Fatalf("Graph has %+v", m)
	}
	g.noneQueued()
	pillsGraph, pills := g.inboxMessage(s, "Pills")
	g.enqueue(model.SetRead(pills, true))
	must(t, s.SyncFolder(ctx(), inboxID))
	if m, _ := g.graph.HeldMail(pillsGraph); !m.IsRead {
		t.Fatal("the folder synced before its queued change went")
	}
	if r, _ := g.harness.message(pills); !r.IsRead {
		t.Fatal("the sync took the server's old state back")
	}

	// 2. A move reaches Graph and the row follows, with its id; a delete goes to Deleted Items and
	// then for good.
	archive := g.folder(model.FolderArchive)
	g.enqueue(model.MoveTo(pills, archive.ID))
	must(t, s.RunActions(ctx()))
	if got := g.folderOf(pillsGraph); got != g.folders["archive"] {
		t.Fatalf("Graph has it in %q", got)
	}
	must(t, s.SyncFolder(ctx(), inboxID))
	must(t, s.SyncFolder(ctx(), archive.ID))
	if r, ok := g.harness.message(pills); !ok || r.Folder != archive.ID {
		t.Fatalf("the row is %+v", r)
	}
	g.enqueue(model.Delete(lunch))
	must(t, s.RunActions(ctx()))
	if got := g.folderOf(lunchGraph); got != g.folders["deleteditems"] {
		t.Fatalf("Graph has it in %q", got)
	}
	if r, ok := g.harness.message(lunch); !ok || r.Folder != g.folder(model.FolderTrash).ID || r.UID == 0 {
		t.Fatalf("the row is %+v", r)
	}
	g.enqueue(model.Delete(lunch))
	must(t, s.RunActions(ctx()))
	if _, ok := g.graph.HeldMail(lunchGraph); ok {
		t.Fatal("Graph still has it")
	}
	g.noneQueued()

	// 3. Moves queued at once, the last into a folder an earlier one took the message to, keep its
	// id: after the run and a sync of each folder it is the same row, in Junk.
	_, chain := g.inboxMessage(s, "Chain")
	junk := g.folder(model.FolderJunk)
	g.enqueue(model.MoveReported(chain, model.FolderJunk, model.ReportJunk))
	g.enqueue(model.MoveTo(chain, archive.ID))
	g.enqueue(model.MoveTo(chain, junk.ID))
	must(t, s.RunActions(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderArchive, model.FolderJunk} {
		must(t, s.SyncFolder(ctx(), g.folder(kind).ID))
	}
	if rows := g.rows(model.FolderJunk); len(rows) != 1 || rows[0].ID != chain {
		t.Fatalf("Junk holds %+v, want %d", rows, chain)
	}
	g.noneQueued()

	// 4. Each report reaches Graph as reportMessage with no move asked, then the message moves as
	// any move; out of Junk to Archive or the Inbox is not junk; phishing on a mail in Junk only
	// reports.
	for _, c := range []struct {
		name   string
		from   string
		action func(id model.MessageID) model.Action
		report string
		to     string
	}{
		{"junk", "inbox", func(id model.MessageID) model.Action { return model.Move(id, model.FolderJunk) }, "junk", "junkemail"},
		{"phishing", "inbox", func(id model.MessageID) model.Action {
			return model.MoveReported(id, model.FolderJunk, model.ReportPhishing)
		}, "phish", "junkemail"},
		{"not junk", "junkemail", func(id model.MessageID) model.Action { return model.Move(id, model.FolderInbox) }, "notJunk", "inbox"},
		{"Junk to Archive", "junkemail", func(id model.MessageID) model.Action { return model.MoveTo(id, archive.ID) }, "notJunk", "archive"},
		{"phishing in Junk", "junkemail", func(id model.MessageID) model.Action {
			return model.MoveReported(id, model.FolderJunk, model.ReportPhishing)
		}, "phish", "junkemail"},
	} {
		gid, id := g.messageIn(s, c.from, "Report "+c.name)
		moves := len(g.graph.Requests())
		g.enqueue(c.action(id))
		must(t, s.RunActions(ctx()))
		if r := g.lastReport(); r.ID != gid || r.Action != c.report || r.Move {
			t.Errorf("%s: report %+v", c.name, r)
		}
		if got := g.folderOf(gid); got != g.folders[c.to] {
			t.Errorf("%s: Graph has it in %q", c.name, got)
		}
		if c.name == "phishing in Junk" {
			for _, r := range g.graph.Requests()[moves:] {
				if r.Method == "POST" && strings.HasSuffix(r.Path, "/move") {
					t.Errorf("moved by %s", r.Path)
				}
			}
		}
		g.noneQueued()
	}

	// 5. A report Graph refuses for good leaves the move to go ahead; one it puts off (a throttle,
	// a 5xx) keeps the change for a retry well past three runs, nothing moved, and goes once Graph
	// takes it, the move after; one that keeps failing gives way to the move after a day.
	for _, status := range []int{403, 400} {
		gid, id := g.messageIn(s, "inbox", fmt.Sprintf("Refused %d", status))
		g.graph.RefuseNextReport(status)
		g.enqueue(model.Move(id, model.FolderJunk))
		_ = s.RunActions(ctx())
		if got := g.folderOf(gid); got != g.folders["junkemail"] || len(g.pending()) != 0 {
			t.Errorf("%d: Graph has it in %q, %d queued", status, got, len(g.pending()))
		}
	}
	for _, status := range []int{429, 503} {
		gid, id := g.messageIn(s, "inbox", fmt.Sprintf("Put off %d", status))
		const runs = 8
		for range runs * lastingPost(status) {
			g.graph.RefuseNextReport(status)
		}
		g.enqueue(model.Move(id, model.FolderJunk))
		for run := range runs {
			_ = s.RunActions(ctx())
			if got := g.folderOf(gid); got != g.folders["inbox"] || len(g.pending()) != 1 {
				t.Fatalf("%d, run %d: Graph has it in %q, %d queued", status, run, got, len(g.pending()))
			}
			now = now.Add(time.Minute)
		}
		must(t, s.RunActions(ctx()))
		if r := g.lastReport(); r.ID != gid || r.Action != "junk" || g.folderOf(gid) != g.folders["junkemail"] {
			t.Fatalf("%d: report %+v, Graph has it in %q", status, r, g.folderOf(gid))
		}
		g.noneQueued()
	}
	failing, failingID := g.messageIn(s, "inbox", "Failing report")
	g.enqueue(model.Move(failingID, model.FolderJunk))
	start := now
	refusedRun := func() {
		for range lastingPost(503) {
			g.graph.RefuseNextReport(503)
		}
		_ = s.RunActions(ctx())
	}
	for range 30 {
		refusedRun()
	}
	// Tries are counted a reportTryGap apart, however often it runs: the tries it holds the move
	// for, then it goes without.
	for range 2 {
		now = now.Add(reportTryGap)
		refusedRun()
		if got := g.folderOf(failing); got != g.folders["inbox"] {
			t.Fatalf("moved %v on", now.Sub(start))
		}
	}
	now = now.Add(reportTryGap)
	refusedRun()
	if got := g.folderOf(failing); got != g.folders["junkemail"] {
		t.Fatalf("Graph has it in %q", got)
	}
	g.noneQueued()

	// 6. Folders: made, renamed and deleted; one made under another at once, in order; a name with
	// a slash is one folder, never one under another, made, moved and renamed; a change Graph
	// refuses is undone and said; a create whose answer was lost is made once.
	made := g.makeFolder("Receipts", nil)
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); !slices.Contains(got, "Receipts") {
		t.Fatalf("Graph has %q", got)
	}
	_, err := g.store.RenameFolder(ctx(), made.ID, "Bills", "Bills", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); !slices.Contains(got, "Bills") || slices.Contains(got, "Receipts") {
		t.Fatalf("Graph has %q", got)
	}
	must(t, s.SyncFolders(ctx()))
	if f := g.folderAt("Bills"); f.ID != made.ID {
		t.Fatalf("the renamed folder is %+v", f)
	}
	must(t, g.store.DeleteFolder(ctx(), made.ID))
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); slices.Contains(got, "Bills") {
		t.Fatalf("Graph has %q", got)
	}
	work := g.makeFolder("Work", nil)
	year := g.makeFolder("2026", &work.ID)
	must(t, s.RunActions(ctx()))
	listed, err := g.other().MailFolders(ctx())
	must(t, err)
	parents, ids := map[string]string{}, map[string]string{}
	for _, f := range listed {
		parents[f.DisplayName], ids[f.DisplayName] = f.ParentID, f.ID
	}
	if ids["Work"] == "" || parents["2026"] != ids["Work"] {
		t.Fatalf("Graph has %+v", listed)
	}
	must(t, s.SyncFolders(ctx()))
	if f, err := g.store.Folder(ctx(), year.ID); err != nil || f.Path != "Work/2026" {
		t.Fatalf("the folder is %+v, %v", f, err)
	}
	quarter, err := g.c.CreateFolder(ctx(), g.account.ID, "Q1/Q2", nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	must(t, s.SyncFolders(ctx()))
	all, err := g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	if f, err := g.store.Folder(ctx(), quarter.ID); err != nil || f.Name != "Q1/Q2" {
		t.Fatalf("the folder is %+v, %v", f, err)
	}
	if parent, ok := ParentOf(g.folderNamed("Q1/Q2"), all); ok {
		t.Fatalf("Q1/Q2 is under %d", parent)
	}
	_, err = g.c.MoveFolder(ctx(), quarter.ID, &work.ID)
	must(t, err)
	must(t, s.RunActions(ctx()))
	must(t, s.SyncFolders(ctx()))
	all, err = g.store.Folders(ctx(), g.account.ID)
	must(t, err)
	if parent, ok := ParentOf(g.folderNamed("Q1/Q2"), all); !ok || parent != work.ID {
		t.Fatalf("moved under %d (%v)", parent, ok)
	}
	_, err = g.c.RenameFolder(ctx(), quarter.ID, "Kvartal två")
	must(t, err)
	must(t, s.RunActions(ctx()))
	renamed := false
	listed, err = g.other().MailFolders(ctx())
	must(t, err)
	for _, f := range listed {
		renamed = renamed || f.DisplayName == "Kvartal två"
	}
	if !renamed {
		t.Fatalf("not renamed on the server: %+v", listed)
	}
	jobs := g.graph.AddMailFolder(graphserver.MailFolder{Name: "Jobs"})
	must(t, s.SyncFolders(ctx()))
	jobsFolder := g.folderAt("Jobs")
	_, err = g.store.RenameFolder(ctx(), jobsFolder.ID, "Careers", "Careers", nil, "")
	must(t, err)
	g.graph.FailNextWith(graphserver.Failure{Status: 400, Code: "ErrorInvalidRequest"})
	must(t, s.RunActions(ctx()))
	if got := g.journal.givenUp(); len(got) == 0 {
		t.Errorf("a refused folder change was not said: %v", got)
	}
	if f, err := g.store.Folder(ctx(), jobsFolder.ID); err != nil || f.Path != "Jobs" {
		t.Fatalf("the folder is %+v, %v", f, err)
	}
	_ = jobs
	lost := g.makeFolder("Lost answer", nil)
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	must(t, s.RunActions(ctx()))
	n := 0
	for _, name := range g.graphFolderNames() {
		if name == "Lost answer" {
			n++
		}
	}
	must(t, s.SyncFolders(ctx()))
	if f := g.folderAt("Lost answer"); n != 1 || f.ID != lost.ID {
		t.Fatalf("Graph has the folder %d times, the folder is %+v", n, f)
	}
	g.noneQueued()

	// 7. A draft saved is one copy in Graph's Drafts, replaced when saved again; a save whose
	// answer was lost is made once; sent, its server draft is deleted and Sent holds the one copy.
	saved := g.draftNamed("saved@example.org")
	g.enqueue(model.SaveDraft(saved))
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<saved@example.org>"); len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	changed, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
		Subject: "Plans changed", TextBody: "See you at one", Date: fixedNow, MessageID: "saved@example.org"}, true)
	must(t, err)
	g.keepBody(nil, saved, changed)
	g.enqueue(model.SaveDraft(saved))
	must(t, s.RunActions(ctx()))
	found := g.withMessageID(g.folders["drafts"], "<saved@example.org>")
	if m, _ := g.graph.HeldMail(found[0]); len(found) != 1 || m.Subject != "Plans changed" {
		t.Fatalf("Drafts holds %q", found)
	}
	twice := g.draftNamed("twice@example.org")
	g.enqueue(model.SaveDraft(twice))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<twice@example.org>"); len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	g.enqueue(model.Send(saved))
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<saved@example.org>"); len(found) != 0 {
		t.Fatalf("Graph's Drafts still holds %q", found)
	}
	if found := g.withMessageID(g.folders["sentitems"], "<saved@example.org>"); len(found) != 1 {
		t.Fatalf("Graph's Sent Items holds %q", found)
	}
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderDrafts).ID))
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderSent).ID))
	if held, err := g.store.HeldIn(ctx(), []model.FolderID{g.folder(model.FolderSent).ID}); err != nil || held != 1 || !g.inSent(saved) {
		t.Fatalf("%d held in Sent (%v), the draft in Sent %v", held, err, g.inSent(saved))
	}

	// 8. A send carries its Bcc and keeps an alias's From; one that waits on a sign-in or is
	// throttled is tried again, one refused for good is not and lands in Drafts, one refused with a
	// code of the mailbox's is its mail blocked.
	sentBefore := len(g.graph.Sent())
	g.withAlias(model.SenderAddress{Email: "info@example.org", Name: "Info"})
	bcc := g.draftNamed("bcc@example.org")
	g.enqueue(model.Send(bcc))
	aliased := g.draftFrom(mime.Address{Name: "Info", Email: "info@example.org"})
	g.enqueue(model.Send(aliased))
	must(t, g.queueOn(nil).RunActions(ctx()))
	sentMIME := g.sentMIME()
	if len(sentMIME) < 2 || len(g.graph.Sent())-sentBefore != 2 || !g.inSent(bcc) {
		t.Fatalf("%d sent, %d queued, %+v", len(g.graph.Sent())-sentBefore, len(g.pending()), g.journal.sends())
	}
	if got := emails(sentMIME[len(sentMIME)-2].Bcc); !slices.Equal(got, []string{"dee@example.org"}) {
		t.Fatalf("Bcc %q", got)
	}
	if from := sentMIME[len(sentMIME)-1].From; len(from) != 1 || from[0].Email != "info@example.org" {
		t.Fatalf("From %+v", from)
	}
	for _, c := range []struct {
		status int
		code   string
		want   model.SendRefusal
	}{
		{400, "ErrorMessageSizeExceeded", model.MessageRefused},
		{400, "ErrorInvalidRecipients", model.RecipientRefused},
		{403, "ErrorSendAsDenied", model.SenderUnknown},
		{403, "ErrorMessageSubmissionBlocked", model.MessageRefused},
	} {
		id := g.draftNamed(strings.ToLower(c.code) + "@example.org")
		g.enqueue(model.Send(id))
		g.graph.RefuseNextSend(graphserver.Failure{Status: c.status, Code: c.code})
		err := s.RunActions(ctx())
		if r, _ := g.harness.message(id); r.NotSent != c.want {
			t.Errorf("%s: not sent %q", c.code, r.NotSent)
		}
		if code := asSync(err).Code(); code == "graph.mail_blocked" || code == "needs_sign_in" {
			t.Errorf("%s: the account is %s", c.code, code)
		}
		if got := g.journal.retried(); len(got) == 0 || got[len(got)-1] {
			t.Errorf("%s: noted retried %v", c.code, got)
		}
		g.noneQueued()
	}
	throttledSend := g.draftNamed("throttled@example.org")
	g.enqueue(model.Send(throttledSend))
	for range lasting(429) {
		g.graph.RefuseNextSend(graphserver.Failure{Status: 429})
	}
	_ = s.RunActions(ctx())
	if got := g.journal.retried(); !got[len(got)-1] || len(g.pending()) != 1 {
		t.Errorf("a throttled send: noted %v, %d queued", got, len(g.pending()))
	}
	must(t, s.RunActions(ctx()))
	g.noneQueued()

	// 9. A protected message: one submission carries its Bcc as a MIME the protection made; a
	// protection that makes several is refused rather than sent changed, kept in Drafts.
	one := g.queueOn(protections(sealed(Submission{Wire: protectedWire, Recipients: []string{"bo@example.org", "cy@example.org", "dee@example.org"}})))
	sentBefore = len(g.graph.Sent())
	g.queued(encrypted)
	must(t, one.RunActions(ctx()))
	raw := g.graph.Sent()
	if len(raw) != sentBefore+1 || !bytes.HasSuffix(raw[len(raw)-1].MIME, protectedWire) {
		t.Fatalf("sent %d", len(raw)-sentBefore)
	}
	sentMIME = g.sentMIME()
	if got := emails(sentMIME[len(sentMIME)-1].Bcc); !slices.Equal(got, []string{"dee@example.org"}) {
		t.Fatalf("Bcc %q", got)
	}
	several := g.queueOn(protections(sealed(
		Submission{Wire: protectedWire, Recipients: []string{"bo@example.org"}},
		Submission{Wire: protectedWire, Recipients: []string{"cy@example.org"}})))
	sentBefore = len(g.graph.Sent())
	refused := g.queued(encrypted)
	_ = several.RunActions(ctx())
	if r, ok := g.harness.message(refused); !ok || r.NotSent != model.ProtectedBcc || r.Folder != g.folder(model.FolderDrafts).ID || len(g.graph.Sent()) != sentBefore {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// TestAGraphAccountMovedFromIMAP: an account moved from IMAP to Graph carries what was queued:
// a send, an edited draft and a folder made, one made under the server's old prefix too.
func TestAGraphAccountMovedFromIMAP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	data := draftData(t, "")
	sendID := h.localDraft(h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`), data, "draft1@example.org")
	h.enqueue(model.Send(sendID))
	edited, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
		Subject: "Plans changed", TextBody: "See you at one", Date: fixedNow, MessageID: "edit1@example.org"}, true)
	must(t, err)
	editID := h.localDraft(0, draftData(t, "edit1@example.org"), "edit1@example.org")
	h.keepBody(nil, editID, edited)
	h.enqueue(model.SaveDraft(editID))
	made := h.makeFolder("Receipts", nil)
	must(t, h.store.SetAccountSetting(ctx(), h.account.ID, store.SettingFolderPrefix, `"INBOX/"`))
	prefixed, err := h.store.CreateFolder(ctx(), h.account.ID, "Bills", "Bills", nil, "INBOX/")
	must(t, err)
	g := graphOn(t, h, mailConsent)
	s := g.queueOn(nil)
	if f := g.folderAt("Receipts"); f.ID != made.ID {
		t.Fatalf("the folder made is %+v", f)
	}
	must(t, s.RunActions(ctx()))
	sent := g.sentMIME()
	if len(sent) != 1 || sent[0].MessageID != "draft1@example.org" || len(h.smtp.Received()) != 0 {
		t.Fatalf("sent %+v, SMTP took %d", sent, len(h.smtp.Received()))
	}
	found := g.withMessageID(g.folders["drafts"], "<edit1@example.org>")
	if m, _ := g.graph.HeldMail(found[0]); len(found) != 1 || m.Subject != "Plans changed" {
		t.Fatalf("Drafts holds %q", found)
	}
	later, err := g.c.CreateFolder(ctx(), g.account.ID, "Invoices", nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); !slices.Contains(got, "Receipts") || !slices.Contains(got, "Bills") || !slices.Contains(got, "Invoices") {
		t.Fatalf("Graph has %q", got)
	}
	must(t, s.SyncFolders(ctx()))
	for _, id := range []model.FolderID{made.ID, prefixed.ID, later.ID} {
		if _, err := g.store.Folder(ctx(), id); err != nil {
			t.Fatalf("folder %d: %v", id, err)
		}
	}
	g.noneQueued()
}

// TestAGraphSendWhoseAnswerWasLost: a send whose answer was lost is looked for, quietly, never
// sent again on its own, and told as maybe sent once the wait for its copy is over.
func TestAGraphSendWhoseAnswerWasLost(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	sentCount := func() int { return len(g.graph.Sent()) }
	queue := func(id string) model.MessageID {
		d := g.draftNamed(id + "@example.org")
		g.enqueue(model.Send(d))
		return d
	}
	lostRun := func() {
		t.Helper()
		if err := s.RunActions(ctx()); err == nil {
			t.Fatal("the lost answer went unnoticed")
		}
	}

	// 1. An answer lost after Graph took the send: sent once, filed as the draft's.
	d := queue("lost1")
	g.graph.DropAnswerOfNextPost()
	lostRun()
	must(t, s.RunActions(ctx()))
	if sentCount() != 1 || !g.inSent(d) {
		t.Fatalf("sent %d times", sentCount())
	}
	g.noneQueued()

	// 2. A send Graph never took, its answer lost: never sent again on its own, looked for, and
	// refused as maybe sent for the owner to decide.
	d = queue("lost2")
	g.graph.LoseNextSend()
	lostRun()
	_ = s.RunActions(ctx())
	if len(g.pending()) == 0 {
		t.Fatal("the send is no longer queued")
	}
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if r, ok := g.harness.message(d); sentCount() != 1 || !ok || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("sent %d times, the draft is %+v", sentCount(), r)
	}
	g.noneQueued()

	// 3. A copy Graph files only minutes later is found: never sent again. One that never shows is
	// refused as maybe sent, never sent a second time.
	g.graph.HoldSentCopies()
	queue("lost3")
	g.graph.DropAnswerOfNextPost()
	lostRun()
	for range 4 {
		now = now.Add(75 * time.Second)
		_ = s.RunActions(ctx())
	}
	g.graph.ReleaseSentCopies()
	now = now.Add(answerLostWait)
	must(t, s.RunActions(ctx()))
	if sentCount() != 2 {
		t.Fatalf("sent %d times", sentCount())
	}
	g.noneQueued()
	g.graph.HoldSentCopies()
	d = queue("lost4")
	g.graph.DropAnswerOfNextPost()
	lostRun()
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if r, _ := g.harness.message(d); sentCount() != 3 || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("sent %d times, the draft is %+v", sentCount(), r)
	}
	// The clock set back meanwhile: the wait for the copy runs from then, not until the clock
	// passes its first loss again.
	d = queue("lost5")
	g.graph.DropAnswerOfNextPost()
	lostRun()
	now = now.Add(-3 * time.Hour)
	_ = s.RunActions(ctx())
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if r, _ := g.harness.message(d); sentCount() != 4 || r.NotSent != model.MaybeSent {
		t.Fatalf("sent %d times, the draft is %+v", sentCount(), r)
	}
	g.noneQueued()

	// 4. A send Graph answered with a server failure after it took it may have gone: not sent
	// again at once, and goes once.
	for _, status := range []int{500, 504} {
		before := sentCount()
		d = queue(fmt.Sprintf("failed%d", status))
		g.graph.FailAfterNextSend(graphserver.Failure{Status: status})
		_ = s.RunActions(ctx())
		_ = s.RunActions(ctx())
		if sentCount() != before+1 {
			t.Fatalf("%d: sent %d times", status, sentCount()-before)
		}
		g.graph.ReleaseSentCopies()
		now = now.Add(time.Hour)
		must(t, s.RunActions(ctx()))
		if sentCount() != before+1 || !g.inSent(d) {
			t.Fatalf("%d: sent %d times", status, sentCount()-before)
		}
		g.graph.HoldSentCopies()
		g.noneQueued()
	}
	g.graph.ReleaseSentCopies()

	// 5. A send whose answer was lost late in a long run waits from when its answer was lost, not
	// from when the run began.
	long := g.clocked(&now)
	g.advancesOnSend(long, &now, 10*time.Minute)
	g.graph.HoldSentCopies()
	before := sentCount()
	queue("lost6")
	g.graph.DropAnswerOfNextPost()
	if err := long.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(answerLostWait / 2)
	_ = long.RunActions(ctx())
	if sentCount() != before+1 {
		t.Fatalf("sent %d times", sentCount()-before)
	}
	g.graph.ReleaseSentCopies()
	now = now.Add(time.Hour)
	must(t, long.RunActions(ctx()))
	g.noneQueued()

	// 6. A copy waiting in the Outbox is no reason to send again.
	o := newGraphMail(t)
	oNow := fixedNow
	os := o.clocked(&oNow)
	o.graph.SendsWaitInOutbox()
	o.enqueue(model.Send(o.draft(0)))
	o.graph.DropAnswerOfNextPost()
	if err := os.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	oNow = oNow.Add(time.Hour)
	must(t, os.RunActions(ctx()))
	if n := len(o.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	o.noneQueued()

	// 7. The account's watch wakes for a send whose answer was lost once its wait is over, not at the
	// next poll.
	idle := NewGraphSyncer(Config{Account: o.account, Store: o.store, Accounts: o.accounts, Lock: o.lock,
		Now: func() time.Time { return fixedNow }, IdleTimeout: time.Hour}, o.graph.URL)
	t.Cleanup(idle.Retire)
	must(t, idle.SyncFolders(ctx()))
	o.enqueue(model.Send(o.draft(0)))
	p := o.pending()
	must(t, o.store.NoteAnswerLost(ctx(), p[0].ID, fixedNow.Add(-answerLostWait+50*time.Millisecond), "", true))
	watching, cancel := context.WithCancel(ctx())
	t.Cleanup(cancel)
	var err error
	wait.Returns(t, "the watch, which did not wake when the lost send was due", func() {
		_, err = idle.Idle(watching, o.folder(model.FolderInbox).ID)
	})
	must(t, err)
}

// TestALargeSendOverGraph: a message too large for one MIME request goes by draft and upload
// session, a protected one by its protection's inline message or over SMTP submission, and what a
// try leaves behind on Graph is cleaned and never taken for the owner's own.
func TestALargeSendOverGraph(t *testing.T) {
	t.Parallel()
	file := bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16)
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	sentCount := func() int { return len(g.graph.Sent()) }

	// 1. A large plain message goes by draft and upload session, its Bcc kept and its copy filed.
	id := g.largeDraft(file, "large1@example.org")
	g.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	sent := g.graph.Sent()
	if len(sent) != 1 || len(sent[0].Message.Attachments) != 1 || !bytes.Equal(sent[0].Message.Attachments[0].Data, file) {
		t.Fatalf("sent %d", len(sent))
	}
	if m := sent[0].Message; !slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Bcc, []string{"dee@example.org"}) {
		t.Fatalf("sent to %q, Bcc %q", m.To, m.Bcc)
	}
	if !slices.ContainsFunc(g.graph.Requests(), func(r graphserver.Request) bool { return strings.HasPrefix(r.Path, "/upload/") }) || !g.inSent(id) {
		t.Fatal("nothing went by an upload session, or the copy is not filed")
	}
	g.noneQueued()

	// 2. A draft's send that lost its answer sends that same draft again, once, never a second one
	// and never by sendMail, though its message has since come to fit; a throttled retry too.
	id = g.largeDraft(file, "large2@example.org")
	g.enqueue(model.Send(id))
	drafts := g.draftsMade()
	g.graph.LoseNextSend()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	small, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
		Subject: "Photos", TextBody: "A link instead", Date: fixedNow, MessageID: "large2@example.org"}, true)
	must(t, err)
	g.keepBody(nil, id, small)
	throttles := 1
	answersFirst(s, func(r *http.Request) *http.Response {
		if throttles > 0 && isSend(r) {
			throttles--
			return throttled(r, "0")
		}
		return nil
	})
	now = now.Add(answerLostWait)
	_ = s.RunActions(ctx())
	if throttles != 0 {
		t.Fatal("the send was not tried again")
	}
	for range 4 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if r, _ := g.harness.message(id); sentCount() != 2 || g.draftsMade()-drafts != 1 || r.NotSent != "" || len(g.sentMIME()) != 0 {
		t.Fatalf("sent %d times, %d drafts made, %d by sendMail, the draft is %+v", sentCount()-1, g.draftsMade()-drafts, len(g.sentMIME()), r)
	}
	g.noneQueued()

	// 3. A draft a surely failed try left on Graph (its send throttled, its delete too) is taken
	// away by the next try, also when that is refused; the owner's own copy of the same Message-ID is
	// never taken, and a try that lost its answer leaves no second draft.
	own := g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Photos", IsDraft: true,
		InternetMessageID: "<large3@example.org>", To: []string{"bo@example.org"}, Received: fixedNow})
	id = g.largeDraft(file, "large3@example.org")
	g.enqueue(model.Send(id))
	sends, deletes := 1, 1
	answersFirst(s, func(r *http.Request) *http.Response {
		switch {
		case sends > 0 && isSend(r):
			sends--
			return throttled(r, "0")
		case deletes > 0 && r.Method == http.MethodDelete:
			deletes--
			return throttled(r, "")
		}
		return nil
	})
	_ = s.RunActions(ctx())
	if found := g.withMessageID(g.folders["drafts"], "<large3@example.org>"); len(found) != 2 {
		t.Fatalf("the first try left %q", found)
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if found := g.withMessageID(g.folders["drafts"], "<large3@example.org>"); !slices.Equal(found, []string{own}) {
		t.Fatalf("Graph's Drafts holds %q, the owner's copy is %q", found, own)
	}
	g.noneQueued()

	// 4. A draft whose making lost its answer leaves no second draft when the send is then refused.
	id = g.largeDraft(file, "large4@example.org")
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused || len(g.withMessageID(g.folders["drafts"], "<large4@example.org>")) != 0 {
		t.Fatalf("the draft is %+v", r)
	}

	// 5. A draft gone from Graph while its answer was lost, its copy not yet filed: never made and
	// sent again, the send waits for its copy; one whose copy never shows is refused as maybe sent.
	g.graph.HoldSentCopies()
	before := sentCount()
	id = g.largeDraft(file, "large5@example.org")
	g.enqueue(model.Send(id))
	g.graph.FailAfterNextSend(graphserver.Failure{})
	drafts = g.draftsMade()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 3 {
		now = now.Add(2 * answerLostWait)
		_ = s.RunActions(ctx())
	}
	if sentCount() != before+1 || g.draftsMade()-drafts != 1 || len(g.pending()) == 0 {
		t.Fatalf("sent %d times, %d drafts made", sentCount()-before, g.draftsMade()-drafts)
	}
	g.graph.ReleaseSentCopies()
	now = now.Add(2 * answerLostWait)
	must(t, s.RunActions(ctx()))
	if sentCount() != before+1 {
		t.Fatalf("sent %d times", sentCount()-before)
	}
	g.noneQueued()
	g.graph.HoldSentCopies()
	before = sentCount()
	id = g.largeDraft(file, "large6@example.org")
	g.enqueue(model.Send(id))
	g.graph.FailAfterNextSend(graphserver.Failure{})
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 3 {
		now = now.Add(lostSendLimit)
		_ = s.RunActions(ctx())
	}
	if r, ok := g.harness.message(id); sentCount() != before+1 || !ok || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("sent %d times, the draft is %+v", sentCount()-before, r)
	}
	g.graph.ReleaseSentCopies()

	// 6. A refused large send's draft is taken away though the run stopped meanwhile, that cleanup
	// ending within graph.CleanupLimit.
	id = g.largeDraft(file, "large7@example.org")
	g.enqueue(model.Send(id))
	run, stop := context.WithCancel(ctx())
	bounded, deleted := true, 0
	stopsAfterSend(s, stop, &bounded, &deleted)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(run)
	stop()
	if deleted == 0 || !bounded || len(g.withMessageID(g.folders["drafts"], "<large7@example.org>")) != 0 {
		t.Fatalf("%d deletes, bounded %v", deleted, bounded)
	}
	// The run that stopped left the send queued for the next, which settles it.
	now = now.Add(time.Hour)
	_ = s.RunActions(ctx())
	g.noneQueued()

	// 7. A protected message too large for one MIME request: refused when its protection has no
	// inline form, kept in Drafts; by the inline form when it has (a draft made as JSON, its files
	// by upload session, the owner's copy in Sent as before); an inline form that cannot be made
	// refuses it, a missing key as such; a run stopped meanwhile refuses nothing; an answer lost is
	// sent once, no new draft and no new form.
	p := g.queueOn(protections(sealed(Submission{Wire: append(bytes.Clone(protectedWire), bytes.Repeat([]byte("A"), 3_500_000)...),
		Recipients: []string{"bo@example.org", "cy@example.org"}})))
	before = sentCount()
	refused := g.queued(encrypted)
	_ = p.RunActions(ctx())
	if r, ok := g.harness.message(refused); sentCount() != before || !ok || r.NotSent != model.ProtectedTooLarge || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
	inline := largeInline()
	inline.inline.MessageID = "inline1@example.org"
	inline.inline.TextBody = "-----BEGIN PGP MESSAGE-----\r\n\r\nwcBMA\r\n-----END PGP MESSAGE-----\r\n"
	for _, c := range []struct {
		failure error
		want    model.SendRefusal
	}{{errors.New("no inline form"), model.ProtectedTooLarge}, {&model.KeyMissingError{Recipients: []string{"cy@example.org"}}, model.ProtectionKeyMissing}} {
		failing := largeInline()
		failing.failure = c.failure
		fs := g.queueOn(NewProtections(failing))
		g.uploads(fs)
		before = sentCount()
		id = g.queued(encrypted)
		_ = fs.RunActions(ctx())
		if r, ok := g.harness.message(id); sentCount() != before || !ok || r.NotSent != c.want || r.Folder != g.folder(model.FolderDrafts).ID {
			t.Errorf("%v: the draft is %+v", c.failure, r)
		}
	}
	stopped := largeInline()
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	stopped.cancel, stopped.failure = cancel, context.Canceled
	ss := g.queueOn(NewProtections(stopped))
	g.uploads(ss)
	before = sentCount()
	id = g.queued(encrypted)
	_ = ss.RunActions(run)
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Fatalf("not sent %q", r.NotSent)
	}
	stopped.cancel, stopped.failure = nil, nil
	must(t, ss.RunActions(ctx()))
	if sentCount() != before+1 {
		t.Fatalf("sent %d", sentCount()-before)
	}
	g.noneQueued()
	is := g.queueOn(NewProtections(inline))
	g.uploads(is)
	before = sentCount()
	id = g.queued(encrypted)
	must(t, is.RunActions(ctx()))
	if len(inline.asked) != 1 || sentCount() != before+1 {
		t.Fatalf("asked for the inline message %d times, sent %d", len(inline.asked), sentCount()-before)
	}
	m := g.graph.Sent()[before].Message
	if m.InternetMessageID == "<inline1@example.org>" || m.InternetMessageID == "" || m.Subject != "..." || m.Body != inline.inline.TextBody ||
		!slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Cc, []string{"cy@example.org"}) ||
		len(m.Attachments) != 1 || m.Attachments[0].Name != "report.pdf.pgp" || !bytes.Equal(m.Attachments[0].Data, file) || !g.inSent(id) {
		t.Fatalf("sent %+v", m)
	}
	lost := largeInline()
	ls := g.clocked(&now)
	ls.protections = NewProtections(lost)
	g.uploads(ls)
	before = sentCount()
	drafts = g.draftsMade()
	id = g.queued(encrypted)
	g.graph.LoseNextSend()
	if err := ls.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 4 {
		now = now.Add(answerLostWait)
		_ = ls.RunActions(ctx())
	}
	if r, _ := g.harness.message(id); sentCount() != before+1 || len(lost.asked) != 1 || g.draftsMade()-drafts != 1 || r.NotSent != "" {
		t.Fatalf("sent %d times, inline form made %d times, %d drafts, the draft is %+v", sentCount()-before, len(lost.asked), g.draftsMade()-drafts, r)
	}
}

// TestALargeProtectedMessageGoesOverSMTPSubmission: a protected message too large for Graph with no
// inline form goes over SMTP submission with the submission token, byte for byte, unless the
// mailbox's setup refuses it.
func TestALargeProtectedMessageGoesOverSMTPSubmission(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	large, ps := largeProtected()
	s := g.queueOn(ps)

	// 1. Submitted with the token, byte for byte as sealed, and filed as sent.
	id := g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	got := g.smtp.Received()
	if len(g.graph.Sent()) != 0 || len(got) != 1 || !bytes.Equal(got[0].Data, large) ||
		!slices.Equal(slices.Sorted(slices.Values(got[0].To)), []string{"bo@example.org", "cy@example.org"}) {
		t.Fatalf("submitted %d, over Graph %d", len(got), len(g.graph.Sent()))
	}
	if a := g.smtp.TokenAttempts(); len(a) != 1 || !a[0].Accepted {
		t.Fatalf("sign-ins %+v", a)
	}
	if r, _ := g.harness.message(id); r.NotSent != "" || !g.inSent(id) {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()

	// 2. A token the server refuses is renewed once and the message goes with the new one; refused
	// again after its renewal the owner is asked to sign in again (not granted), the account staying
	// signed in.
	g.tokens.Invalidate(g.account.ID, accounts.ResourceSubmission, model.NewSecret(submissionToken))
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret("submission-stale"), Expires: time.Now().Add(time.Hour)})
	g.smtp.AcceptToken("graph-access-renewed", g.account.User)
	attempts := len(g.smtp.TokenAttempts())
	id = g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	if a := g.smtp.TokenAttempts()[attempts:]; len(a) != 2 || a[0].Accepted || !a[1].Accepted || !g.inSent(id) {
		t.Fatalf("sign-ins %+v", a)
	}
	g.smtp.AcceptToken("a token never issued", g.account.User)
	g.tokens.Invalidate(g.account.ID, accounts.ResourceSubmission, model.NewSecret("graph-access-renewed"))
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret("submission-stale"), Expires: time.Now().Add(time.Hour)})
	attempts = len(g.smtp.TokenAttempts())
	id = g.queued(encrypted)
	_ = s.RunActions(ctx())
	if a := g.smtp.TokenAttempts()[attempts:]; len(a) != 2 || a[0].Accepted || a[1].Accepted {
		t.Fatalf("sign-ins %+v", a)
	}
	if r, _ := g.harness.message(id); r.NotSent != model.SubmissionNotGranted {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()

	// 3. A mailbox with SMTP sign-in turned off refuses the message as such; one whose sign-in
	// never consented to submission likewise; each kept in Drafts, the account signed in.
	off := graphSubmitting(t, smtpserver.Options{AuthRefusal: "535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox."})
	_, ops := largeProtected()
	os := off.queueOn(ops)
	offID := off.queued(encrypted)
	_ = os.RunActions(ctx())
	if r, ok := off.harness.message(offID); !ok || r.NotSent != model.SubmissionOff || r.Folder != off.folder(model.FolderDrafts).ID || off.smtp.AuthAttempts() != 1 {
		t.Fatalf("the draft is %+v, signed in %d times", r, off.smtp.AuthAttempts())
	}
	off.noneQueued()
	none := graphSubmitting(t, smtpserver.Options{})
	none.tokens.Invalidate(none.account.ID, accounts.ResourceSubmission, model.NewSecret(submissionToken))
	none.tokens.Refresher = refusesSubmission{renewsWith{scopes: mailConsent}}
	_, nps := largeProtected()
	ns := none.queueOn(nps)
	noneID := none.queued(encrypted)
	_ = ns.RunActions(ctx())
	if r, ok := none.harness.message(noneID); !ok || r.NotSent != model.SubmissionNotGranted || r.Folder != none.folder(model.FolderDrafts).ID || len(none.smtp.Received()) != 0 {
		t.Fatalf("the draft is %+v", r)
	}
	none.noneQueued()
	for _, x := range []*graphMail{off, none} {
		if _, err := x.tokens.AccessToken(ctx(), x.account, accounts.ResourceGraph); err != nil {
			t.Fatalf("the account is signed out: %v", err)
		}
	}
	for _, e := range []*SyncError{errSubmissionOff, errSubmissionNotGranted, errProtectedTooLarge, errSeveralSubmissions, errProtectionKeyMissing, errMaybeSent} {
		if got := stateOf(e); got != StateSynced {
			t.Errorf("%s: %s", e.Code(), got)
		}
	}

	// 4. A reply to the data lost is never submitted again: it waits for Exchange's copy in Sent
	// Items and is done once it is there; submission out of reach is no unreachable account.
	lost := graphSubmitting(t, smtpserver.Options{})
	lost.smtp.DropAfterData()
	_, lps := largeProtected()
	now := fixedNow
	ls := NewGraphSyncer(Config{Account: lost.account, Store: lost.store, Accounts: lost.accounts, Lock: lost.lock,
		Now: func() time.Time { return now }, Journal: lost.journal, Protections: lps}, lost.graph.URL)
	t.Cleanup(ls.Retire)
	must(t, ls.SyncFolders(ctx()))
	lostID := lost.queued(encrypted)
	err := ls.RunActions(ctx())
	if err == nil {
		t.Fatal("the lost reply went unnoticed")
	}
	if se := asSync(err); unreachable(se) || stateOf(se) == StateSignInNeeded {
		t.Fatalf("%v read as %s", err, stateOf(se))
	}
	now = now.Add(answerLostWait)
	_ = ls.RunActions(ctx())
	if n := len(lost.smtp.TokenAttempts()); n != 1 {
		t.Fatalf("submitted %d times", n)
	}
	row, _ := lost.harness.message(lostID)
	lost.graph.PutMail(lost.folders["sentitems"], graphserver.MailMessage{Subject: "...", To: []string{"bo@example.org"},
		InternetMessageID: "<" + row.MessageIDHeader + ">", Received: fixedNow})
	now = now.Add(answerLostWait)
	must(t, ls.RunActions(ctx()))
	if n := len(lost.smtp.TokenAttempts()); n != 1 {
		t.Fatalf("submitted %d times", n)
	}
	lost.noneQueued()
}
