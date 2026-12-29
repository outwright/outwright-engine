// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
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
	return h.syncerWithAt(ps, func() time.Time { return fixedNow })
}

// syncerWithAt is syncerWith on the clock now.
func (h *harness) syncerWithAt(ps *Protections, now func() time.Time) *Syncer {
	h.t.Helper()
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: now, Journal: h.journal, Protections: ps})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	return s
}

// keepBody keeps raw as the message's body, opened through ps, as a fetched body is kept.
func (h *harness) keepBody(ps *Protections, id model.MessageID, raw []byte) {
	h.t.Helper()
	_, err := ps.keepBody(ctx(), h.store, h.account, id, raw)
	must(h.t, err)
}

// MARK: opening and indexing (ProtectedRowTests)

// MARK: learning (OpeningSyncTests)

// MARK: sending and saving (ProtectedSendTests)

var sendRecipients = []string{"bo@example.org", "cy@example.org", "dee@example.org"}

func encryptFor(plain bool, list ...string) *model.ProtectionRequirement {
	if list == nil {
		list = sendRecipients
	}
	return &model.ProtectionRequirement{Protection: "test", Recipients: slices.Sorted(slices.Values(list)), PlainChosen: plain, Kind: model.ProtectEncrypt}
}

// protectedDraft is a local draft asking for r.
func (h *harness) protectedDraft(r *model.ProtectionRequirement) model.MessageID {
	h.t.Helper()
	id := h.fresh()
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

// MARK: writing
