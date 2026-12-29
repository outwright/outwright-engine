// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

func (h *harness) inSent(id model.MessageID) bool {
	r, ok := h.message(id)
	return ok && r.Folder == h.folder(model.FolderSent).ID
}

// TestASendFromDraftToSent is a draft sent: submitted, filed in Sent, the draft removed; dropped
// connections and stops that file one copy and send once; a draft that cannot be written or has no
// body; a message with a calendar part.
func TestASendFromDraftToSent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(serverDraft, data, "draft1@example.org")

	// 1. Sent: submitted to all three, no Bcc on the wire, the own copy with it, filed as the draft's row.
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d received", len(received))
	}
	if to := slices.Sorted(slices.Values(received[0].To)); received[0].From != "jk@example.org" || !slices.Equal(to, []string{"bo@example.org", "cy@example.org", "dee@example.org"}) {
		t.Errorf("envelope %s → %v", received[0].From, to)
	}
	if wire := string(received[0].Data); strings.Contains(wire, "dee@example.org") || !strings.Contains(wire, "draft1@example.org") {
		t.Errorf("wire = %s", wire)
	}
	sent := h.imap.Messages("Sent")
	if len(sent) != 1 || !slices.Contains(sent[0].Flags, `\Seen`) || !strings.Contains(string(sent[0].Data), "dee@example.org") {
		t.Fatalf("sent = %+v", sent)
	}
	if len(h.imap.Messages("Drafts")) != 0 || len(h.rows(model.FolderDrafts)) != 0 || !h.inSent(id) || len(h.pending()) != 0 {
		t.Error("the draft stayed, or the row is not the copy in Sent")
	}
	if got := h.journal.sends(); !slices.Equal(got, []string{""}) {
		t.Errorf("journal = %v", got)
	}
	row, _ := h.message(id)
	if !row.Date.Equal(fixedNow) {
		t.Errorf("the copy is dated %v, its Date header says %v", row.Date, fixedNow)
	}
	c, _ := h.coordinator()
	if opened, err := c.Open(ctx(), id); err != nil || len(opened.Bcc) != 1 || opened.Bcc[0].Email != "dee@example.org" {
		t.Errorf("opened with bcc %+v, %v", opened.Bcc, err)
	}

	// 2. A draft the server never had is sent; a draft with a calendar goes with it as the text's
	// alternative, once.
	unsaved := h.fresh()
	h.enqueue(model.Send(unsaved))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 2 || !h.inSent(unsaved) || len(h.imap.Messages("Sent")) != 2 {
		t.Error("an unsaved draft was not sent and filed")
	}
	ics := []byte("BEGIN:VCALENDAR\r\nMETHOD:REPLY\r\nEND:VCALENDAR\r\n")
	withCal, err := mime.Write(mime.Outgoing{
		From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "org@example.org"}},
		Subject: "Accepted: Planning", TextBody: "Accepted", Date: fixedNow, MessageID: "cal@example.org",
		Calendar: &mime.CalendarPart{Method: "REPLY", Data: ics},
	}, true)
	must(t, err)
	h.enqueue(model.Send(h.localDraft(0, withCal, "cal@example.org")))
	must(t, s.RunActions(ctx()))
	all := h.smtp.Received()
	wire, err := mime.Parse(all[len(all)-1].Data, mime.DefaultLimits())
	must(t, err)
	if wire.Calendar == nil || wire.Calendar.Method != "REPLY" || !bytes.Equal(wire.Calendar.Data, ics) || len(wire.Attachments) != 1 {
		t.Errorf("wire = %+v", wire)
	}

	// 3. A drop around filing the copy files exactly one; a stop after the send, or past the
	// server's answer, sends no more.
	for _, afterStoring := range []bool{false, true} {
		dropID := "drop" + strconv.FormatBool(afterStoring) + "@example.org"
		d := h.localDraft(0, draftData(t, dropID), dropID)
		h.enqueue(model.Send(d))
		h.imap.DropAtAppend("Sent", afterStoring)
		sentBefore, receivedBefore := len(h.imap.Messages("Sent")), len(h.smtp.Received())
		_ = s.RunActions(ctx())
		s.Disconnect()
		must(t, s.RunActions(ctx()))
		if got := len(h.imap.Messages("Sent")) - sentBefore; got != 1 || len(h.smtp.Received())-receivedBefore != 1 || len(h.pending()) != 0 {
			t.Errorf("after storing %v: %d copies filed, %d sent", afterStoring, got, len(h.smtp.Received())-receivedBefore)
		}
		must(t, h.store.RemoveMessage(ctx(), d))
	}
	stopped := h.fresh()
	h.enqueue(model.Send(stopped))
	stop := errors.New("the daemon stops")
	s.afterSubmission = func() error { return stop }
	receivedBefore := len(h.smtp.Received())
	if err := s.RunActions(ctx()); !errors.Is(err, stop) {
		t.Fatalf("err = %v", err)
	}
	s.afterSubmission = nil
	s.Retire()
	restarted := h.syncer()
	must(t, restarted.RunActions(ctx()))
	must(t, restarted.RunActions(ctx()))
	if got := len(h.smtp.Received()) - receivedBefore; got != 1 || !h.inSent(stopped) || len(h.pending()) != 0 {
		t.Errorf("%d sent after a stop and a restart", got)
	}
	again := h.fresh()
	h.enqueue(model.Send(again))
	run, stopRun := context.WithCancel(ctx())
	restarted.afterTaken = stopRun
	receivedBefore = len(h.smtp.Received())
	_ = restarted.RunActions(run)
	restarted.afterTaken = nil
	restarted.Retire()
	last := h.syncer()
	must(t, last.RunActions(ctx()))
	must(t, last.RunActions(ctx()))
	if got := len(h.smtp.Received()) - receivedBefore; got != 1 || !h.inSent(again) {
		t.Errorf("%d sent after a stop past the server's answer", got)
	}

	// 4. A draft that cannot be made into a message, or has no body here, is refused for good and
	// marked; the other queued changes stay queued with the failure said.
	bad := h.localDraft(0, []byte("From: jk@example.org\r\nTo: "+strings.Repeat("a", 250)+"@example.org\r\nSubject: Plans\r\n"+
		"Message-ID: <draft1@example.org>\r\n\r\nSee you\r\n"), "draft1@example.org")
	h.enqueue(model.Send(bad))
	if err := last.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	if d, _ := h.message(bad); d.NotSent != model.DraftUnreadable || len(h.pending()) != 0 || slices.Contains(h.journal.sends(), "x") {
		t.Errorf("draft %+v, %d queued", d, len(h.pending()))
	}
	bodiless := h.bodiless()
	h.enqueue(model.Send(bodiless))
	if err := last.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said for a draft with no body")
	}
	if d, _ := h.message(bodiless); d.NotSent != model.DraftUnreadable {
		t.Errorf("draft %+v", d)
	}
	for _, a := range []model.Action{model.SaveDraft(bodiless), model.FileSent(bodiless)} {
		h.enqueue(a)
		if err := last.RunActions(ctx()); err == nil || len(h.pending()) == 0 {
			t.Errorf("%v: counted as done (%v)", a.Kind, err)
		}
		for _, p := range h.pending() {
			must(t, h.store.Complete(ctx(), p.ID))
		}
	}

	// 5. A send whose answer to the data never came may have gone: marked unsure and never sent again.
	maybe := h.fresh()
	h.smtp.DropAfterData()
	h.enqueue(model.Send(maybe))
	receivedBefore = len(h.smtp.Received())
	if err := last.RunActions(ctx()); err == nil {
		t.Fatal("no failure said")
	}
	if d, _ := h.message(maybe); len(h.pending()) != 0 || d.NotSent != model.MaybeSent {
		t.Fatalf("draft = %+v, %d queued", d, len(h.pending()))
	}
	_ = last.RunActions(ctx())
	if got := len(h.smtp.Received()) - receivedBefore; got > 1 {
		t.Errorf("sent %d times", got)
	}
}

// TestASendThatTheServerDefersOrRefuses is the SMTP side's answers: a temporary failure kept and tried
// again after a gap, a refusal for good that marks the draft and lets later changes run, a refused
// session that says nothing of the message, a sign-in not as offered, the recipients of a second
// transaction.
func TestASendThatTheServerDefersOrRefuses(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.smtp.AnswerMail(450)
	clock := &movingClock{at: fixedNow}
	s := h.pausedSyncer(clock)
	id := h.fresh()
	h.enqueue(model.Send(id))
	for range 3 {
		if err := s.RunActions(ctx()); err != nil {
			t.Errorf("the deferral failed the account's sync: %v", err)
		}
	}
	if n := h.smtp.Mails(); n != 1 {
		t.Fatalf("the server saw %d MAIL while it asked to wait", n)
	}
	if d, _ := h.message(id); d.NotSent != "" || len(h.pending()) != 1 || len(h.imap.Messages("Sent")) != 0 {
		t.Fatalf("draft %+v, %d queued", d, len(h.pending()))
	}
	clock.move(deferredSendGap)
	_ = s.RunActions(ctx())
	if n := h.smtp.Mails(); n != 2 {
		t.Errorf("the server saw %d MAIL once the next try was due", n)
	}
	for range maxAttempts {
		clock.move(deferredSendGap)
		_ = s.RunActions(ctx())
	}
	d, _ := h.message(id)
	if d.NotSent != model.MessageRefused || len(h.pending()) != 0 || len(h.smtp.Received()) != 0 {
		t.Errorf("draft %+v, %d queued after %d MAIL", d, len(h.pending()), h.smtp.Mails())
	}
	if classes := h.journal.sendClasses(); len(classes) == 0 || classes[len(classes)-1] != model.FailureRefused {
		t.Errorf("the sends journaled as %v", classes)
	}

	// A draft without a Message-ID keeps the one made for its first try.
	var lines []string
	for _, l := range strings.Split(string(draftData(t, "")), "\r\n") {
		if !strings.HasPrefix(l, "Message-ID:") {
			lines = append(lines, l)
		}
	}
	mh := newHarness(t)
	mclk := &movingClock{at: fixedNow}
	ms0 := mh.pausedSyncer(mclk)
	nid := mh.localDraft(0, []byte(strings.Join(lines, "\r\n")), "")
	mh.smtp.AnswerMail(450)
	mh.enqueue(model.Send(nid))
	_ = ms0.RunActions(ctx())
	row, _ := mh.message(nid)
	minted := row.MessageIDHeader
	body, err := mh.store.Body(ctx(), nid)
	must(t, err)
	if minted == "" || headers(t, body).MessageID != minted {
		t.Fatalf("minted %q, kept %q", minted, headers(t, body).MessageID)
	}
	mh.smtp.AnswerMail(0)
	mclk.move(deferredSendGap)
	must(t, ms0.RunActions(ctx()))
	if got := mh.smtp.Received(); len(got) != 1 || !strings.Contains(string(got[0].Data), minted) {
		t.Errorf("received %d", len(got))
	}

	// A refusal for good keeps the draft marked and lets later changes run; sent again, the mark goes.
	r := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 550}})
	rs := r.synced()
	rid := r.draft(0)
	r.enqueue(model.Send(rid))
	r.enqueue(model.SaveDraft(rid))
	if err := rs.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	if d, _ := r.message(rid); len(r.pending()) != 0 || d.Folder != r.folder(model.FolderDrafts).ID || d.NotSent != model.RecipientRefused ||
		len(r.imap.Messages("Drafts")) != 1 || len(r.smtp.Received()) != 0 {
		t.Errorf("draft = %+v", d)
	}
	r.enqueue(model.Send(rid))
	if d, _ := r.message(rid); d.NotSent != "" {
		t.Error("the mark stayed")
	}

	// A server that refuses the session says nothing about the message.
	for _, c := range [][2]int{{554, 250}, {220, 550}} {
		g := newHarness(t, harnessOptions{smtp: smtpserver.Options{GreetingCode: c[0], EHLOCode: c[1]}})
		gs := g.synced()
		gid := g.draft(0)
		g.enqueue(model.Send(gid))
		if err := gs.RunActions(ctx()); err == nil {
			t.Fatal("no failure")
		}
		if d, _ := g.message(gid); d.NotSent != "" || len(g.pending()) != 1 {
			t.Errorf("%v: draft = %+v, %d queued", c, d, len(g.pending()))
		}
	}

	// A sign-in not as offered keeps the send and asks for no sign-in.
	for _, setup := range []func(*smtpserver.Server){
		func(s *smtpserver.Server) { s.AnswerAuth("504 5.5.4 Mechanism not supported") },
		func(s *smtpserver.Server) { s.Announce([]string{"fake.example", "AUTH CRAM-MD5"}) },
	} {
		a := newHarness(t)
		setup(a.smtp)
		as := a.synced()
		aid := a.draft(0)
		a.enqueue(model.Send(aid))
		if err := as.RunActions(ctx()); err != nil {
			t.Errorf("a sign-in not as offered: %v", err)
		}
		if d, _ := a.message(aid); d.NotSent != "" || len(a.pending()) != 1 {
			t.Errorf("draft %+v, %d queued", d, len(a.pending()))
		}
	}

	// The sender is the draft's own: an alias goes under its name, the account's own address under
	// the account's; an address no longer the account's is refused; a kept draft shows its sender.
	sn := newHarness(t)
	sn.withAlias(model.SenderAddress{Email: "info@example.org", Name: "Info"})
	ss := sn.synced()
	sn.enqueue(model.Send(sn.draftFrom(mime.Address{Name: "Info", Email: "INFO@example.org"})))
	sn.enqueue(model.Send(sn.draftFrom(mime.Address{Email: sn.account.Email})))
	gone := sn.draftFrom(mime.Address{Email: "gone@example.org"})
	sn.enqueue(model.Send(gone))
	_ = ss.RunActions(ctx())
	got := sn.smtp.Received()
	if len(got) != 2 || got[0].From != "info@example.org" || got[1].From != sn.account.Email {
		t.Fatalf("received %+v", got)
	}
	if m, err := mime.ParseHeaders(got[0].Data, mime.DefaultLimits()); err != nil || len(m.From) != 1 || m.From[0].Name != "Info" {
		t.Errorf("from %+v, %v", m.From, err)
	}
	if m, err := mime.ParseHeaders(got[1].Data, mime.DefaultLimits()); err != nil || len(m.From) != 1 || m.From[0].Name != "Göran" {
		t.Errorf("from %+v, %v", m.From, err)
	}
	if row, _ := sn.message(gone); row.NotSent != model.SenderUnknown {
		t.Errorf("a sender no longer the account's: not sent %q", row.NotSent)
	}
	sc, _ := sn.coordinator()
	draftReq, err := sc.Compose(ctx(), writing.Request{Kind: writing.KindNew, Sender: "info@example.org", To: []string{"bo@example.org"}}, 0)
	must(t, err)
	kept, err := sc.KeepDraft(ctx(), draftReq, false)
	must(t, err)
	if row, _ := sn.message(kept); row.From != (model.Address{Name: "Info", Email: "info@example.org"}) {
		t.Errorf("a kept draft shows %+v", row.From)
	}

	// A second transaction the server defers goes later to the rest only.
	m := newHarness(t, harnessOptions{smtp: smtpserver.Options{MaxRecipients: 2}})
	m.smtp.RefuseRecipientOnce("dee@example.org", 450)
	mclock := &movingClock{at: fixedNow}
	ms := m.pausedSyncer(mclock)
	m.enqueue(model.Send(m.draft(0)))
	must(t, ms.RunActions(ctx()))
	if len(m.pending()) != 1 {
		t.Fatalf("%d queued", len(m.pending()))
	}
	mclock.move(deferredSendGap)
	must(t, ms.RunActions(ctx()))
	var every []string
	for _, mm := range m.smtp.Received() {
		every = append(every, mm.To...)
	}
	slices.Sort(every)
	if !slices.Equal(every, []string{"bo@example.org", "cy@example.org", "dee@example.org"}) || len(m.pending()) != 0 {
		t.Errorf("received by %v, %d queued", every, len(m.pending()))
	}
}

// TestAHeldSend is Undo send: a send held waits, what is queued behind it goes, a hold too far ahead
// or past is sent at once, the wake sends it, release sends it now, discard takes it back unless it is
// under way, a restart keeps it, and the hold is rounded up; the same through JMAP and Graph.
func TestAHeldSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Lunch"), "INBOX")
	told := &heldTimes{}
	s := h.heldSyncer(told)
	until := fixedNow.Add(10 * time.Second)
	h.enqueue(heldSend(h.fresh(), until))
	h.enqueue(model.SetRead(h.storedInbox()[0].ID, true))
	must(t, s.RunActions(ctx()))
	if q := h.queuedActions(); len(q) != 1 || q[0].Kind != model.ActionSend || len(h.smtp.Received()) != 0 {
		t.Fatalf("queued %+v, sent %d", q, len(h.smtp.Received()))
	}
	if got := told.all(); len(got) == 0 || !got[len(got)-1].Equal(until) {
		t.Fatalf("told %v, want %v", got, until)
	}
	if got := h.imap.Messages("INBOX")[0].Flags; !slices.Contains(got, `\Seen`) {
		t.Errorf("the change behind the held send did not go: %v", got)
	}
	if _, err := h.store.ReleaseHeld(ctx(), h.account.ID); err != nil {
		t.Fatal(err)
	}
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 {
		t.Fatalf("sent %d once released", len(h.smtp.Received()))
	}
	// Held further ahead than a hold can be (the clock went back), or already past, goes at once.
	h.enqueue(heldSend(h.fresh(), fixedNow.Add(time.Hour)))
	h.enqueue(heldSend(h.fresh(), fixedNow.Add(-time.Second)))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 3 {
		t.Errorf("sent %d, want the held-too-far and the past one both", len(h.smtp.Received()))
	}

	// With a started coordinator: the wake, release, discard, a restart.
	k := newHarness(t)
	c, clock := k.heldCoordinator()
	k.keepHeld(c, 10*time.Second)
	if len(k.smtp.Received()) != 0 {
		t.Fatalf("sent %d while held", len(k.smtp.Received()))
	}
	clock.add(10 * time.Second)
	k.paces.fire(t, PaceHold)
	wait.Until(t, "the held send to go at its time", func() bool { return len(k.smtp.Received()) == 1 })
	_, queued := k.keepHeld(c, 10*time.Second)
	lock := c.cfg.Locks.For(k.account.ID)
	if !lock.Claim(queued) {
		t.Fatal("the send was claimed already")
	}
	if err := c.DiscardSend(ctx(), queued); !errors.Is(err, ErrNoSuchChange) {
		t.Fatalf("discard of a send under way: %v", err)
	}
	lock.Unclaim(queued)
	discardedID, discarded := k.keepHeld(c, 10*time.Second)
	must(t, c.DiscardSend(ctx(), discarded))
	n, err := c.ReleaseHeld(ctx(), k.account.ID)
	must(t, err)
	if row, ok := k.message(discardedID); !ok || row.Folder != k.folder(model.FolderDrafts).ID {
		t.Errorf("the discarded draft is %+v (%v)", row, ok)
	}
	if n != 1 {
		t.Errorf("released %d, want the one not discarded", n)
	}
	// The coordinator sends what was released in the background.
	wait.Until(t, "the released send to go", func() bool { return len(k.smtp.Received()) >= 2 })
	if len(k.smtp.Received()) != 2 {
		t.Errorf("sent %d: the discarded one must stay unsent", len(k.smtp.Received()))
	}
	// Sent again after Undo (the draft reopened and kept as itself), the taken-back message goes once
	// and leaves no draft behind.
	again, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, To: []string{"bo@example.org"}, Subject: "Plans"}, 0)
	must(t, err)
	again.Replaces = discardedID
	if _, _, err := c.KeepDraftHeld(ctx(), again, true, 0); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "the taken-back message sent again", func() bool { return len(k.smtp.Received()) >= 3 })
	wait.Until(t, "no draft left of it", func() bool {
		row, ok := k.message(discardedID)
		return !ok || row.Folder != k.folder(model.FolderDrafts).ID
	})
	if len(k.smtp.Received()) != 3 {
		t.Errorf("sent %d, the taken-back message once", len(k.smtp.Received()))
	}

	// A send held when the engine stopped still waits after a restart; the hold is rounded up.
	w := newHarness(t)
	w.synced()
	w.enqueue(heldSend(w.draft(0), fixedNow.Add(5*time.Second)))
	wclock := &testClock{now: fixedNow}
	w.paces.atOnce()
	wc, _ := w.coordinator(wclock.shape)
	w.start(wc)
	w.paces.started(t, PaceHold)
	if len(w.smtp.Received()) != 0 {
		t.Fatalf("sent %d while held", len(w.smtp.Received()))
	}
	wclock.add(5 * time.Second)
	w.paces.fire(t, PaceHold)
	wait.Until(t, "the held send to go after the restart", func() bool { return len(w.smtp.Received()) == 1 })
	rclock := &testClock{now: fixedNow.Add(500 * time.Millisecond)}
	rc, _ := w.coordinator(rclock.shape)
	w.start(rc)
	w.keepHeld(rc, 10*time.Second)
	if q := w.queuedActions(); !slices.ContainsFunc(q, func(a model.Action) bool { return a.Kind == model.ActionSend && a.HoldUntil == fixedNow.Unix()+11 }) {
		t.Errorf("queued %+v, the hold not rounded up", q)
	}

	// Over JMAP and over Graph a held send waits and goes once released.
	j := newJMAPMail(t)
	js := j.synced()
	j.enqueue(heldSend(j.localDraft(0, draftData(t, ""), "draft1@example.org"), fixedNow.Add(10*time.Second)))
	must(t, js.RunActions(ctx()))
	if len(j.smtp.Received()) != 0 {
		t.Fatalf("submitted %d while held", len(j.smtp.Received()))
	}
	if _, err := j.store.ReleaseHeld(ctx(), j.account.ID); err != nil {
		t.Fatal(err)
	}
	must(t, js.RunActions(ctx()))
	if len(j.smtp.Received()) != 1 {
		t.Errorf("submitted %d once released", len(j.smtp.Received()))
	}
	g := newGraphMail(t)
	gs := g.queueOn(nil)
	g.enqueue(heldSend(g.draft(0), fixedNow.Add(10*time.Second)))
	must(t, gs.RunActions(ctx()))
	if len(g.sentMIME()) != 0 {
		t.Fatalf("sent %d while held", len(g.sentMIME()))
	}
	if _, err := g.store.ReleaseHeld(ctx(), g.account.ID); err != nil {
		t.Fatal(err)
	}
	must(t, gs.RunActions(ctx()))
	if len(g.sentMIME()) != 1 {
		t.Errorf("sent %d once released", len(g.sentMIME()))
	}
}

// TestAProtectedSend is a message sent through a protection: every submission goes, only the rest
// after a partial failure, an own copy that marks the row, a refusal when the protection or its key is
// missing, and plain sent only for exactly the recipients it was chosen for.
func TestAProtectedSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Without the protection, a protected draft is refused and noted; plain chosen sends plain.
	none := h.syncerWith(NewProtections())
	refused := h.queued(encryptFor(false))
	_ = none.RunActions(ctx())
	if row, _ := h.message(refused); row.NotSent != model.ProtectionUnavailable || len(h.smtp.Received()) != 0 || len(h.pending()) != 0 {
		t.Errorf("not sent %q", row.NotSent)
	}
	if got := h.journal.sends(); !slices.Contains(got, "send.protection_unavailable") {
		t.Errorf("journal = %v", got)
	}
	h.queued(encryptFor(true))
	must(t, none.RunActions(ctx()))
	if got := h.smtp.Received(); len(got) != 1 || !strings.Contains(string(got[0].Data), "See you at noon") {
		t.Fatalf("plain chosen: received %d", len(got))
	}
	other := h.queued(encryptFor(true, "bo@example.org"))
	_ = none.RunActions(ctx())
	if row, _ := h.message(other); row.NotSent != model.ProtectionUnavailable || len(h.smtp.Received()) != 1 {
		t.Errorf("plain chosen for others: not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}

	// Every submission goes; the own copy is filed; the row stays.
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org", "dee@example.org"}})
	s := h.syncerWith(protections(fake))
	before := len(h.smtp.Received())
	id := h.queued(encryptFor(false))
	must(t, s.RunActions(ctx()))
	if got := receivedTo(h.smtp.Received()[before:]); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org", "dee@example.org"}}) {
		t.Fatalf("received %v", got)
	}
	if sent := h.imap.Messages("Sent"); !slices.Contains(texts(sent), "OWN") {
		t.Errorf("sent = %v", texts(sent))
	}
	if _, ok := h.message(id); !ok || len(h.pending()) != 0 {
		t.Error("the row went, or something is left queued")
	}

	// A partial failure sends only the rest at the retry, and sends to nobody twice.
	p := newHarness(t)
	p.smtp.RefuseRecipientOnce("cy@example.org", 450)
	two := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org"}})
	clock := &movingClock{at: fixedNow}
	ps := p.syncerWithAt(protections(two), clock.now)
	p.queued(encryptFor(false, "bo@example.org", "cy@example.org"))
	_ = ps.RunActions(ctx())
	if n := len(p.smtp.Received()); n != 1 || len(p.pending()) != 1 {
		t.Fatalf("%d received, %d queued", n, len(p.pending()))
	}
	clock.move(deferredSendGap)
	must(t, ps.RunActions(ctx()))
	if got := receivedTo(p.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org"}}) || len(p.pending()) != 0 {
		t.Errorf("received %v", got)
	}

	// A refusal after a partial send marks the draft; sent again, the first is not sent to again.
	q := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 550}})
	qs := q.syncerWith(protections(sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org"}})))
	qid := q.queued(encryptFor(false, "bo@example.org", "cy@example.org"))
	_ = qs.RunActions(ctx())
	if row, _ := q.message(qid); row.NotSent != model.RecipientRefused || len(q.smtp.Received()) != 1 {
		t.Fatalf("not sent %q, received %d", row.NotSent, len(q.smtp.Received()))
	}
	q.smtp.AcceptAllRecipients()
	q.enqueue(model.Send(qid))
	must(t, qs.RunActions(ctx()))
	if got := receivedTo(q.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org"}}) {
		t.Errorf("received %v", got)
	}

	// A missing key refuses the send, and every message carries the protection's headers.
	k := newHarness(t)
	missing := sealed()
	missing.failure = &model.KeyMissingError{Recipients: []string{"cy@example.org"}}
	ks := k.syncerWith(protections(missing))
	kid := k.queued(encryptFor(false, "bo@example.org"))
	_ = ks.RunActions(ctx())
	if row, _ := k.message(kid); row.NotSent != model.ProtectionKeyMissing || len(k.smtp.Received()) != 0 {
		t.Errorf("a missing key: not sent %q, received %d", row.NotSent, len(k.smtp.Received()))
	}
	hk := newHarness(t)
	hs := hk.syncerWith(protections(&fakeProtection{header: &mime.Header{Name: "X-Hook", Value: "yes"}}))
	hk.enqueue(model.Send(hk.draft(0)))
	must(t, hs.RunActions(ctx()))
	if got := hk.smtp.Received(); len(got) != 1 || !strings.Contains(string(got[0].Data), "X-Hook: yes") {
		t.Errorf("the protection's header is not on the message")
	}
}
