// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

func (h *harness) inSent(id model.MessageID) bool {
	r, ok := h.message(id)
	return ok && r.Folder == h.folder(model.FolderSent).ID
}

// ActionTests.sendSubmitsAppendsToSentAndRemovesDraft
func TestASendSubmitsFilesInSentAndRemovesTheDraft(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(serverDraft, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d received", len(received))
	}
	to := slices.Sorted(slices.Values(received[0].To))
	if received[0].From != "jk@example.org" || !slices.Equal(to, []string{"bo@example.org", "cy@example.org", "dee@example.org"}) {
		t.Errorf("envelope %s → %v", received[0].From, to)
	}
	wire := string(received[0].Data)
	if strings.Contains(wire, "dee@example.org") || !strings.Contains(wire, "draft1@example.org") {
		t.Errorf("wire = %s", wire)
	}
	sent := h.imap.Messages("Sent")
	if len(sent) != 1 || !slices.Contains(sent[0].Flags, `\Seen`) {
		t.Fatalf("sent = %+v", sent)
	}
	// The owner's own copy remembers the Bcc; the recipients' never shows it.
	if !strings.Contains(string(sent[0].Data), "dee@example.org") {
		t.Error("the own copy lost the Bcc")
	}
	if len(h.imap.Messages("Drafts")) != 0 || len(h.rows(model.FolderDrafts)) != 0 {
		t.Error("the draft stayed")
	}
	// The draft is no draft any more: its row is the copy in Sent.
	if !h.inSent(id) || len(h.pending()) != 0 {
		t.Error("the row is not the copy in Sent")
	}
	if got := h.journal.sends(); !slices.Equal(got, []string{""}) {
		t.Errorf("journal = %v", got)
	}
}

// A sent message opened from Sent names who it went to as Bcc: the owner's copy keeps them (#152).
func TestASentMessageOpensWithItsBcc(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(serverDraft, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	c, _ := h.coordinator()
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if len(opened.Bcc) != 1 || opened.Bcc[0].Email != "dee@example.org" {
		t.Fatalf("bcc = %+v", opened.Bcc)
	}
}

// ActionTests.sendOfAnUnsavedDraftRemovesItHere
func TestASendOfAnUnsavedDraft(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || !h.inSent(id) || len(h.imap.Messages("Sent")) != 1 {
		t.Error("not sent and filed")
	}
}

// ActionTests.aDraftWithACalendarIsSentWithIt
func TestADraftWithACalendarIsSentWithIt(t *testing.T) {
	t.Parallel()
	ics := []byte("BEGIN:VCALENDAR\r\nMETHOD:REPLY\r\nEND:VCALENDAR\r\n")
	data, err := mime.Write(mime.Outgoing{
		From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "org@example.org"}},
		Subject: "Accepted: Planning", TextBody: "Accepted", Date: fixedNow, MessageID: "draft1@example.org",
		Calendar: &mime.CalendarPart{Method: "REPLY", Data: ics},
	}, true)
	must(t, err)
	h := newHarness(t)
	s := h.synced()
	h.enqueue(model.Send(h.localDraft(0, data, "draft1@example.org")))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d received", len(received))
	}
	wire, err := mime.Parse(received[0].Data, mime.DefaultLimits())
	must(t, err)
	if wire.Calendar == nil || wire.Calendar.Method != "REPLY" || !bytes.Equal(wire.Calendar.Data, ics) || wire.TextBody != "Accepted" {
		t.Errorf("wire = %+v", wire)
	}
	// Sent as the text's alternative, once, not as an attached file.
	for _, hd := range wire.RawHeaders {
		if strings.EqualFold(hd.Name, "content-type") && !strings.HasPrefix(strings.ToLower(hd.Value), "multipart/alternative") {
			t.Errorf("content type %s", hd.Value)
		}
	}
	if n := len(wire.Attachments); n != 1 {
		t.Errorf("%d attachments", n)
	}
}

// ActionTests.temporarySMTPFailureKeepsTheDraftAndTheAction
func TestATemporarySMTPFailureKeepsTheDraftAndTheChange(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 450}})
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the refused send went through")
	}
	if _, ok := h.message(id); !ok || len(h.pending()) != 1 || len(h.imap.Messages("Sent")) != 0 {
		t.Error("the draft or its send is gone")
	}
}

// ActionTests.draftWithoutMessageIDKeepsTheOneMintedForItsFirstTry
func TestADraftWithoutAMessageIDKeepsTheOneMadeForItsFirstTry(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 450}})
	h.synced()
	var lines []string
	for _, l := range strings.Split(string(draftData(t, "")), "\r\n") {
		if !strings.HasPrefix(l, "Message-ID:") {
			lines = append(lines, l)
		}
	}
	id := h.localDraft(0, []byte(strings.Join(lines, "\r\n")), "")
	h.enqueue(model.Send(id))
	_ = h.syncer().RunActions(ctx())
	row, _ := h.message(id)
	minted := row.MessageIDHeader
	if minted == "" {
		t.Fatal("no Message-ID made")
	}
	// The draft itself carries the id, so its copy on the server can be found by it.
	body, err := h.store.Body(ctx(), id)
	must(t, err)
	kept := headers(t, body)
	if kept.MessageID != minted || len(kept.Bcc) != 1 || kept.Bcc[0].Email != "dee@example.org" {
		t.Errorf("kept = %+v", kept)
	}
	h.smtp.AcceptAllRecipients()
	must(t, h.syncer().RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || !strings.Contains(string(received[0].Data), minted) {
		t.Errorf("received %d", len(received))
	}
}

// ActionTests.blockedActionDoesNotTouchABystanderAfterRenumbering
func TestABlockedChangeDoesNotTouchABystanderAfterRenumbering(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 450}})
	h.imap.Deliver(msg{subject: "other draft", id: "x@example.org"}.bytes(), "Drafts")
	h.imap.Deliver(draftData(t, ""), "Drafts", `\Draft`)
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderDrafts).ID))
	var draft model.MessageRow
	for _, r := range h.rows(model.FolderDrafts) {
		if r.Subject == "Plans" {
			draft = r
		}
	}
	if draft.UID != 2 {
		t.Fatalf("draft uid %d", draft.UID)
	}
	h.keepBody(nil, draft.ID, draftData(t, ""))
	// The send is refused, so the flag behind it never gets its turn. (A delete behind it would
	// take the send back.)
	h.enqueue(model.Send(draft.ID))
	h.enqueue(model.SetFlagged(draft.ID, true))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the refused send went through")
	}
	// The server rebuilds Drafts: the draft is uid 1 now and a bystander has its old uid 2.
	side := h.side("Drafts")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{1}, true))
	must(t, side.Expunge(ctx(), []uint32{1}))
	side.Logout(ctx())
	h.imap.Deliver(msg{subject: "bystander", id: "b@example.org"}.bytes(), "Drafts")
	h.imap.Renumber("Drafts", 777)
	if err := s.SyncFolder(ctx(), h.folder(model.FolderDrafts).ID); err == nil {
		t.Fatal("the refused send went through")
	}
	// Now the send goes through, and the flag gets its turn.
	h.smtp.AcceptAllRecipients()
	_ = h.syncer().RunActions(ctx())
	if n := len(h.smtp.Received()); n != 1 {
		t.Errorf("%d received", n)
	}
	if !slices.ContainsFunc(texts(h.imap.Messages("Drafts")), func(s string) bool { return strings.Contains(s, "bystander") }) {
		t.Error("the bystander left Drafts")
	}
	if slices.ContainsFunc(texts(h.imap.Messages("Trash")), func(s string) bool { return strings.Contains(s, "bystander") }) {
		t.Error("the bystander was binned")
	}
	for _, m := range h.imap.Messages("Drafts") {
		if strings.Contains(string(m.Data), "bystander") && slices.Contains(m.Flags, `\Flagged`) {
			t.Error("the bystander was flagged")
		}
	}
}

// ActionTests.runnerThatMayNoLongerSendLeavesTheSendQueued: a syncer replaced before a message
// goes to SMTP leaves it to the one that replaced it.
func TestARunnerThatMayNoLongerSendLeavesTheSendQueued(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	pending := h.pending()
	must(t, s.withLease(ctx(), RoleQueue, func(_ context.Context, c *imap.Client) error {
		r, err := s.newRunner(ctx(), c, func() bool { return false })
		if err != nil {
			return err
		}
		_, err = r.run(pending)
		return err
	}))
	if _, ok := h.message(id); len(h.smtp.Received()) != 0 || len(h.pending()) != 1 || !ok {
		t.Error("sent by a runner that may no longer")
	}
}

// SyncTests.replacingASyncerMidSendSendsOnce, for two syncers of one account: one retired while
// its message is being taken, and the one replacing it, never send it twice.
func TestReplacingASyncerMidSendSendsOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	taking := newGate(t)
	h.smtp.OnAccepted(func([]byte) { taking.pass() })
	first := h.synced()
	h.enqueue(model.Send(h.draft(0)))
	done := make(chan error, 1)
	go func() { done <- first.RunActions(ctx()) }()
	taking.whenReached(t, "the message to be taken")
	first.Retire()
	second := h.syncer()
	// The replacing run, while the message is still being taken: it ends, or waits for the turn.
	replacing := make(chan error, 1)
	go func() { replacing <- second.RunActions(ctx()) }()
	wait.Until(t, "the replacing run to end or wait for the turn", func() bool { return len(replacing) > 0 || h.lock.Waiting() > 0 })
	taking.open()
	wait.Recv(t, "the replacing run", replacing)
	wait.Recv(t, "the first run", done)
	must(t, second.RunActions(ctx()))
	if n := len(h.smtp.Received()); n != 1 || len(h.pending()) != 0 || len(h.imap.Messages("Sent")) != 1 {
		t.Errorf("%d received, %d queued, %d filed", n, len(h.pending()), len(h.imap.Messages("Sent")))
	}
}

// SendTests.aDropAfterSendingStillFilesExactlyOneSentCopy: a drop while the own copy goes to
// Sent, before the server stored it or after.
func TestADropAfterSendingStillFilesExactlyOneSentCopy(t *testing.T) {
	t.Parallel()
	for _, afterStoring := range []bool{false, true} {
		t.Run(fmt.Sprint(afterStoring), func(t *testing.T) {
			h := newHarness(t)
			data := draftData(t, "")
			serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
			s := h.synced()
			h.enqueue(model.Send(h.localDraft(serverDraft, data, "draft1@example.org")))
			h.imap.DropAtAppend("Sent", afterStoring)
			_ = s.RunActions(ctx())
			s.Disconnect()
			must(t, s.RunActions(ctx()))
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
			if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 || len(h.rows(model.FolderSent)) != 1 ||
				len(h.imap.Messages("Drafts")) != 0 || len(h.pending()) != 0 {
				t.Errorf("received %d, sent %d/%d, drafts %d", len(h.smtp.Received()), len(h.imap.Messages("Sent")),
					len(h.rows(model.FolderSent)), len(h.imap.Messages("Drafts")))
			}
		})
	}
}

// The plan's Review Focus: the daemon stopping between SMTP's 250 and the own copy being filed.
// On restart the message is not sent again, and its copy is filed once.
func TestAStopAfterSendDoesNotSendAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	stop := errors.New("the daemon stops")
	s.afterSubmission = func() error { return stop }
	if err := s.RunActions(ctx()); !errors.Is(err, stop) {
		t.Fatalf("err = %v", err)
	}
	s.Retire()
	if n := len(h.smtp.Received()); n != 1 {
		t.Fatalf("%d received", n)
	}
	// The restart: a new syncer runs the queue twice.
	restarted := h.syncer()
	must(t, restarted.RunActions(ctx()))
	must(t, restarted.RunActions(ctx()))
	if n := len(h.smtp.Received()); n != 1 {
		t.Errorf("%d received after the restart", n)
	}
	if len(h.imap.Messages("Sent")) != 1 || !h.inSent(id) || len(h.pending()) != 0 {
		t.Error("the copy was not filed once")
	}
}

// SendTests.aSendFromDraftsNotYetOnTheServerIsFiled
func TestASendFromDraftsNotYetOnTheServerIsFiled(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.AddFolder("Sent", `\Sent`)
	s := h.synced()
	h.enqueue(model.Send(h.draft(0)))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 || len(h.pending()) != 0 {
		t.Error("not sent and filed")
	}
}

// SendTests.theSentCopyIsShownAtOnceUnderTheDraftsID
func TestTheSentCopyIsShownAtOnceUnderTheDraftsID(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	row, _ := h.message(id)
	if !h.inSent(id) || row.UID != h.imap.Messages("Sent")[0].UID {
		t.Errorf("row = %+v", row)
	}
}

// #109: the sent copy's row is dated as its Date header, in whole seconds, as every other row.
func TestTheSentCopyIsDatedAsItsDateHeader(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	s.now = func() time.Time { return fixedNow.Add(374_226 * time.Microsecond) }
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	row, _ := h.message(id)
	sent := h.imap.Messages("Sent")
	if len(sent) != 1 {
		t.Fatalf("sent = %+v", sent)
	}
	header, err := mime.ParseHeaders(sent[0].Data, mime.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !row.Date.Equal(header.Date) || !row.Date.Equal(fixedNow) {
		t.Errorf("row %v, header %v", row.Date, header.Date)
	}
}

// SendTests.aPermanentRefusalKeepsTheDraftMarkedAndLetsLaterChangesRun
func TestARefusalForGoodKeepsTheDraftMarkedAndLetsLaterChangesRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 550}})
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	h.enqueue(model.SaveDraft(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	draft, _ := h.message(id)
	if len(h.pending()) != 0 || draft.Folder != h.folder(model.FolderDrafts).ID || draft.NotSent != model.RecipientRefused ||
		len(h.imap.Messages("Drafts")) != 1 || len(h.imap.Messages("Sent")) != 0 || len(h.smtp.Received()) != 0 {
		t.Errorf("draft = %+v", draft)
	}
	// Sent again, the mark goes.
	h.enqueue(model.Send(id))
	if draft, _ := h.message(id); draft.NotSent != "" {
		t.Error("the mark stayed")
	}
}

// SendTests.aRefusedSessionLeavesTheSendQueued: a server that refuses the session has said
// nothing about the message.
func TestARefusedSessionLeavesTheSendQueued(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]int{{554, 250}, {220, 550}} {
		t.Run(fmt.Sprint(c), func(t *testing.T) {
			h := newHarness(t, harnessOptions{smtp: smtpserver.Options{GreetingCode: c[0], EHLOCode: c[1]}})
			s := h.synced()
			id := h.draft(0)
			h.enqueue(model.Send(id))
			if err := s.RunActions(ctx()); err == nil {
				t.Fatal("no failure")
			}
			if draft, _ := h.message(id); draft.NotSent != "" || len(h.pending()) != 1 {
				t.Errorf("draft = %+v, %d queued", draft, len(h.pending()))
			}
		})
	}
}

// SendTests.theSentCopyIsFiledInSentThoughItsRowMovedMeanwhile: the move then takes that copy, so
// the server ends with one, where the owner put it.
func TestTheSentCopyIsFiledThoughItsRowMovedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ serverFilesItsOwn, uidPlus bool }{{true, true}, {false, true}, {false, false}} {
		t.Run(fmt.Sprintf("%+v", c), func(t *testing.T) {
			h := newHarness(t, harnessOptions{imap: imapserver.Options{NoUIDPlus: !c.uidPlus}})
			s := h.synced()
			id := h.draft(0)
			h.enqueue(model.Send(id))
			h.imap.RefuseNextAppend("Sent")
			_ = s.RunActions(ctx())
			if c.serverFilesItsOwn {
				h.imap.Deliver(h.smtp.Received()[0].Data, "Sent", `\Seen`)
			}
			h.enqueue(model.Move(id, model.FolderArchive))
			must(t, s.RunActions(ctx()))
			if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 0 || len(h.imap.Messages("Archive")) != 1 ||
				len(h.pending()) != 0 {
				t.Errorf("sent %d, archive %d", len(h.imap.Messages("Sent")), len(h.imap.Messages("Archive")))
			}
		})
	}
}

// SendTests.aSentMessageMovedAwayAndBackKeepsTheUIDOfItsCopy
func TestASentMessageMovedAwayAndBackKeepsTheUIDOfItsCopy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	h.imap.RefuseNextAppend("Sent")
	_ = s.RunActions(ctx())
	h.enqueue(model.Move(id, model.FolderArchive))
	h.enqueue(model.MoveTo(id, h.folder(model.FolderSent).ID))
	must(t, s.RunActions(ctx()))
	copies := h.imap.Messages("Sent")
	row, _ := h.message(id)
	if len(copies) != 1 || len(h.imap.Messages("Archive")) != 0 || row.UID != copies[0].UID {
		t.Errorf("copies %d, row uid %d", len(copies), row.UID)
	}
}

// SendTests.aSentMadeHereGivesWayToTheServersOwnOnceItShowsUp
func TestASentMadeHereGivesWayToTheServersOwnOnceItShowsUp(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.KeepFoldersUnderInbox(false)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("filed outside the Inbox")
	}
	h.imap.AddFolder("INBOX.Sent", `\Sent`)
	h.imap.AddFolder("INBOX.Drafts", `\Drafts`)
	must(t, s.SyncFolders(ctx()))
	must(t, s.RunActions(ctx()))
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	var sents []string
	for _, f := range folders {
		if f.Kind == model.FolderSent {
			sents = append(sents, f.Path)
		}
	}
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("INBOX.Sent")) != 1 || len(h.pending()) != 0 ||
		!slices.Equal(sents, []string{"INBOX.Sent"}) || !h.inSent(id) {
		t.Errorf("sent folders %v", sents)
	}
}

// SendTests.aSentMessageFlaggedBeforeFilingTakesTheUIDOfItsCopy
func TestASentMessageFlaggedBeforeFilingTakesTheUIDOfItsCopy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	h.imap.RefuseNextAppend("Sent")
	_ = s.RunActions(ctx())
	h.enqueue(model.SetFlagged(id, true))
	must(t, s.RunActions(ctx()))
	copies := h.imap.Messages("Sent")
	row, _ := h.message(id)
	if len(copies) != 1 || row.UID != copies[0].UID {
		t.Errorf("copies %d, row uid %d", len(copies), row.UID)
	}
}

// SendTests.aDraftWithAnUnwritableMessageIDStillGoes
func TestADraftWithAnUnwritableMessageIDStillGoes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	long := strings.Repeat("x", 1_000) + "@example.org"
	raw := []byte("From: jk@example.org\r\nTo: bo@example.org\r\nSubject: Plans\r\nMessage-ID: <" + long + ">\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nSee you\r\n")
	h.enqueue(model.Send(h.localDraft(0, raw, long)))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.pending()) != 0 {
		t.Error("not sent")
	}
}

// FolderListTests.draftsMissingFromListKeepsAQueuedSendAndSendsIt
func TestDraftsMissingFromAListKeepsAQueuedSendAndSendsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.AddFolder("Sent", `\Sent`)
	h.imap.AddFolder("Brouillons", `\Drafts`)
	h.imap.AddFolder("Trash", `\Trash`)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	// The server leaves Drafts out of LIST once; the queued send and its draft stay.
	h.imap.LeaveOutOfList("Brouillons")
	must(t, s.SyncFolders(ctx()))
	if _, ok := h.message(id); !ok || len(h.pending()) != 1 {
		t.Fatal("the draft or its send went")
	}
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 || len(h.pending()) != 0 {
		t.Error("not sent and filed")
	}
}

// DraftCalendarPartTests: a draft's attached calendar file stays an attachment; its REPLY is
// its calendar part.
func TestADraftsCalendarPart(t *testing.T) {
	t.Parallel()
	draft := func(method string) mime.Message {
		ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + method,
			"BEGIN:VEVENT", "UID:d1@example.org", "DTSTAMP:20261101T080000Z", "DTSTART:20261110T080000Z",
			"SUMMARY:Planning", "END:VEVENT", "END:VCALENDAR", ""}, "\r\n")
		lines := []string{"From: jk@example.org", "To: bo@example.org", "Subject: Planning", "MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="b1"`, "", "--b1", "Content-Type: text/plain; charset=utf-8", "",
			"See the file.", "", "--b1", `Content-Type: text/calendar; charset=utf-8; name="invite.ics"`,
			`Content-Disposition: attachment; filename="invite.ics"`, "", ics, "--b1--", ""}
		m, err := mime.Parse([]byte(strings.Join(lines, "\r\n")), mime.DefaultLimits())
		must(t, err)
		return m
	}
	calendar, attachments := calendarAndAttachments(draft("PUBLISH"))
	if calendar != nil || len(attachments) != 1 || attachments[0].Filename != "invite.ics" {
		t.Errorf("PUBLISH: %v, %+v", calendar, attachments)
	}
	calendar, attachments = calendarAndAttachments(draft("REPLY"))
	if calendar == nil || calendar.Method != "REPLY" || len(attachments) != 0 {
		t.Errorf("REPLY: %v, %+v", calendar, attachments)
	}
}

// SyncJournalTests.aSendIsNotedAsSendNotAsMail and twoRefusalsInOneRunAreBothNoted: each send is
// noted by its code, a refusal too.
func TestEverySendIsNotedByItsCode(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "bo@example.org"}})
	s := h.synced()
	for _, header := range []string{"one@example.org", "two@example.org"} {
		h.enqueue(model.Send(h.localDraft(0, draftData(t, header), header)))
	}
	_ = s.RunActions(ctx())
	want := []string{"smtp.recipient_rejected.550", "smtp.recipient_rejected.550"}
	if got := h.journal.sends(); !slices.Equal(got, want) {
		t.Errorf("journal = %v", got)
	}
}

// SyncJournalTests.aSearchWritesNothing
func TestASearchNotesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	_, _ = s.SearchServer(ctx(), ServerQuery{Words: []string{"anything"}}, 10)
	if got := h.journal.sends(); len(got) != 0 {
		t.Errorf("journal = %v", got)
	}
}

// A send of a message no longer in Drafts (sent already, or moved away) sends nothing.
func TestASendOfAMessageNoLongerADraftSendsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if n := len(h.smtp.Received()); n != 1 || len(h.pending()) != 0 {
		t.Fatalf("%d received, %d queued", n, len(h.pending()))
	}
}

// A stop right after the server took the message (the run's context cancelled past the 250)
// still records it as sent: after a restart it is not sent again.
func TestAStopPastTheServersAnswerDoesNotSendAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	run, stop := context.WithCancel(ctx())
	s.afterTaken = stop
	_ = s.RunActions(run)
	s.Retire()
	restarted := h.syncer()
	must(t, restarted.RunActions(ctx()))
	must(t, restarted.RunActions(ctx()))
	if n := len(h.smtp.Received()); n != 1 || !h.inSent(id) || len(h.pending()) != 0 {
		t.Fatalf("%d received, %d queued", n, len(h.pending()))
	}
}

// A draft that can't be made into a message is refused for good, as a server's refusal is: it
// stays a draft marked with why, its send is done with, and the journal never notes it as sent.
func TestASendOfAnUnreadableDraftKeepsItMarked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	data := []byte("From: jk@example.org\r\nTo: " + strings.Repeat("a", 250) + "@example.org\r\nSubject: Plans\r\n" +
		"Message-ID: <draft1@example.org>\r\n\r\nSee you\r\n")
	id := h.localDraft(0, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	draft, _ := h.message(id)
	if draft.NotSent != model.DraftUnreadable || draft.Folder != h.folder(model.FolderDrafts).ID || len(h.pending()) != 0 ||
		len(h.smtp.Received()) != 0 || slices.Contains(h.journal.sends(), "") {
		t.Fatalf("draft %+v, %d queued, journal %v", draft, len(h.pending()), h.journal.sends())
	}
}

// A send whose reply to the message's data never came may have gone: it is marked unsure and
// never sent again unasked, so no recipient gets it twice.
func TestAfterDataFailureIsNotRetried(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.smtp.DropAfterData()
	h.enqueue(model.Send(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no failure said")
	}
	draft, _ := h.message(id)
	if len(h.pending()) != 0 || draft.NotSent != model.MaybeSent {
		t.Fatalf("draft = %+v, %d queued", draft, len(h.pending()))
	}
	_ = s.RunActions(ctx())
	if n := len(h.smtp.Received()); n > 1 {
		t.Errorf("sent %d times", n)
	}
}

// bodiless is a draft row with no body kept here.
func (h *harness) bodiless() model.MessageID {
	h.t.Helper()
	ids, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderDrafts).ID, []model.MessageRow{{
		Thread: "draft1@example.org", From: model.Address{Email: "jk@example.org"},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: "draft1@example.org",
	}})
	must(h.t, err)
	return ids[0]
}

// A queued send, save or filing of a message with no body here is never counted as done: the send
// is refused with why, the others stay queued with a failure said.
func TestQueuedSendWithoutBodyIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.bodiless()
	h.enqueue(model.Send(id))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	if draft, _ := h.message(id); draft.NotSent != model.DraftUnreadable || len(h.smtp.Received()) != 0 {
		t.Fatalf("send: draft %+v", draft)
	}
	for _, a := range []model.Action{model.SaveDraft(id), model.FileSent(id)} {
		h.enqueue(a)
		if err := s.RunActions(ctx()); err == nil {
			t.Errorf("%v: no failure said", a.Kind)
		}
		if len(h.pending()) == 0 {
			t.Errorf("%v: counted as done", a.Kind)
		}
		for _, p := range h.pending() {
			must(t, h.store.Complete(ctx(), p.ID))
		}
	}
}
