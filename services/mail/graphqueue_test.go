// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The owner's queued changes over Graph: marks, moves, deletes, folders, drafts and sends.

// queueOn is a Graph syncer of the account carrying ps, its folders read.
func (g *graphMail) queueOn(ps *Protections) *GraphSyncer {
	g.t.Helper()
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, Journal: g.journal, Protections: ps}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	must(g.t, s.SyncFolders(ctx()))
	return s
}

// inboxMessage is a message Graph has in the Inbox, synced: its Graph id and its row.
func (g *graphMail) inboxMessage(s *GraphSyncer, subject string) (string, model.MessageID) {
	g.t.Helper()
	gid := g.graph.PutMail(g.folders["inbox"], g.message(subject, fixedNow.Add(-time.Hour)))
	must(g.t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == subject {
			return gid, r.ID
		}
	}
	g.t.Fatalf("%s not synced", subject)
	return "", 0
}

// folderOf is the Graph folder the message is in, "" when Graph has it nowhere.
func (g *graphMail) folderOf(gid string) string {
	g.t.Helper()
	state, _, err := g.other().MailState(ctx(), []string{gid})
	must(g.t, err)
	return state[gid].FolderID
}

// withMessageID is the Graph ids of the folder's messages with the Message-ID.
func (g *graphMail) withMessageID(folder, messageID string) []string {
	g.t.Helper()
	found, err := g.other().MailWithMessageID(ctx(), folder, messageID)
	must(g.t, err)
	return found
}

// sentMIME is each MIME message Graph was given to send.
func (g *graphMail) sentMIME() []mime.Message {
	g.t.Helper()
	var out []mime.Message
	for _, s := range g.graph.Sent() {
		if s.MIME == nil {
			continue
		}
		m, err := mime.ParseHeaders(s.MIME, mime.DefaultLimits())
		must(g.t, err)
		out = append(out, m)
	}
	return out
}

func emails(list []mime.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, strings.ToLower(a.Email))
	}
	slices.Sort(out)
	return out
}

func (g *graphMail) noneQueued() {
	g.t.Helper()
	if p := g.pending(); len(p) != 0 {
		g.t.Fatalf("still queued %+v", p)
	}
}

func TestGraphQueueSetsReadAndFlagged(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.inboxMessage(s, "Lunch")
	g.enqueue(model.SetRead(id, true))
	g.enqueue(model.SetFlagged(id, true))
	must(t, s.RunActions(ctx()))
	if m, ok := g.graph.HeldMail(gid); !ok || !m.IsRead || !m.Flagged {
		t.Fatalf("Graph has %+v", m)
	}
	g.noneQueued()
}

func TestAGraphFolderSyncSendsTheQueueFirst(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.inboxMessage(s, "Lunch")
	g.enqueue(model.SetRead(id, true))
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	if m, _ := g.graph.HeldMail(gid); !m.IsRead {
		t.Fatal("the folder synced before its queued change went")
	}
	if r, _ := g.harness.message(id); !r.IsRead {
		t.Fatal("the sync took the server's old state back")
	}
}

func TestGraphQueueMovesAndTheRowFollows(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.inboxMessage(s, "Lunch")
	archive := g.folder(model.FolderArchive)
	g.enqueue(model.MoveTo(id, archive.ID))
	must(t, s.RunActions(ctx()))
	if got := g.folderOf(gid); got != g.folders["archive"] {
		t.Fatalf("Graph has it in %q", got)
	}
	rows := g.rows(model.FolderArchive)
	if len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("archive holds %+v", rows)
	}
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	must(t, s.SyncFolder(ctx(), archive.ID))
	if rows := g.rows(model.FolderArchive); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("after a sync archive holds %+v", rows)
	}
	if r, ok := g.harness.message(id); !ok || r.Folder != archive.ID {
		t.Fatalf("the row is %+v", r)
	}
	g.noneQueued()
}

func TestGraphQueueDeletesToDeletedItemsAndForGood(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.inboxMessage(s, "Lunch")
	g.enqueue(model.Delete(id))
	must(t, s.RunActions(ctx()))
	if got := g.folderOf(gid); got != g.folders["deleteditems"] {
		t.Fatalf("Graph has it in %q", got)
	}
	if r, ok := g.harness.message(id); !ok || r.Folder != g.folder(model.FolderTrash).ID || r.UID == 0 {
		t.Fatalf("the row is %+v", r)
	}
	g.enqueue(model.Delete(id))
	must(t, s.RunActions(ctx()))
	if _, ok := g.graph.HeldMail(gid); ok {
		t.Fatal("Graph still has it")
	}
	g.noneQueued()
}

// graphFolderNames is the names of Graph's folders at the top of the mailbox.
func (g *graphMail) graphFolderNames() []string {
	g.t.Helper()
	listed, err := g.other().MailFolders(ctx())
	must(g.t, err)
	var out []string
	for _, f := range listed {
		if f.ParentID == "" {
			out = append(out, f.DisplayName)
		}
	}
	return out
}

func TestGraphQueueFolderCreateRenameDelete(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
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
	g.noneQueued()
}

func TestAGraphFolderChangeRefusedIsUndone(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.AddMailFolder(graphserver.MailFolder{Name: "Work"})
	s := g.queueOn(nil)
	work := g.folderAt("Work")
	_, err := g.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	g.graph.FailNextWith(graphserver.Failure{Status: 400, Code: "ErrorInvalidRequest"})
	if err := s.RunActions(ctx()); !errors.Is(err, &SyncError{Kind: KindFolderChangeRefused}) {
		t.Fatalf("RunActions: %v", err)
	}
	if f, err := g.store.Folder(ctx(), work.ID); err != nil || f.Path != "Work" {
		t.Fatalf("the folder is %+v, %v", f, err)
	}
	g.noneQueued()
}

func TestAFolderWhoseAnswerWasLostIsMadeOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	made := g.makeFolder("Receipts", nil)
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	must(t, s.RunActions(ctx()))
	n := 0
	for _, name := range g.graphFolderNames() {
		if name == "Receipts" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("Graph has Receipts %d times", n)
	}
	must(t, s.SyncFolders(ctx()))
	if f := g.folderAt("Receipts"); f.ID != made.ID {
		t.Fatalf("the folder is %+v", f)
	}
	g.noneQueued()
}

func TestGraphSendCarriesBcc(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	sent := g.sentMIME()
	if len(sent) != 1 {
		t.Fatalf("sent %d", len(sent))
	}
	if got := emails(sent[0].Bcc); !slices.Equal(got, []string{"dee@example.org"}) {
		t.Fatalf("Bcc %q", got)
	}
	if !g.inSent(id) {
		t.Fatal("the draft is not the owner's copy in Sent")
	}
	g.noneQueued()
}

// protectedWire is a protected message's wire: To Bo, Cc Cy, its top level encrypted.
var protectedWire = []byte("From: jk@example.org\r\nTo: bo@example.org\r\nCc: cy@example.org\r\nSubject: ...\r\n" +
	"Message-ID: <draft1@example.org>\r\n" +
	"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"b\"\r\n\r\n" +
	"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
	"--b\r\nContent-Type: application/octet-stream\r\n\r\n-----BEGIN-----\r\n--b--\r\n")

var encrypted = &model.ProtectionRequirement{Protection: "test", Kind: model.ProtectEncrypt}

func TestGraphSendProtectedOneSubmissionCarriesBcc(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(protections(sealed(Submission{Wire: protectedWire,
		Recipients: []string{"bo@example.org", "cy@example.org", "dee@example.org"}})))
	g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	raw := g.graph.Sent()
	if len(raw) != 1 || !bytes.HasSuffix(raw[0].MIME, protectedWire) {
		t.Fatalf("sent %d", len(raw))
	}
	sent := g.sentMIME()
	if got := emails(sent[0].Bcc); !slices.Equal(got, []string{"dee@example.org"}) {
		t.Fatalf("Bcc %q", got)
	}
	g.noneQueued()
}

// Graph's documentation does not say a MIME-made draft keeps its body when its recipients are
// changed, so a protection that makes several submissions is refused rather than sent changed.
func TestGraphSendWithBccProtectedIsRefusedAsBcc(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(protections(sealed(
		Submission{Wire: protectedWire, Recipients: []string{"bo@example.org"}},
		Submission{Wire: protectedWire, Recipients: []string{"cy@example.org"}})))
	id := g.queued(encrypted)
	_ = s.RunActions(ctx())
	if n := len(g.graph.Sent()); n != 0 {
		t.Fatalf("sent %d", n)
	}
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.ProtectedBcc || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// uploads is a test client that carries what is sent to Microsoft's upload host to the fake.
func (g *graphMail) uploads(s *GraphSyncer) {
	g.graph.UploadsOn("outlook.office.com")
	fake := strings.TrimSuffix(strings.TrimPrefix(g.graph.URL, "http://"), "/v1.0/")
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "outlook.office.com" {
			r = r.Clone(r.Context())
			r.URL.Scheme, r.URL.Host, r.Host = "http", fake, fake
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// largeDraft is a plain draft (To Bo, Bcc Dee) with an attachment past Graph's MIME limit.
func (g *graphMail) largeDraft(file []byte) model.MessageID {
	g.t.Helper()
	b, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Bcc: []mime.Address{{Email: "dee@example.org"}},
		Subject: "Photos", TextBody: "Attached", Date: fixedNow, MessageID: "large1@example.org",
		Attachments: []mime.Attachment{{Filename: "photos.zip", MIMEType: "application/zip", Data: file}}}, true)
	must(g.t, err)
	return g.localDraft(0, b, "large1@example.org")
}

func TestGraphSendLargePlainGoesByUploadSession(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	g.uploads(s)
	file := bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16)
	id := g.largeDraft(file)
	g.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	sent := g.graph.Sent()
	if len(sent) != 1 || len(sent[0].Message.Attachments) != 1 || !bytes.Equal(sent[0].Message.Attachments[0].Data, file) {
		t.Fatalf("sent %d", len(sent))
	}
	if m := sent[0].Message; !slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Bcc, []string{"dee@example.org"}) {
		t.Fatalf("sent to %q, Bcc %q", m.To, m.Bcc)
	}
	uploaded := slices.ContainsFunc(g.graph.Requests(), func(r graphserver.Request) bool { return strings.HasPrefix(r.Path, "/upload/") })
	if !uploaded {
		t.Fatal("nothing went by an upload session")
	}
	if !g.inSent(id) {
		t.Fatal("the draft is not the owner's copy in Sent")
	}
	g.noneQueued()
}

// inlineFake is a fake protection that also makes its message inline (InlineProtection): inline,
// or failure; cancel, when set, is called first (a run stopped meanwhile).
type inlineFake struct {
	*fakeProtection
	inline  mime.Outgoing
	failure error
	cancel  func()
	asked   []mime.Outgoing
}

func (f *inlineFake) ProtectInline(_ context.Context, _ model.Account, r Request) (mime.Outgoing, error) {
	f.asked = append(f.asked, r.Message)
	if f.cancel != nil {
		f.cancel()
	}
	if f.failure != nil {
		return mime.Outgoing{}, f.failure
	}
	return f.inline, nil
}

// largeInline is an inlineFake for a protected message too large for one MIME request, its inline
// form a text and file.
func largeInline() *inlineFake {
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte("A"), 3_500_000)...)
	return &inlineFake{fakeProtection: sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}}),
		inline: mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
			Cc: []mime.Address{{Email: "cy@example.org"}}, Subject: "...", TextBody: "-----BEGIN PGP MESSAGE-----", Date: fixedNow,
			Attachments: []mime.Attachment{{Filename: "report.pdf.pgp", MIMEType: "application/octet-stream",
				Data: bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16)}}}}
}

// An inline form that cannot be made refuses the send, the draft kept: a missing key as such.
func TestGraphSendLargeProtectedWhoseInlineFailsStaysInDrafts(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		failure error
		want    model.SendRefusal
	}{
		{errors.New("no inline form"), model.ProtectedTooLarge},
		{&model.KeyMissingError{Recipients: []string{"cy@example.org"}}, model.ProtectionKeyMissing},
	} {
		g := newGraphMail(t)
		p := largeInline()
		p.failure = c.failure
		s := g.queueOn(NewProtections(p))
		g.uploads(s)
		id := g.queued(encrypted)
		_ = s.RunActions(ctx())
		if n := len(g.graph.Sent()); n != 0 {
			t.Fatalf("%v: sent %d", c.failure, n)
		}
		r, ok := g.harness.message(id)
		if !ok || r.NotSent != c.want || r.Folder != g.folder(model.FolderDrafts).ID {
			t.Errorf("%v: the draft is %+v", c.failure, r)
		}
	}
}

// A run stopped while the inline form is made refuses nothing: the send waits for the next run.
func TestGraphSendLargeProtectedStoppedGoingInlineIsNotRefused(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	p := largeInline()
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	p.cancel, p.failure = cancel, context.Canceled
	s := g.queueOn(NewProtections(p))
	g.uploads(s)
	id := g.queued(encrypted)
	_ = s.RunActions(run)
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Fatalf("not sent %q", r.NotSent)
	}
	p.cancel, p.failure = nil, nil
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d", n)
	}
	g.noneQueued()
}

// An inline send whose answer was lost sends its draft again, once: no new draft, no new form.
func TestGraphSendLargeProtectedInlineLostIsSentOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	p := largeInline()
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return now }, Journal: g.journal, Protections: NewProtections(p)}, g.graph.URL)
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	g.uploads(s)
	id := g.queued(encrypted)
	g.graph.LoseNextSend()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 4 {
		now = now.Add(answerLostWait)
		_ = s.RunActions(ctx())
	}
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if len(p.asked) != 1 || g.draftsMade() != 1 {
		t.Fatalf("inline form made %d times, drafts %d", len(p.asked), g.draftsMade())
	}
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Fatalf("the draft is %+v", r)
	}
}

// A protected message too large for one MIME request goes as its protection's inline message: a
// draft made as JSON, its files by upload session, and the owner's copy in Sent as before.
func TestGraphSendLargeProtectedGoesInlineWhenItsProtectionCan(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte("A"), 3_500_000)...)
	file := bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16)
	text := "-----BEGIN PGP MESSAGE-----\r\n\r\nwcBMA\r\n-----END PGP MESSAGE-----\r\n"
	p := &inlineFake{fakeProtection: sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}}),
		inline: mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
			Cc: []mime.Address{{Email: "cy@example.org"}}, Subject: "...", TextBody: text, Date: fixedNow,
			MessageID:   "inline1@example.org",
			Attachments: []mime.Attachment{{Filename: "report.pdf.pgp", MIMEType: "application/octet-stream", Data: file}}}}
	s := g.queueOn(NewProtections(p))
	g.uploads(s)
	id := g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	if len(p.asked) != 1 {
		t.Fatalf("asked for the inline message %d times", len(p.asked))
	}
	sent := g.graph.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %d", len(sent))
	}
	m := sent[0].Message
	if m.InternetMessageID == "<inline1@example.org>" || m.InternetMessageID == "" {
		t.Errorf("sent with Message-ID %q, not the draft's", m.InternetMessageID)
	}
	if m.Subject != "..." || m.Body != text || !slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Cc, []string{"cy@example.org"}) {
		t.Fatalf("sent %q to %q cc %q: %q", m.Subject, m.To, m.Cc, m.Body)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "report.pdf.pgp" || !bytes.Equal(m.Attachments[0].Data, file) {
		t.Fatalf("attachments %d", len(m.Attachments))
	}
	if !g.inSent(id) {
		t.Fatal("the draft is not the owner's copy in Sent")
	}
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Fatalf("not sent %q", r.NotSent)
	}
	g.noneQueued()
}

func TestGraphSendLargeProtectedIsRefusedAndStaysInDrafts(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte("A"), 3_500_000)...)
	s := g.queueOn(protections(sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}})))
	id := g.queued(encrypted)
	_ = s.RunActions(ctx())
	if n := len(g.graph.Sent()); n != 0 {
		t.Fatalf("sent %d", n)
	}
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.ProtectedTooLarge || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

func TestGraphSendRefusalsAreForGood(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		code   string
		want   model.SendRefusal
	}{
		{400, "ErrorMessageSizeExceeded", model.MessageRefused},
		{400, "ErrorInvalidRecipients", model.RecipientRefused},
		// A 403 that refuses this message, not the mailbox's mail.
		{403, "ErrorSendAsDenied", model.SenderUnknown},
		{403, "ErrorMessageSubmissionBlocked", model.MessageRefused},
	} {
		g := newGraphMail(t)
		s := g.queueOn(nil)
		id := g.draft(0)
		g.enqueue(model.Send(id))
		g.graph.RefuseNextSend(graphserver.Failure{Status: c.status, Code: c.code})
		err := s.RunActions(ctx())
		if r, _ := g.harness.message(id); r.NotSent != c.want {
			t.Errorf("%s: not sent %q", c.code, r.NotSent)
		}
		if code := asSync(err).Code(); code == "graph.mail_blocked" || code == "needs_sign_in" {
			t.Errorf("%s: the account is %s", c.code, code)
		}
	}
}

// A send refused for good is noted as not to be tried again (the owner sees it back in Drafts),
// one throttled as to be tried again.
func TestAGraphSendIsNotedAsRetriedOnlyWhenItWillBe(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		failure graphserver.Failure
		retried bool
	}{
		{graphserver.Failure{Status: 403, Code: "ErrorSendAsDenied"}, false},
		{graphserver.Failure{Status: 400, Code: "ErrorMessageSizeExceeded"}, false},
		{graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"}, false},
		{graphserver.Failure{Status: 429}, true},
	} {
		g := newGraphMail(t)
		s := g.queueOn(nil)
		g.enqueue(model.Send(g.draft(0)))
		for range lasting(c.failure.Status) {
			g.graph.RefuseNextSend(c.failure)
		}
		_ = s.RunActions(ctx())
		if got := g.journal.retried(); !slices.Equal(got, []bool{c.retried}) {
			t.Errorf("%d %s: noted %v, codes %v", c.failure.Status, c.failure.Code, got, g.journal.sends())
		}
	}
}

// A send refused with a code of the mailbox's, mail consented: the mailbox's mail is blocked.
func TestGraphSendAccessDeniedIsMailBlocked(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"ErrorAccessDenied", "AccessDenied", "Authorization_RequestDenied", ""} {
		g := newGraphMail(t)
		s := g.queueOn(nil)
		id := g.draft(0)
		g.enqueue(model.Send(id))
		g.graph.RefuseNextSend(graphserver.Failure{Status: 403, Code: code})
		err := s.RunActions(ctx())
		if got := asSync(err).Code(); got != "graph.mail_blocked" {
			t.Errorf("%q: the account is %q (%v)", code, got, err)
		}
		if r, _ := g.harness.message(id); r.NotSent != model.MessageRefused {
			t.Errorf("%q: not sent %q", code, r.NotSent)
		}
	}
}

// A send whose account must sign in again stays queued, and is noted as tried again.
func TestAGraphSendWaitingOnASignInIsNotedAsRetried(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t, "https://graph.microsoft.com/Calendars.ReadWrite", "offline_access")
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.Send(id))
	g.graph.RefuseNextSend(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	err := s.RunActions(ctx())
	if code := asSync(err).Code(); code != "needs_sign_in" {
		t.Fatalf("the account is %q (%v)", code, err)
	}
	if got := g.journal.retried(); !slices.Equal(got, []bool{true}) {
		t.Errorf("noted %v", got)
	}
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Errorf("not sent %q", r.NotSent)
	}
}

func TestGraphSendFromAnAliasKeepsTheMIMEFrom(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.withAlias(model.SenderAddress{Email: "info@example.org", Name: "Info"})
	s := g.queueOn(nil)
	g.enqueue(model.Send(g.draftFrom(mime.Address{Name: "Info", Email: "info@example.org"})))
	must(t, s.RunActions(ctx()))
	sent := g.sentMIME()
	if len(sent) != 1 || len(sent[0].From) != 1 || sent[0].From[0].Email != "info@example.org" {
		t.Fatalf("sent %+v", sent)
	}
}

func TestGraphDraftSaveReplacesThePrevious(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.SaveDraft(id))
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<draft1@example.org>"); len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	changed, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Plans changed", TextBody: "See you at one",
		Date: fixedNow, MessageID: "draft1@example.org"}, true)
	must(t, err)
	g.keepBody(nil, id, changed)
	g.enqueue(model.SaveDraft(id))
	must(t, s.RunActions(ctx()))
	found := g.withMessageID(g.folders["drafts"], "<draft1@example.org>")
	if len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	if m, _ := g.graph.HeldMail(found[0]); m.Subject != "Plans changed" {
		t.Fatalf("Drafts holds %q", m.Subject)
	}
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderDrafts).ID))
	if rows := g.rows(model.FolderDrafts); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("Drafts here %+v", rows)
	}
	g.noneQueued()
}

func TestADraftWhoseAnswerWasLostIsSavedOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.SaveDraft(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<draft1@example.org>"); len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderDrafts).ID))
	if rows := g.rows(model.FolderDrafts); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("Drafts here %+v", rows)
	}
	g.noneQueued()
}

func TestGraphFileSentDeletesTheServerDraftAndSentIsNotDoubled(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.SaveDraft(id))
	must(t, s.RunActions(ctx()))
	g.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if found := g.withMessageID(g.folders["drafts"], "<draft1@example.org>"); len(found) != 0 {
		t.Fatalf("Graph's Drafts still holds %q", found)
	}
	if found := g.withMessageID(g.folders["sentitems"], "<draft1@example.org>"); len(found) != 1 {
		t.Fatalf("Graph's Sent Items holds %q", found)
	}
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderDrafts).ID))
	must(t, s.SyncFolder(ctx(), g.folder(model.FolderSent).ID))
	sent := g.folder(model.FolderSent).ID
	n, err := g.store.HeldIn(ctx(), []model.FolderID{sent})
	must(t, err)
	if rows := g.rows(model.FolderSent); n != 1 || len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("%d held in Sent, numbered %+v", n, rows)
	}
	if rows := g.rows(model.FolderDrafts); len(rows) != 0 {
		t.Fatalf("Drafts here %+v", rows)
	}
	g.noneQueued()
}

func TestASendWhoseAnswerWasLostIsSentOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	id := g.draft(0)
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if !g.inSent(id) {
		t.Fatal("the draft is not the owner's copy in Sent")
	}
	g.noneQueued()
}

func TestAQueuedSendSurvivesTheMoveToGraph(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	data := draftData(t, "")
	id := h.localDraft(h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`), data, "draft1@example.org")
	h.enqueue(model.Send(id))
	g := graphOn(t, h, mailConsent)
	s := g.queueOn(nil)
	must(t, s.RunActions(ctx()))
	sent := g.sentMIME()
	if len(sent) != 1 || sent[0].MessageID != "draft1@example.org" {
		t.Fatalf("sent %+v", sent)
	}
	if n := len(h.smtp.Received()); n != 0 {
		t.Fatalf("SMTP took %d", n)
	}
	g.noneQueued()
}

// A draft edited and a folder made while the account was on IMAP, both still queued, survive the
// account's first Graph sync: the draft reaches Graph's Drafts as last edited, the folder is made.
func TestAnEditedDraftAndAMadeFolderSurviveTheMoveToGraph(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	data := draftData(t, "")
	id := h.localDraft(h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`), data, "draft1@example.org")
	edited, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Plans changed", TextBody: "See you at one",
		Date: fixedNow, MessageID: "draft1@example.org"}, true)
	must(t, err)
	h.keepBody(nil, id, edited)
	h.enqueue(model.SaveDraft(id))
	made := h.makeFolder("Receipts", nil)
	g := graphOn(t, h, mailConsent)
	s := g.queueOn(nil)
	if f := g.folderAt("Receipts"); f.ID != made.ID {
		t.Fatalf("the folder made is %+v", f)
	}
	must(t, s.RunActions(ctx()))
	found := g.withMessageID(g.folders["drafts"], "<draft1@example.org>")
	if len(found) != 1 {
		t.Fatalf("Drafts holds %q", found)
	}
	if m, _ := g.graph.HeldMail(found[0]); m.Subject != "Plans changed" {
		t.Fatalf("Drafts holds %q", m.Subject)
	}
	if got := g.graphFolderNames(); !slices.Contains(got, "Receipts") {
		t.Fatalf("Graph has %q", got)
	}
	if _, ok := g.harness.message(id); !ok {
		t.Fatal("the draft is gone here")
	}
	g.noneQueued()
}

// clocked is a Graph syncer of the account on a clock the test moves, its folders read.
func (g *graphMail) clocked(now *time.Time) *GraphSyncer {
	g.t.Helper()
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return *now }, Journal: g.journal}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	must(g.t, s.SyncFolders(ctx()))
	return s
}

// draftsMade is how many drafts were made as JSON.
func (g *graphMail) draftsMade() int {
	n := 0
	for _, r := range g.graph.Requests() {
		if path, _, _ := strings.Cut(r.Path, "?"); r.Method == http.MethodPost && path == "/v1.0/me/messages" {
			n++
		}
	}
	return n
}

// A send whose answer was lost while Graph still had its copy in the Outbox is not sent again.
func TestALostSendWhoseCopyIsInTheOutboxGoesOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.graph.SendsWaitInOutbox()
	g.enqueue(model.Send(g.draft(0)))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	g.noneQueued()
}

// A send whose answer was lost is never sent again on its own: it is looked for, quietly, and
// refused as maybe sent once lostSendLimit passes with no copy found, for the owner to decide.
func TestALostSendIsNeverSentAgainOnItsOwn(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	id := g.draft(0)
	g.enqueue(model.Send(id))
	g.graph.LoseNextSend()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	_ = s.RunActions(ctx())
	if len(g.pending()) == 0 {
		t.Fatal("the send is no longer queued")
	}
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if n := len(g.graph.Sent()); n != 0 {
		t.Fatalf("sent %d times", n)
	}
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// A send whose answer was lost, its copy filed by Graph only minutes later, is never sent again.
func TestALostSendFiledLateIsNotSentAgain(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.graph.HoldSentCopies()
	g.enqueue(model.Send(g.draft(0)))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 4 {
		now = now.Add(75 * time.Second)
		_ = s.RunActions(ctx())
	}
	g.graph.ReleaseSentCopies()
	now = now.Add(answerLostWait)
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	g.noneQueued()
}

// One whose copy never shows is refused, to Drafts, as maybe sent: never sent a second time.
func TestALostSendWithNoCopyIsRefusedAsMaybeSent(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.graph.HoldSentCopies()
	id := g.draft(0)
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// answersFirst has the syncer's requests answer picks answered by it, never reaching Graph; the
// rest go on as before.
func answersFirst(s *GraphSyncer, answer func(*http.Request) *http.Response) {
	inner := http.DefaultTransport
	if s.http != nil && s.http.Transport != nil {
		inner = s.http.Transport
	}
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if a := answer(r); a != nil {
			return a, nil
		}
		return inner.RoundTrip(r)
	})}
}

// throttled is a 429 answer to r, with the Retry-After given ("" for none).
func throttled(r *http.Request, retryAfter string) *http.Response {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h, Body: http.NoBody, Request: r}
}

// isSend is whether r is a send: sendMail, or a draft's send.
func isSend(r *http.Request) bool {
	return r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/sendMail") || strings.HasSuffix(r.URL.Path, "/send"))
}

// A large send whose draft's send lost its answer, its next try throttled (Graph surely did not
// take it), sends that same draft later: once, and never refused.
func TestALostDraftSendThrottledWhenTriedAgainIsSentOnce(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.LoseNextSend()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	// The test's HTTP client (uploads) sends each request once: its one throttle reaches the
	// service.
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
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if r, _ := g.harness.message(id); r.NotSent != "" {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// A draft an earlier try of a large send left on Graph (its send throttled, its delete too) is
// never taken for the owner's own: once a later try's answer is lost, it is taken away with the
// rest that try left.
func TestADraftLeftByAnEarlierTryIsNotTakenForTheOwners(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	// The test's HTTP client (uploads) sends each request once: each throttle reaches the service.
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
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 1 {
		t.Fatalf("the first try left %q", found)
	}
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 0 {
		t.Fatalf("Graph's Drafts holds %q", found)
	}
}

// A draft a surely failed try of a large send left on Graph (its delete given up) is taken away
// by the next try, though no answer was lost, also when that try is refused.
func TestADraftLeftByAFailedTryIsTakenAwayByTheNext(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	// The test's HTTP client (uploads) sends each request once: each throttle reaches the service.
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
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 1 {
		t.Fatalf("the first try left %q", found)
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 0 {
		t.Fatalf("Graph's Drafts holds %q", found)
	}
}

// A large send whose draft's send lost its answer sends that draft again, never a second one.
func TestALostDraftSendSendsTheSameDraft(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	g.enqueue(model.Send(g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))))
	g.graph.LoseNextSend()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if n := g.draftsMade(); n != 1 {
		t.Fatalf("%d drafts made", n)
	}
	g.noneQueued()
}

// A large send whose draft was made but its answer lost leaves no draft behind on Graph when the
// send is then refused.
func TestALostDraftForASendLeavesNoSecondDraft(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 0 {
		t.Fatalf("Graph's Drafts holds %q", found)
	}
}

// advancesOnSend has the clock move on by d whenever a send reaches Graph, as in a long run.
func (g *graphMail) advancesOnSend(s *GraphSyncer, now *time.Time, d time.Duration) {
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/sendMail") || strings.HasSuffix(r.URL.Path, "/send")) {
			*now = now.Add(d)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

// A send whose answer was lost late in a long run waits from when its answer was lost, not from
// when the run began.
func TestALostSendWaitsFromWhenItsAnswerWasLost(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.advancesOnSend(s, &now, 10*time.Minute)
	g.graph.HoldSentCopies()
	g.enqueue(model.Send(g.draft(0)))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(answerLostWait / 2)
	_ = s.RunActions(ctx())
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
}

// A large send whose draft went while its answer was lost, its copy not yet filed by Graph, is
// never made and sent again: the draft gone is taken as sent, and the send waits for its copy.
func TestALostDraftSendGoneFromGraphWaitsForItsCopy(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	g.graph.HoldSentCopies()
	g.enqueue(model.Send(g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))))
	g.graph.FailAfterNextSend(graphserver.Failure{})
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 3 {
		now = now.Add(2 * answerLostWait)
		_ = s.RunActions(ctx())
	}
	if n, made := len(g.graph.Sent()), g.draftsMade(); n != 1 || made != 1 {
		t.Fatalf("sent %d times, %d drafts made", n, made)
	}
	if len(g.pending()) == 0 {
		t.Fatal("the send is no longer queued")
	}
	g.graph.ReleaseSentCopies()
	now = now.Add(2 * answerLostWait)
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	g.noneQueued()
}

// One whose copy never shows is refused, to Drafts, as maybe sent: never sent a second time.
func TestALostDraftSendWithNoCopyIsRefusedAsMaybeSent(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	g.graph.HoldSentCopies()
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.FailAfterNextSend(graphserver.Failure{})
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	for range 3 {
		now = now.Add(lostSendLimit)
		_ = s.RunActions(ctx())
	}
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.MaybeSent || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// A send Graph answered with a server failure after it took it may have gone: it is not sent
// again at once, and goes once.
func TestASendFailedAfterGraphTookItIsSentOnce(t *testing.T) {
	t.Parallel()
	for _, status := range []int{500, 502, 504} {
		g := newGraphMail(t)
		now := fixedNow
		s := g.clocked(&now)
		g.graph.HoldSentCopies()
		g.enqueue(model.Send(g.draft(0)))
		g.graph.FailAfterNextSend(graphserver.Failure{Status: status})
		_ = s.RunActions(ctx())
		_ = s.RunActions(ctx())
		if n := len(g.graph.Sent()); n != 1 {
			t.Fatalf("%d: sent %d times", status, n)
		}
		g.graph.ReleaseSentCopies()
		now = now.Add(time.Hour)
		must(t, s.RunActions(ctx()))
		if n := len(g.graph.Sent()); n != 1 {
			t.Fatalf("%d: sent %d times", status, n)
		}
		g.noneQueued()
	}
}

// A large send whose draft's making lost its answer deletes only what that try left behind, never
// the owner's own copy in Graph's Drafts, which no row here is mapped to.
func TestALostDraftForASendKeepsTheOwnersOwnCopy(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	own := g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Photos", IsDraft: true,
		InternetMessageID: "<large1@example.org>", To: []string{"bo@example.org"}, Received: fixedNow})
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); !slices.Equal(found, []string{own}) {
		t.Fatalf("Graph's Drafts holds %q, the owner's copy is %q", found, own)
	}
}

// A large send whose draft's making lost its answer, sent whole once it fits Graph's MIME limit,
// deletes what that try left behind first, and only that: refused, it leaves the owner's own copy
// alone in Drafts.
func TestALostDraftForASendThatNowFitsLeavesNoHalfMadeDraft(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	own := g.graph.PutMail(g.folders["drafts"], graphserver.MailMessage{Subject: "Photos", IsDraft: true,
		InternetMessageID: "<large1@example.org>", To: []string{"bo@example.org"}, Received: fixedNow})
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 2 {
		t.Fatalf("Graph's Drafts holds %q after the lost try", found)
	}
	small, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Photos", TextBody: "Attached",
		Date: fixedNow, MessageID: "large1@example.org"}, true)
	must(t, err)
	g.keepBody(nil, id, small)
	now = now.Add(time.Hour)
	g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
	_ = s.RunActions(ctx())
	if r, _ := g.harness.message(id); r.NotSent != model.RecipientRefused {
		t.Fatalf("the draft is %+v", r)
	}
	if !slices.ContainsFunc(g.graph.Requests(), func(r graphserver.Request) bool { return strings.HasSuffix(r.Path, "/sendMail") }) {
		t.Fatal("not tried whole")
	}
	if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); !slices.Equal(found, []string{own}) {
		t.Fatalf("Graph's Drafts holds %q, the owner's copy is %q", found, own)
	}
}

// The account's watch wakes for a send whose answer was lost once its wait is over, not at the
// next poll.
func TestGraphIdleEndsWhenALostSendIsDue(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, IdleTimeout: time.Hour}, g.graph.URL)
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	g.enqueue(model.Send(g.draft(0)))
	p := g.pending()
	must(t, g.store.NoteAnswerLost(ctx(), p[0].ID, fixedNow.Add(-answerLostWait+50*time.Millisecond), "", true))
	// The watch's own time is an hour: one that did not wake for the send would not return.
	watching, cancel := context.WithCancel(ctx())
	t.Cleanup(cancel)
	var err error
	wait.Returns(t, "the watch, which did not wake when the lost send was due", func() {
		_, err = s.Idle(watching, g.folder(model.FolderInbox).ID)
	})
	must(t, err)
}

// A folder name may hold a slash on Graph, which allows it: it is one folder, never one under
// another.
func TestAGraphFolderNameMayHoldASlash(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	made, err := g.c.CreateFolder(ctx(), g.account.ID, "Q1/Q2", nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); !slices.Contains(got, "Q1/Q2") {
		t.Fatalf("Graph has %q", got)
	}
	must(t, s.SyncFolders(ctx()))
	if f, err := g.store.Folder(ctx(), made.ID); err != nil || f.Name != "Q1/Q2" {
		t.Fatalf("the folder is %+v, %v", f, err)
	}
	g.noneQueued()
}

// A folder made on IMAP under its server's prefix, its create still queued as the account moves
// to Graph, is made on Graph; so is one made after the move.
func TestAFolderMadeUnderAnIMAPPrefixIsMadeOnGraph(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	must(t, h.store.SetAccountSetting(ctx(), h.account.ID, store.SettingFolderPrefix, `"INBOX/"`))
	made, err := h.store.CreateFolder(ctx(), h.account.ID, "Receipts", "Receipts", nil, "INBOX/")
	must(t, err)
	g := graphOn(t, h, mailConsent)
	s := g.queueOn(nil)
	must(t, s.RunActions(ctx()))
	later, err := g.c.CreateFolder(ctx(), g.account.ID, "Bills", nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := g.graphFolderNames(); !slices.Contains(got, "Receipts") || !slices.Contains(got, "Bills") {
		t.Fatalf("Graph has %q", got)
	}
	must(t, s.SyncFolders(ctx()))
	for _, id := range []model.FolderID{made.ID, later.ID} {
		if _, err := g.store.Folder(ctx(), id); err != nil {
			t.Fatalf("folder %d: %v", id, err)
		}
	}
	g.noneQueued()
}

// A send whose answer was lost, the clock then set back, waits for its copy lostSendLimit from
// when the clock was set back, not until the clock passes its first loss again.
func TestALostSendAfterTheClockWentBackIsRefusedInTime(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.graph.HoldSentCopies()
	id := g.draft(0)
	g.enqueue(model.Send(id))
	g.graph.DropAnswerOfNextPost()
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	now = now.Add(-3 * time.Hour)
	_ = s.RunActions(ctx())
	for range 3 {
		now = now.Add(lostSendLimit / 2)
		_ = s.RunActions(ctx())
	}
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if r, _ := g.harness.message(id); r.NotSent != model.MaybeSent {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// stopsAfterSend has stop called once a send's answer is back, as a runner stopped meanwhile;
// bounded is false once a delete after it carries no end within graph.CleanupLimit, and deleted
// counts those deletes.
func stopsAfterSend(s *GraphSyncer, stop context.CancelFunc, bounded *bool, deleted *int) {
	inner := s.http.Transport
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			*deleted++
			if r.Context().Err() != nil {
				*bounded = false
			}
			// The cleanup's deadline was set at most CleanupLimit from a moment before this one,
			// read from the same wall clock: it can never lie further out than CleanupLimit from now.
			if at, ok := r.Context().Deadline(); !ok || at.After(time.Now().Add(graph.CleanupLimit)) {
				*bounded = false
			}
		}
		resp, err := inner.RoundTrip(r)
		if isSend(r) {
			stop()
		}
		return resp, err
	})}
}

// A large send's draft whose send was refused is taken away though the run stopped meanwhile, and
// that cleanup ends within graph.CleanupLimit; so is one whose send's answer was lost first.
func TestALargeSendsCleanupOnAStoppedRunIsBounded(t *testing.T) {
	t.Parallel()
	for _, lostFirst := range []bool{false, true} {
		g := newGraphMail(t)
		now := fixedNow
		s := g.clocked(&now)
		g.uploads(s)
		id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
		g.enqueue(model.Send(id))
		if lostFirst {
			g.graph.LoseNextSend()
			if err := s.RunActions(ctx()); err == nil {
				t.Fatal("the lost answer went unnoticed")
			}
			now = now.Add(answerLostWait)
		}
		run, stop := context.WithCancel(ctx())
		bounded, deleted := true, 0
		stopsAfterSend(s, stop, &bounded, &deleted)
		g.graph.RefuseNextSend(graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"})
		_ = s.RunActions(run)
		stop()
		if deleted == 0 || !bounded {
			t.Fatalf("lost first %v: %d deletes, bounded %v", lostFirst, deleted, bounded)
		}
		if found := g.withMessageID(g.folders["drafts"], "<large1@example.org>"); len(found) != 0 {
			t.Fatalf("lost first %v: Graph's Drafts holds %q", lostFirst, found)
		}
	}
}

// A large send whose draft's send lost its answer, its message since come to fit Graph's MIME
// limit (its held bytes changed), only ever sends that same draft again: nothing goes by sendMail,
// and the mail goes once.
func TestALostDraftSendIsNeverSentBySendMail(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.uploads(s)
	g.graph.HoldSentCopies()
	id := g.largeDraft(bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16))
	g.enqueue(model.Send(id))
	g.graph.FailAfterNextSend(graphserver.Failure{})
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost answer went unnoticed")
	}
	small, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Photos", TextBody: "A link instead",
		Date: fixedNow, MessageID: "large1@example.org"}, true)
	must(t, err)
	g.keepBody(nil, id, small)
	for range 3 {
		now = now.Add(2 * answerLostWait)
		_ = s.RunActions(ctx())
	}
	if n := len(g.sentMIME()); n != 0 {
		t.Fatalf("%d sent by sendMail", n)
	}
	if n := len(g.graph.Sent()); n != 1 {
		t.Fatalf("sent %d times", n)
	}
}

// #44: a folder made and one under it at once, before either reaches Graph, are made in order,
// the second under the first.
func TestGraphFolderChangesFollowOneAnother(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	work := g.makeFolder("Work", nil)
	year := g.makeFolder("2026", &work.ID)
	must(t, s.RunActions(ctx()))
	listed, err := g.other().MailFolders(ctx())
	must(t, err)
	parents := map[string]string{}
	ids := map[string]string{}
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
	g.noneQueued()
}

// #43: a message keeps its id through moves queued at once over Graph, the last into a folder an
// earlier one took it to: after the run and a sync of each folder, the row is the same, in Junk.
func TestAMovedMessageKeepsItsIDOverGraph(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	_, id := g.inboxMessage(s, "Lunch")
	archive, junk := g.folder(model.FolderArchive), g.folder(model.FolderJunk)
	g.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportJunk))
	g.enqueue(model.MoveTo(id, archive.ID))
	g.enqueue(model.MoveTo(id, junk.ID))
	must(t, s.RunActions(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderArchive, model.FolderJunk} {
		must(t, s.SyncFolder(ctx(), g.folder(kind).ID))
	}
	if rows := g.rows(model.FolderJunk); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("Junk holds %+v, want %d", rows, id)
	}
	g.noneQueued()
}

// #43 over IMAP: the same, by the server's COPYUID.
func TestAMovedMessageKeepsItsIDOverIMAP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.AddFolder("Archive", `\Archive`)
	h.imap.Deliver(mail("file me"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	archive, junk := h.folder(model.FolderArchive), h.folder(model.FolderJunk)
	h.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportJunk))
	h.enqueue(model.MoveTo(id, archive.ID))
	h.enqueue(model.MoveTo(id, junk.ID))
	must(t, s.RunActions(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderArchive, model.FolderJunk} {
		must(t, s.SyncFolder(ctx(), h.folder(kind).ID))
	}
	if rows := h.rows(model.FolderJunk); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("Junk holds %+v, want %d", rows, id)
	}
}
