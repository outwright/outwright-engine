// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
	"github.com/outwright/outwright-engine/store"
)

// Submission is one message as it goes to the server: its bytes and who it is submitted to.
type Submission struct {
	Wire       []byte
	Recipients []string
}

// Sealed is a message a protection made ready to send: what is submitted, in order, and the
// owner's own copy for Sent.
type Sealed struct {
	Submissions []Submission
	OwnCopy     []byte
}

// Request is a message a protection is asked to make ready, and the requirement it was asked with.
type Request struct {
	Message     mime.Outgoing
	Requirement model.ProtectionRequirement
}

// Protection is a way of protecting mail (encrypting it, signing it), joined at start by the
// build's composition. The engine asks it when it opens, indexes, writes, saves and sends a
// message, and never names it.
type Protection interface {
	ID() model.ProtectionID
	// Opens is whether it opens this stored message.
	Opens(raw []byte) bool
	// Open is the stored message as the owner reads it, and what opening it found. An error
	// leaves it read as it stands.
	Open(ctx context.Context, account model.Account, raw []byte) (model.OpenedMessage, error)
	// Protect makes the message ready for the wire, as its requirement asks; a
	// *model.KeyMissingError when it lacks what some recipients need.
	Protect(ctx context.Context, account model.Account, r Request) (Sealed, error)
	// ProtectDraft is the draft as it is kept on the server; false: it cannot be made, and a draft
	// that asks to be hidden then stays off the server (tried again later).
	ProtectDraft(ctx context.Context, account model.Account, raw []byte) ([]byte, bool)
	// The sender everywhere below is the address the message goes out from: the account's own or
	// one of its extra ones.
	// Requirement is what sending a message of the kind to recipients (lower-case, sorted) asks:
	// model.ErrProtectionUnavailable when this protection does not serve the account.
	Requirement(ctx context.Context, account model.Account, sender string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error)
	// Rank is how well it suits writing from the account as the owner set it up (S/MIME's
	// protection-for-compose choice among them); the highest ranked writes. False: it is not set up
	// for the account.
	Rank(ctx context.Context, account model.Account, sender string) (int, bool)
	// Defaults is how a message from the account to recipients (lower-case, sorted) that names no
	// protection is sent, told whether it answers encrypted mail; false when it is off for the
	// account.
	Defaults(ctx context.Context, account model.Account, sender string, recipients []string, encryptedOriginal bool) (writing.Defaults, bool)
	// Headers are what every message sent from the account carries.
	Headers(ctx context.Context, account model.Account, sender string) []mime.Header
	// Learn is told of a message just stored, for what the protection learns from it (keys): true
	// when that changed the keys it opens or checks mail with.
	Learn(ctx context.Context, account model.Account, opened model.OpenedMessage, folder model.FolderKind) bool
}

// InlineProtection is a protection that can also make a message ready as an ordinary message
// whose text and files are each protected (OpenPGP's inline form), for a server that cannot take
// the protected MIME in one piece (Graph past its one request).
type InlineProtection interface {
	// ProtectInline is the message as it goes inline: its text and files protected, its headers
	// those the wire may show. An error (a *model.KeyMissingError among them) leaves it unsent.
	ProtectInline(ctx context.Context, account model.Account, r Request) (mime.Outgoing, error)
}

// Protections are the protections a build carries, in the order asked. The zero value, and nil,
// carry none: the open build's.
type Protections struct {
	list []Protection
	// learned counts the messages that taught a protection a key: a message read whole before is
	// opened again at its next read (openedCache).
	learned atomic.Uint64
}

// NewProtections is a registry of list; of two with one id, the first counts.
func NewProtections(list ...Protection) *Protections {
	p := &Protections{}
	for _, x := range list {
		if x != nil && !slices.ContainsFunc(p.list, func(y Protection) bool { return y.ID() == x.ID() }) {
			p.list = append(p.list, x)
		}
	}
	return p
}

func (p *Protections) all() []Protection {
	if p == nil {
		return nil
	}
	return p.list
}

// Get is the protection with the id.
func (p *Protections) Get(id model.ProtectionID) (Protection, bool) {
	for _, x := range p.all() {
		if x.ID() == id {
			return x, true
		}
	}
	return nil, false
}

// Open is the stored message as the owner reads it: opened by the first protection that opens it,
// else as it stands.
func (p *Protections) Open(ctx context.Context, account model.Account, raw []byte) model.OpenedMessage {
	for _, x := range p.all() {
		if !x.Opens(raw) {
			continue
		}
		if opened, err := x.Open(ctx, account, raw); err == nil {
			return opened
		}
		break
	}
	return model.OpenedMessage{Content: raw}
}

// forAccount are the protections in the order they write from the account: the highest ranked
// first (the first of equals), then those not set up for it, as registered.
func (p *Protections) forAccount(ctx context.Context, account model.Account, sender string) []Protection {
	type entry struct {
		p    Protection
		rank int
		set  bool
	}
	list := make([]entry, 0, len(p.all()))
	for _, x := range p.all() {
		rank, set := x.Rank(ctx, account, sender)
		list = append(list, entry{x, rank, set})
	}
	slices.SortStableFunc(list, func(a, b entry) int {
		switch {
		case a.set != b.set:
			if a.set {
				return -1
			}
			return 1
		case a.rank != b.rank:
			return b.rank - a.rank
		}
		return 0
	})
	out := make([]Protection, 0, len(list))
	for _, e := range list {
		out = append(out, e.p)
	}
	return out
}

// Requirement is the answer of the protection that writes from the account; one that lacks some
// recipients' keys gives way to the next that serves the account and has them. Every one lacking
// keys is the first one's *model.KeyMissingError; ErrProtectionUnavailable when none serves.
func (p *Protections) Requirement(ctx context.Context, account model.Account, sender string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error) {
	var firstMissing error
	for _, x := range p.forAccount(ctx, account, sender) {
		r, err := x.Requirement(ctx, account, sender, kind, recipients)
		var missing *model.KeyMissingError
		switch {
		case errors.Is(err, model.ErrProtectionUnavailable):
			continue
		case errors.As(err, &missing):
			if firstMissing == nil {
				firstMissing = err
			}
			continue
		}
		return r, err
	}
	if firstMissing != nil {
		return model.ProtectionRequirement{}, firstMissing
	}
	return model.ProtectionRequirement{}, model.ErrProtectionUnavailable
}

// Defaults are the defaults of the protection that writes from the account, the highest ranked
// one that is on for it; false when none is.
func (p *Protections) Defaults(ctx context.Context, account model.Account, sender string, recipients []string, encryptedOriginal bool) (writing.Defaults, bool) {
	for _, x := range p.forAccount(ctx, account, sender) {
		if _, set := x.Rank(ctx, account, sender); !set {
			break
		}
		if d, on := x.Defaults(ctx, account, sender, recipients, encryptedOriginal); on {
			return d, true
		}
	}
	return writing.Defaults{}, false
}

// headers are what every protection adds to every message sent from the account.
func (p *Protections) headers(ctx context.Context, account model.Account, sender string) []mime.Header {
	var out []mime.Header
	for _, x := range p.all() {
		out = append(out, x.Headers(ctx, account, sender)...)
	}
	return out
}

// learn tells every protection of a message just stored.
func (p *Protections) learn(ctx context.Context, account model.Account, opened model.OpenedMessage, folder model.FolderKind) {
	taught := false
	for _, x := range p.all() {
		taught = x.Learn(ctx, account, opened, folder) || taught
	}
	if taught {
		p.learned.Add(1)
	}
}

// keysLearned is how many messages have taught a protection a key: it changes when one does.
func (p *Protections) keysLearned() uint64 {
	if p == nil {
		return 0
	}
	return p.learned.Load()
}

// bodyFacts is what the store keeps of a whole message beside its bytes, read as the owner reads
// it: its words for search, whether it has attachments, is an invitation, came protected and was
// opened, and its preview. A protected message not opened is indexed by its outer headers alone.
func (p *Protections) bodyFacts(ctx context.Context, account model.Account, raw []byte) (store.BodyFacts, model.OpenedMessage) {
	opened := p.Open(ctx, account, raw)
	protected := false
	if opened.Facts != nil {
		protected = opened.Facts.Decryption != model.NotEncrypted
	} else {
		protected = mime.IsEncryptedShape(opened.Content)
	}
	decrypted := opened.Facts != nil && opened.Facts.Decryption == model.Decrypted
	m, err := mime.Parse(opened.Content, mime.DefaultLimits())
	if err != nil {
		return store.BodyFacts{Protected: protected}, opened
	}
	facts := store.BodyFacts{Read: true, Protected: protected, Decrypted: decrypted, IsInvitation: m.Invitation}
	if protected && !decrypted {
		// Closed, its outer parts say nothing: the encrypted blob is no file, and no words.
		return facts, opened
	}
	text := m.TextBody
	if !m.HasText && m.HasHTML {
		text = mime.Text(prefix(m.HTMLBody, maxIndexHTML))
	}
	facts.IndexText = prefix(text, maxIndexText)
	facts.HasAttachment = slices.ContainsFunc(m.Attachments, mime.Attachment.IsFile)
	switch {
	case decrypted:
		facts.Subject, facts.Preview = m.Subject, mime.Preview(m, previewChars)
	case account.MailVia != model.MailViaGraph:
		// The sync made the preview from the body's start; Graph gave its own, which stays.
		facts.Preview, facts.RefreshPreview = mime.Preview(m, previewChars), true
	}
	return facts, opened
}

// bodyFactsOf is bodyFacts as a factsOf.
func (p *Protections) bodyFactsOf(ctx context.Context, account model.Account, _ model.MessageRow, raw []byte) (store.BodyFacts, model.OpenedMessage) {
	return p.bodyFacts(ctx, account, raw)
}

// keepBody keeps raw as the message's body with what reading it found, and answers it as read.
func (p *Protections) keepBody(ctx context.Context, st *store.Store, account model.Account, id model.MessageID, raw []byte) (model.OpenedMessage, error) {
	facts, opened := p.bodyFacts(ctx, account, raw)
	return opened, st.SetBody(ctx, id, raw, facts)
}
