// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// fakeProtection is a protection for tests. It opens every multipart/encrypted message (every
// message, with handlesAny) as inner with facts; its submissions, own copy, headers and draft
// are what the test sets. It records the account each opening was told and what it learned.
type fakeProtection struct {
	// id is "test" when empty.
	id         model.ProtectionID
	handlesAny bool
	inner      []byte
	facts      *model.ProtectionFacts

	submissions []Submission
	ownCopy     []byte
	failure     error
	header      *mime.Header
	draft       []byte
	// rank is how well it suits the account, nil: not set up; missing makes every encrypting
	// requirement a KeyMissingError naming them; defaults is how it sends a message naming none.
	rank     *int
	missing  []string
	defaults writing.Defaults

	// teaches is whether what it learns from a message changes the keys it holds.
	teaches bool

	mu       sync.Mutex
	accounts []model.AccountID
	learned  []string
}

func newFake(t *testing.T) *fakeProtection {
	return &fakeProtection{
		inner: innerMessage(t, "Budget", "Quarterly numbers", nil), facts: &model.ProtectionFacts{Decryption: model.Decrypted},
		ownCopy: []byte("OWN"), header: &mime.Header{Name: "X-Hook", Value: "yes"},
	}
}

func (f *fakeProtection) ID() model.ProtectionID {
	if f.id == "" {
		return "test"
	}
	return f.id
}

func (f *fakeProtection) Opens(raw []byte) bool { return f.handlesAny || mime.IsEncryptedShape(raw) }

func (f *fakeProtection) Open(_ context.Context, account model.Account, _ []byte) (model.OpenedMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = append(f.accounts, account.ID)
	return model.OpenedMessage{Content: f.inner, Facts: f.facts}, nil
}

func (f *fakeProtection) Protect(context.Context, model.Account, Request) (Sealed, error) {
	if f.failure != nil {
		return Sealed{}, f.failure
	}
	return Sealed{Submissions: f.submissions, OwnCopy: f.ownCopy}, nil
}

func (f *fakeProtection) ProtectDraft(context.Context, model.Account, []byte) ([]byte, bool) {
	return f.draft, f.draft != nil
}

func (f *fakeProtection) Requirement(_ context.Context, _ model.Account, sender string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error) {
	if f.missing != nil && kind.Encrypts() {
		return model.ProtectionRequirement{}, &model.KeyMissingError{Recipients: f.missing}
	}
	return model.ProtectionRequirement{Protection: f.ID(), Recipients: recipients, Kind: kind}, nil
}

func (f *fakeProtection) Rank(context.Context, model.Account, string) (int, bool) {
	if f.rank == nil {
		return 0, false
	}
	return *f.rank, true
}

func (f *fakeProtection) Defaults(context.Context, model.Account, string, []string, bool) (writing.Defaults, bool) {
	return f.defaults, f.rank != nil
}

func (f *fakeProtection) Headers(context.Context, model.Account, string) []mime.Header {
	if f.header == nil {
		return nil
	}
	return []mime.Header{*f.header}
}

func (f *fakeProtection) Learn(_ context.Context, _ model.Account, opened model.OpenedMessage, folder model.FolderKind) bool {
	m, err := mime.ParseHeaders(opened.Content, mime.DefaultLimits())
	if err != nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.learned = append(f.learned, m.Subject+"|"+string(folder))
	return f.teaches
}

func (f *fakeProtection) toldAccounts() []model.AccountID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.accounts)
}

// innerMessage is what the fake opens a message as.
func innerMessage(t *testing.T, subject, text string, files []mime.Attachment) []byte {
	t.Helper()
	b, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "bo@example.org"}, To: []mime.Address{{Email: "jk@example.org"}},
		Subject: subject, TextBody: text, Attachments: files, Date: fixedNow, MessageID: "inner@example.org"}, false)
	must(t, err)
	return b
}

// encryptedMime is a message whose top level is multipart/encrypted (RFC 1847).
func encryptedMime(subject string) []byte {
	return []byte("From: bo@example.org\r\nSubject: " + subject + "\r\n" +
		"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
		"--b\r\nContent-Type: application/octet-stream; name=\"encrypted.asc\"\r\n" +
		"Content-Disposition: attachment; filename=\"encrypted.asc\"\r\n\r\n-----BEGIN-----\r\n--b--\r\n")
}

// protections is a registry of the fakes given; none is the open build's.
func protections(list ...*fakeProtection) *Protections {
	out := make([]Protection, 0, len(list))
	for _, p := range list {
		out = append(out, p)
	}
	return NewProtections(out...)
}

// syncerWith is a syncer of the account carrying ps, its folders read.
func (h *harness) syncerWith(ps *Protections) *Syncer {
	h.t.Helper()
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, Protections: ps})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	return s
}

// inboxRow is a row in the Inbox numbered uid, as a sync stores it; its preview "preview N".
func (h *harness) inboxRow(uid uint32, subject string, thread model.ThreadID, read bool) model.MessageRow {
	return model.MessageRow{UID: uid, Thread: thread, From: model.Address{Email: "bo@example.org"}, Subject: subject,
		Preview: "preview " + string(rune('0'+uid)), Date: fixedNow, IsRead: read, InboxClass: model.InboxFocused}
}

func (h *harness) upsertInbox(row model.MessageRow) model.MessageID {
	h.t.Helper()
	ids, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderInbox).ID, []model.MessageRow{row})
	must(h.t, err)
	return ids[0]
}

// keepBody keeps raw as the message's body, opened through ps, as a fetched body is kept.
func (h *harness) keepBody(ps *Protections, id model.MessageID, raw []byte) {
	h.t.Helper()
	_, err := ps.keepBody(ctx(), h.store, h.account, id, raw)
	must(h.t, err)
}

func (h *harness) found(text string) []model.MessageID {
	h.t.Helper()
	rows, err := h.store.Search(ctx(), "", text, storeFilter(), 10)
	must(h.t, err)
	var out []model.MessageID
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// MARK: opening and indexing (ProtectedRowTests)

// ProtectedRowTests.encryptedShapeShowsEncryptedMessage: without a protection, an encrypted
// message is indexed by its outer headers only.
func TestAnEncryptedShapeShowsAnEncryptedMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(NewProtections(), id, encryptedMime("..."))
	row, _ := h.message(id)
	if !row.IsProtected || row.IsDecrypted || row.Preview != "" || row.Subject != "..." || row.HasAttachment {
		t.Fatalf("row = %+v", row)
	}
	if got := h.found("Encrypted"); len(got) != 0 {
		t.Errorf("found %v", got)
	}
	if got := h.found("BEGIN"); len(got) != 0 {
		t.Errorf("the encrypted part was indexed: %v", got)
	}
}

// Without a protection, an encrypted message opens as what it is: an encrypted part.
func TestTheOpenBuildOpensAnEncryptedMessageAsAnEncryptedPart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(NewProtections(), id, encryptedMime("..."))
	c, _ := h.coordinator()
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if opened.Facts != nil || opened.Text != "" || !slices.ContainsFunc(opened.Parts, func(p Part) bool { return p.Name == "encrypted.asc" }) {
		t.Fatalf("opened = %+v", opened)
	}
}

// ProtectedRowTests.openingIsToldTheStoredMessagesAccount
func TestTheOpeningIsToldTheStoredMessagesAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if got := fake.toldAccounts(); !slices.Equal(got, []model.AccountID{h.account.ID, h.account.ID}) {
		t.Fatalf("told %v", got)
	}
	// What is read is the opened message, and what opening found.
	if opened.Text != "Quarterly numbers" || opened.Facts == nil || opened.Facts.Decryption != model.Decrypted {
		t.Errorf("opened = %+v", opened)
	}
}

// The first protection that opens a message opens it; one that does not open it is not asked,
// and none opening it leaves it as it stands.
func TestTheFirstProtectionThatOpensAMessageWins(t *testing.T) {
	t.Parallel()
	first, second := newFake(t), newFake(t)
	first.handlesAny, second.handlesAny = false, true
	second.id = "second"
	third := newFake(t)
	third.id, third.handlesAny = "third", true
	second.inner = innerMessage(t, "Second", "second", nil)
	plain := msg{subject: "Hej"}.bytes()
	ps := NewProtections(first, second, third)
	if got := ps.Open(ctx(), model.Account{}, plain); string(got.Content) != string(second.inner) || len(first.toldAccounts())+len(third.toldAccounts()) != 0 {
		t.Fatalf("opened %q", got.Content)
	}
	if got := NewProtections(first).Open(ctx(), model.Account{}, plain); string(got.Content) != string(plain) || got.Facts != nil {
		t.Fatalf("opened %+v", got)
	}
}

// ProtectedRowTests.openerRewritesSubjectAndPreview: the index text comes from the opened content.
func TestTheOpeningRewritesSubjectAndPreview(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(protections(newFake(t)), id, encryptedMime("..."))
	row, _ := h.message(id)
	if !row.IsProtected || !row.IsDecrypted || row.Subject != "Budget" || row.Preview != "Quarterly numbers" {
		t.Fatalf("row = %+v", row)
	}
	if got := h.found("Quarterly"); !slices.Equal(got, []model.MessageID{id}) {
		t.Errorf("found %v", got)
	}
	if got := h.found("Budget"); !slices.Equal(got, []model.MessageID{id}) {
		t.Errorf("found %v", got)
	}
}

// ProtectedRowTests.upsertKeepsProtectedSubject
func TestAnUpsertKeepsTheProtectedSubject(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(protections(newFake(t)), id, encryptedMime("..."))
	h.upsertInbox(h.inboxRow(1, "...", "t1", true))
	row, _ := h.message(id)
	if row.Subject != "Budget" || row.Preview != "Quarterly numbers" || !row.IsRead || !row.IsProtected {
		t.Fatalf("row = %+v", row)
	}
}

// ProtectedRowTests.innerAttachmentsDecidePaperclip
func TestTheInnerAttachmentsDecideThePaperclip(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(protections(newFake(t)), id, encryptedMime("..."))
	if row, _ := h.message(id); row.HasAttachment {
		t.Fatal("the encrypted part counts as a file")
	}
}

// ProtectedRowTests.aPlainMessageIsNotProtected
func TestAPlainMessageIsNotProtected(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	id := h.upsertInbox(h.inboxRow(1, "Hej", "t1", false))
	h.keepBody(ps, id, msg{subject: "Hej", body: "hej"}.bytes())
	row, _ := h.message(id)
	if row.IsProtected || row.Preview != "hej" {
		t.Fatalf("row = %+v", row)
	}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if !strings.Contains(opened.Text, "hej") || opened.Facts != nil {
		t.Errorf("opened = %+v", opened)
	}
}

// ProtectedRowTests.upsertKeepsThePaperclipOfAnOpenedRow
func TestAnUpsertKeepsThePaperclipOfAnOpenedRow(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	fake.inner = innerMessage(t, "Budget", "Quarterly numbers", []mime.Attachment{{Filename: "a.txt", MIMEType: "text/plain", Data: []byte("x")}})
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(protections(fake), id, encryptedMime("..."))
	if row, _ := h.message(id); !row.HasAttachment {
		t.Fatal("the inner file is not counted")
	}
	h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	if row, _ := h.message(id); !row.HasAttachment {
		t.Fatal("the upsert dropped the paperclip")
	}
}

// ProtectedRowTests.aRowMarkedByTheHookKeepsItsThreadOnUpsert
func TestARowMarkedByTheOpeningKeepsItsThreadOnUpsert(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	fake.handlesAny = true
	id := h.upsertInbox(h.inboxRow(1, "hej", "own", false))
	h.keepBody(protections(fake), id, msg{subject: "hej", body: "hej"}.bytes())
	if row, _ := h.message(id); !row.IsProtected {
		t.Fatal("not marked")
	}
	h.upsertInbox(h.inboxRow(1, "hej", "subject:hej", false))
	if row, _ := h.message(id); row.Thread != "own" {
		t.Fatalf("thread %s", row.Thread)
	}
}

// ProtectedRowTests.openedRowIsDecryptedAndAnUnopenedOneIsNot
func TestAnOpenedRowIsDecryptedAndAnUnopenedOneIsNot(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(NewProtections(), id, encryptedMime("..."))
	if row, _ := h.message(id); row.IsDecrypted {
		t.Fatal("decrypted without a protection")
	}
	fake := newFake(t)
	fake.inner = innerMessage(t, "Budget", "", nil)
	h.keepBody(protections(fake), id, encryptedMime("..."))
	if row, _ := h.message(id); !row.IsDecrypted || row.Preview != "" {
		t.Fatalf("row = %+v", row)
	}
}

// MARK: learning (OpeningSyncTests)

// OpeningSyncTests.aFetchedBodyIsLearnedFromOnce
func TestAFetchedBodyIsLearnedFromOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Hello", id: "h@example.org"}.bytes(), "INBOX")
	fake := newFake(t)
	s := h.syncerWith(protections(fake))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	row := h.rows(model.FolderInbox)[0]
	must(t, s.FetchBody(ctx(), row.ID))
	must(t, s.FetchBody(ctx(), row.ID))
	if !slices.Equal(fake.learned, []string{"Hello|inbox"}) {
		t.Fatalf("learned %v", fake.learned)
	}
}

// MARK: sending and saving (ProtectedSendTests)

var sendRecipients = []string{"bo@example.org", "cy@example.org", "dee@example.org"}

func encryptFor(plain bool, list ...string) *model.ProtectionRequirement {
	if list == nil {
		list = sendRecipients
	}
	return &model.ProtectionRequirement{Protection: "test", Recipients: slices.Sorted(slices.Values(list)), PlainChosen: plain, Kind: model.ProtectEncrypt}
}

func signed() *model.ProtectionRequirement {
	return &model.ProtectionRequirement{Protection: "test", Kind: model.ProtectSign}
}

// protectedDraft is a local draft asking for r.
func (h *harness) protectedDraft(r *model.ProtectionRequirement) model.MessageID {
	h.t.Helper()
	id := h.draft(0)
	must(h.t, h.store.SetProtection(ctx(), id, r))
	return id
}

// queued is a protected draft whose send is queued.
func (h *harness) queued(r *model.ProtectionRequirement) model.MessageID {
	h.t.Helper()
	id := h.protectedDraft(r)
	h.enqueue(model.Send(id))
	return id
}

func receivedTo(received []smtpserver.Message) [][]string {
	var out [][]string
	for _, m := range received {
		out = append(out, slices.Sorted(slices.Values(m.To)))
	}
	return out
}

func sealed(subs ...Submission) *fakeProtection {
	f := &fakeProtection{submissions: subs, ownCopy: []byte("OWN"), header: &mime.Header{Name: "X-Hook", Value: "yes"}}
	return f
}

// ProtectedSendTests.aRefusalWhileMakingReadyIsNoted
func TestARefusalWhileMakingReadyIsNoted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	h.queued(encryptFor(false))
	_ = s.RunActions(ctx())
	if got := h.journal.sends(); !slices.Equal(got, []string{"send.protection_unavailable"}) {
		t.Fatalf("journal = %v", got)
	}
}

// ProtectedSendTests.queuedProtectedDraftWithoutHookIsRefused
func TestAProtectedDraftWithoutItsProtectionIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	id := h.queued(encryptFor(false))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.ProtectionUnavailable {
		t.Errorf("not sent: %q", row.NotSent)
	}
	if len(h.smtp.Received()) != 0 || len(h.pending()) != 0 {
		t.Error("sent, or left queued")
	}
}

// ProtectedSendTests.plainChosenSendsPlain
func TestPlainChosenSendsPlain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	h.queued(encryptFor(true))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || !strings.Contains(string(received[0].Data), "See you at noon") {
		t.Fatalf("received %d", len(received))
	}
}

// ProtectedSendTests.plainChosenForOtherRecipientsIsRefused
func TestPlainChosenForOtherRecipientsIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	id := h.queued(encryptFor(true, "bo@example.org"))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.ProtectionUnavailable || len(h.smtp.Received()) != 0 {
		t.Errorf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
}

// ProtectedSendTests.hookSubmissionsAllGo
func TestEverySubmissionOfTheProtectionGoes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org", "dee@example.org"}})
	s := h.syncerWith(protections(fake))
	id := h.queued(encryptFor(false))
	must(t, s.RunActions(ctx()))
	if got := receivedTo(h.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org", "dee@example.org"}}) {
		t.Fatalf("received %v", got)
	}
	sent := h.imap.Messages("Sent")
	if len(sent) != 1 || string(sent[0].Data) != "OWN" {
		t.Fatalf("sent = %v", texts(sent))
	}
	if _, ok := h.message(id); !ok || len(h.pending()) != 0 {
		t.Error("the row went, or something is left queued")
	}
}

// ProtectedSendTests.retryAfterPartialSendsOnlyTheRest
func TestARetryAfterAPartialSendSendsOnlyTheRest(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.smtp.RefuseRecipientOnce("cy@example.org", 450)
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org"}})
	s := h.syncerWith(protections(fake))
	h.queued(encryptFor(false, "bo@example.org", "cy@example.org"))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the refused submission went through")
	}
	if n := len(h.smtp.Received()); n != 1 {
		t.Fatalf("%d received", n)
	}
	must(t, s.RunActions(ctx()))
	if got := receivedTo(h.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org"}}) {
		t.Fatalf("received %v", got)
	}
	if len(h.pending()) != 0 {
		t.Error("left queued")
	}
}

// ProtectedSendTests.aRefusalAfterPartialSendsDoesNotResendToTheFirst
func TestARefusalAfterAPartialSendDoesNotSendToTheFirstAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{smtp: smtpserver.Options{RejectRecipient: "cy@example.org", RejectCode: 550}})
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}},
		Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org"}})
	s := h.syncerWith(protections(fake))
	id := h.queued(encryptFor(false, "bo@example.org", "cy@example.org"))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.RecipientRefused || len(h.smtp.Received()) != 1 {
		t.Fatalf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
	// Cy is accepted from now on; the owner sends again.
	h.smtp.AcceptAllRecipients()
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if got := receivedTo(h.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org"}}) {
		t.Fatalf("received %v", got)
	}
}

// ProtectedSendTests.aRetryWithTheSubmissionsInAnotherOrderSendsEachAddressOnce
func TestARetryWithTheSubmissionsInAnotherOrderSendsEachAddressOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.smtp.RefuseRecipientOnce("cy@example.org", 450)
	one := Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}}
	two := Submission{Wire: []byte("TWO"), Recipients: []string{"cy@example.org"}}
	s := h.syncerWith(protections(sealed(one, two)))
	h.queued(encryptFor(false, "bo@example.org", "cy@example.org"))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the refused submission went through")
	}
	s.Retire()
	must(t, h.syncerWith(protections(sealed(two, one))).RunActions(ctx()))
	if got := receivedTo(h.smtp.Received()); !reflect.DeepEqual(got, [][]string{{"bo@example.org"}, {"cy@example.org"}}) {
		t.Fatalf("received %v", got)
	}
}

// ProtectedSendTests.aHookWithNothingToSendRefuses
func TestAProtectionWithNothingToSendRefuses(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed()))
	id := h.queued(encryptFor(false))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.ProtectionUnavailable || len(h.smtp.Received()) != 0 {
		t.Errorf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
}

// ProtectedSendTests.aSubmissionWithoutRecipientsIsNotSettledAsSent
func TestASubmissionWithoutRecipientsIsNotSettledAsSent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed(Submission{Wire: []byte("ONE")})))
	id := h.queued(encryptFor(false))
	_ = s.RunActions(ctx())
	row, _ := h.message(id)
	if row.NotSent != model.InvalidRecipient || row.Folder != h.folder(model.FolderDrafts).ID || len(h.smtp.Received()) != 0 {
		t.Errorf("row = %+v, received %d", row, len(h.smtp.Received()))
	}
}

// ProtectedSendTests.aDraftWithoutRecipientsIsNotSettledAsSent
func TestADraftWithoutRecipientsIsNotSettledAsSent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, Subject: "Plans", TextBody: "Hi",
		Date: fixedNow, MessageID: "draft1@example.org"}, true)
	must(t, err)
	s := h.syncerWith(NewProtections())
	id := h.localDraft(0, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	_ = s.RunActions(ctx())
	row, _ := h.message(id)
	if row.NotSent != model.InvalidRecipient || row.Folder != h.folder(model.FolderDrafts).ID || len(h.smtp.Received()) != 0 {
		t.Errorf("row = %+v, received %d", row, len(h.smtp.Received()))
	}
}

// ProtectedSendTests.keyMissingRefuses
func TestAMissingKeyRefusesTheSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed()
	fake.failure = &model.KeyMissingError{Recipients: []string{"cy@example.org"}}
	s := h.syncerWith(protections(fake))
	id := h.queued(encryptFor(false))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.ProtectionKeyMissing || len(h.smtp.Received()) != 0 {
		t.Errorf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
	if got := h.journal.sends(); !slices.Equal(got, []string{"send.protection_key_missing"}) {
		t.Errorf("journal = %v", got)
	}
}

// ProtectedSendTests.everyMailCarriesHookHeaders
func TestEveryMessageCarriesTheProtectionsHeaders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed()))
	h.queued(nil)
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || !strings.Contains(string(received[0].Data), "\r\nX-Hook: yes") {
		t.Fatalf("received %v", received)
	}
}

// ProtectedSendTests.signedDraftGoesThroughTheProtection: signing decides nothing per recipient.
func TestASignedDraftGoesThroughTheProtection(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed(Submission{Wire: []byte("SIGNED"), Recipients: sendRecipients})))
	h.queued(signed())
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || !strings.HasPrefix(string(received[0].Data), "SIGNED") {
		t.Fatalf("received %v", received)
	}
}

// ProtectedSendTests.signedDraftWithoutTheProtectionGoesAsWritten: a signature hides nothing.
func TestASignedDraftWithoutTheProtectionGoesAsWritten(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	h.queued(signed())
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || !strings.Contains(string(received[0].Data), "See you at noon") {
		t.Fatalf("received %d", len(received))
	}
}

// ProtectedSendTests.signedPlainChoiceForOtherRecipientsIsRefused
func TestASignedPlainChoiceForOtherRecipientsIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed(Submission{Wire: []byte("SIGNED"), Recipients: sendRecipients})))
	other := signed()
	other.Recipients, other.PlainChosen = []string{"bo@example.org"}, true
	id := h.queued(other)
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.ProtectionUnavailable || len(h.smtp.Received()) != 0 {
		t.Errorf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
}

// saved queues a save of a draft asking for r and runs it.
func (h *harness) saved(s *Syncer, r *model.ProtectionRequirement) model.MessageID {
	h.t.Helper()
	id := h.protectedDraft(r)
	h.enqueue(model.SaveDraft(id))
	must(h.t, s.RunActions(ctx()))
	return id
}

// ProtectedSendTests.signedDraftIsKeptAsWritten: a signed draft is not hidden on the server.
func TestASignedDraftIsKeptAsWritten(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed()
	fake.draft = []byte("X")
	h.saved(h.syncerWith(protections(fake)), signed())
	saved := h.imap.Messages("Drafts")
	if len(saved) != 1 || !strings.Contains(string(saved[0].Data), "See you at noon") {
		t.Fatalf("saved %v", texts(saved))
	}
}

// ProtectedSendTests.protectedDraftSavedEncrypted, and encryptUnsignedDraftIsSavedProtected
func TestAProtectedDraftIsSavedAsTheProtectionMakesIt(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.ProtectionKind{model.ProtectEncrypt, model.ProtectEncryptUnsigned} {
		h := newHarness(t)
		fake := sealed()
		fake.draft = []byte("X")
		r := encryptFor(false)
		r.Kind = kind
		id := h.saved(h.syncerWith(protections(fake)), r)
		saved := h.imap.Messages("Drafts")
		if len(saved) != 1 || string(saved[0].Data) != "X" {
			t.Fatalf("%s saved %v", kind, texts(saved))
		}
		body, err := h.store.Body(ctx(), id)
		must(t, err)
		if string(body) != string(draftData(t, "")) {
			t.Errorf("%s: the draft here is not as written", kind)
		}
	}
}

// ProtectedSendTests.protectedDraftTheHookCannotMakeStaysLocal: a draft that asks for protection
// never reaches the server's Drafts in the clear.
func TestAProtectedDraftTheProtectionCannotMakeStaysHere(t *testing.T) {
	t.Parallel()
	for _, ps := range []*Protections{protections(sealed()), NewProtections()} {
		h := newHarness(t)
		id := h.saved(h.syncerWith(ps), encryptFor(false))
		if n := len(h.imap.Messages("Drafts")); n != 0 {
			t.Fatalf("%d on the server", n)
		}
		body, err := h.store.Body(ctx(), id)
		must(t, err)
		if string(body) != string(draftData(t, "")) || len(h.pending()) != 1 {
			t.Errorf("the draft changed, or its save went (%d queued)", len(h.pending()))
		}
	}
}

// ProtectedSendTests.unprotectableSavesDoNotHoldBackTheSend
func TestUnprotectableSavesDoNotHoldBackTheSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(protections(sealed(Submission{Wire: []byte("ONE"), Recipients: sendRecipients})))
	id := h.protectedDraft(encryptFor(false))
	h.enqueue(model.SaveDraft(id))
	h.enqueue(model.SaveDraft(id))
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Drafts")) != 0 || len(h.pending()) != 0 {
		t.Errorf("received %d, %d in Drafts, %d queued", len(h.smtp.Received()), len(h.imap.Messages("Drafts")), len(h.pending()))
	}
}

// encryptedShape is bytes that are multipart/encrypted at the top, as a protection writes them.
var encryptedShape = []byte("From: jk@example.org\r\nSubject: ...\r\nMessage-ID: <draft1@example.org>\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"e\"\r\n\r\n--e--\r\n")

// overwritten is the subject the row keeps once a sync brings the server's outer headers.
func (h *harness) overwritten(id model.MessageID) string {
	h.t.Helper()
	row, ok := h.message(id)
	if !ok || !row.IsProtected {
		h.t.Fatalf("row %+v not marked", row)
	}
	row.Subject, row.IsProtected = "...", false
	_, err := h.store.UpsertMessages(ctx(), row.Folder, []model.MessageRow{row})
	must(h.t, err)
	row, _ = h.message(id)
	return row.Subject
}

// ProtectedSendTests.protectedOwnCopyMarksTheSentRow
func TestAProtectedOwnCopyMarksTheSentRow(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: sendRecipients})
	fake.ownCopy = encryptedShape
	s := h.syncerWith(protections(fake))
	id := h.queued(encryptFor(false))
	must(t, s.RunActions(ctx()))
	if got := h.overwritten(id); got != "Plans" {
		t.Fatalf("subject %q", got)
	}
}

// ProtectedSendTests.protectedDraftOnTheServerMarksItsRow
func TestAProtectedDraftOnTheServerMarksItsRow(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed()
	fake.draft = encryptedShape
	id := h.saved(h.syncerWith(protections(fake)), encryptFor(false))
	if got := h.overwritten(id); got != "Plans" {
		t.Fatalf("subject %q", got)
	}
}

// ProtectedSendTests.anUnprotectableSaveWaitsQuietly: run after run, never given up and never an
// error, until it can be made.
func TestAnUnprotectableSaveWaitsQuietly(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed()
	s := h.syncerWith(protections(fake))
	id := h.protectedDraft(encryptFor(false))
	h.enqueue(model.SaveDraft(id))
	for range maxAttempts + 2 {
		must(t, s.RunActions(ctx()))
	}
	if len(h.pending()) != 1 || len(h.imap.Messages("Drafts")) != 0 {
		t.Fatalf("%d queued, %d in Drafts", len(h.pending()), len(h.imap.Messages("Drafts")))
	}
	s.Retire()
	fake.draft = []byte("X")
	must(t, h.syncerWith(protections(fake)).RunActions(ctx()))
	if len(h.pending()) != 0 || len(h.imap.Messages("Drafts")) != 1 {
		t.Fatalf("%d queued, %d in Drafts", len(h.pending()), len(h.imap.Messages("Drafts")))
	}
}

// MARK: writing

// TestTheOpenBuildRefusesAProtectedWrite: a build without a protection refuses a message asked to
// be signed or encrypted, before anything is kept or sent.
func TestTheOpenBuildRefusesAProtectedWrite(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	c, _ := h.coordinator()
	for _, protect := range []writing.Protect{writing.ProtectSign, writing.ProtectEncrypt, writing.ProtectBoth} {
		_, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, To: []string{"bo@example.org"}, Text: "Hej", Protect: protect}, 0)
		if !errors.Is(err, model.ErrProtectionUnavailable) {
			t.Errorf("%s: %v", protect, err)
		}
	}
	if len(h.rows(model.FolderDrafts)) != 0 || len(h.smtp.Received()) != 0 {
		t.Error("something was kept or sent")
	}
}

// A protected write is kept with its draft, so its send and save go through its protection.
func TestAProtectedWriteIsKeptWithItsDraft(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = protections(newFake(t)) })
	d, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, To: []string{"bo@example.org"}, Text: "Hej", Protect: writing.ProtectBoth}, 0)
	must(t, err)
	id, err := c.KeepDraft(ctx(), d, false)
	must(t, err)
	got, err := h.store.Protection(ctx(), id)
	must(t, err)
	want := &model.ProtectionRequirement{Protection: "test", Recipients: []string{"bo@example.org"}, Kind: model.ProtectEncrypt}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %+v", got)
	}
	// Written again plain, the draft no longer asks for it.
	again, err := c.Compose(ctx(), writing.Request{Kind: writing.KindDraft, From: id, Protect: writing.ProtectNone}, 0)
	must(t, err)
	if _, err := c.KeepDraft(ctx(), again, false); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.Protection(ctx(), id); err != nil || got != nil {
		t.Fatalf("kept %+v, %v", got, err)
	}
}

// A body read whole gives an IMAP account's row the preview and the words for search that the
// owner reads in it: an HTML mail's head and comments are neither. Graph's rows keep the preview
// Graph gave.
func TestABodysFactsAreWhatTheOwnerReads(t *testing.T) {
	t.Parallel()
	raw := []byte("From: a@example.org\r\nTo: b@example.org\r\nSubject: Notice\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><head><title>Notice</title><!--[if mso]><o:PixelsPerInch>96</o:PixelsPerInch><![endif]--></head>" +
		"<body><p>Your key<!-- hidden --> expires</p></body></html>")
	imap := model.Account{ID: "a", Email: "b@example.org", MailVia: model.MailViaIMAP}
	facts, _ := NewProtections().bodyFacts(ctx(), imap, raw)
	if !facts.RefreshPreview || facts.Preview != "Your key expires" {
		t.Errorf("preview %q (refresh %v)", facts.Preview, facts.RefreshPreview)
	}
	if strings.Contains(facts.IndexText, "96") || strings.Contains(facts.IndexText, "hidden") || !strings.Contains(facts.IndexText, "Your key expires") {
		t.Errorf("index %q", facts.IndexText)
	}
	graph := imap
	graph.MailVia = model.MailViaGraph
	if facts, _ := NewProtections().bodyFacts(ctx(), graph, raw); facts.RefreshPreview {
		t.Error("a Graph row's preview is made again")
	}
}
