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

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// errStopped ends a run at once: the test hook standing for a daemon that stops.
var errStopped = errors.New("mail: stopped")

var errDraftUnreadable = &SyncError{Kind: KindStore, Detail: DetailDraftUnreadable}

// send submits the draft, made ready as it asks (plain, or through its protection). Once the
// server has taken the message (its 250 for every submission) the send is settled at once: the
// draft becomes the owner's copy in Sent and filing it is queued as its own step, so nothing is
// ever sent twice and the copy is not lost to a drop. A refusal for good settles it too: the
// draft stays, marked with why, and the owner hears of it.
func (r *runner) send(draftID model.MessageID, p store.PendingAction) (bool, error) {
	st := r.s.store
	row, ok, err := r.row(draftID)
	if err != nil {
		return false, err
	}
	// Only a draft goes: one sent already, moved away or deleted is no send any more.
	if in, held := r.folderByID(row.Folder); !ok || !held || in.Kind != model.FolderDrafts {
		r.unsent = true
		return true, nil
	}
	raw, err := st.Body(r.ctx, draftID)
	if errors.Is(err, store.ErrSealedLost) {
		return false, errDraftUnreadable
	}
	if err != nil {
		return true, storeErr(err)
	}
	// No body here: nothing to send, keep or file, and never counted as done.
	if raw == nil {
		return false, errDraftUnreadable
	}
	if mime.IsEncryptedShape(raw) {
		// The server's copy, kept encrypted to the owner (fetched again when this device's was
		// lost): opened as the editor opens it, and never sent as its ciphertext.
		if raw = r.s.protections.Open(r.ctx, r.account, raw).Content; mime.IsEncryptedShape(raw) {
			return false, errDraftUnreadable
		}
	}
	draft, err := mime.Parse(raw, mime.DefaultLimits())
	if err != nil {
		return false, errDraftUnreadable
	}
	sender, ok := r.sender(draft)
	if !ok {
		if err := st.RefuseSend(r.ctx, p.ID, draftID, model.SenderUnknown); err != nil {
			return false, storeErr(err)
		}
		r.sendCode = refusalCodes[model.SenderUnknown]
		return true, nil
	}
	messageID, err := r.messageID(draft, row, sender)
	if err != nil {
		return false, err
	}
	m := r.outgoingMessage(draft, messageID, sender)
	ready, plain, inline, refusal, err := r.prepare(m, draftID)
	if err != nil {
		return false, err
	}
	if refusal != "" {
		if err := st.RefuseSend(r.ctx, p.ID, draftID, refusal); err != nil {
			return false, storeErr(err)
		}
		r.sendCode = refusalCodes[refusal]
		return true, nil
	}
	submit, err := r.ops.submitter(outbound{Draft: draftID, Sender: sender, Message: m, Ready: ready, Plain: plain, Inline: inline, Pending: p})
	if err != nil {
		return false, err
	}
	// One submission at a time, each recorded (by its addresses, on the draft) once the server has
	// taken it, so a send tried again, after a drop, a stop or a refusal, goes only to the rest:
	// nothing reaches an address twice.
	for _, sub := range ready.Submissions {
		taken, err := st.SubmittedTo(r.ctx, draftID)
		if err != nil {
			return false, storeErr(err)
		}
		if len(sub.Recipients) > 0 && !slices.ContainsFunc(sub.Recipients, func(a string) bool { return !taken[strings.ToLower(a)] }) {
			continue
		}
		// A syncer that was replaced leaves the message to the one that replaced it.
		if !r.mayContinue() {
			r.stopped = true
			return false, nil
		}
		// The addresses taken already (an earlier transaction's, a run before) are never sent to again.
		sub.Recipients = slices.DeleteFunc(slices.Clone(sub.Recipients), func(a string) bool { return taken[strings.ToLower(a)] })
		refusal, err := submit(sub)
		if delivered := smtp.DeliveredTo(err); len(delivered) > 0 {
			// Taken before the send failed: recorded as a whole submission is, so a send tried again
			// goes only to the rest.
			if err := st.AddSubmitted(context.WithoutCancel(r.ctx), draftID, delivered); err != nil {
				return false, storeErr(err)
			}
		}
		if errors.Is(err, errSendWaits) {
			r.waiting = true
			return false, nil
		}
		if errors.Is(err, ErrNeedsSignIn) || errors.Is(err, ErrCancelled) {
			return false, err
		}
		if err != nil {
			if refusal == "" {
				return false, err
			}
			if err := st.RefuseSend(r.ctx, p.ID, draftID, refusal); err != nil {
				return false, storeErr(err)
			}
			if r.refusedSend == nil {
				r.refusedSend = err
			}
			r.sendCode = asSync(err).Code()
			return true, nil
		}
		if hook := r.s.afterTaken; hook != nil {
			hook()
		}
		// Taken is taken: what records it outlives a stop asked for meanwhile, or the next run
		// would send it again.
		if err := st.AddSubmitted(context.WithoutCancel(r.ctx), draftID, sub.Recipients); err != nil {
			return false, storeErr(err)
		}
		if hook := r.s.afterSubmission; hook != nil {
			if err := hook(); err != nil {
				return false, fmt.Errorf("%w: %w", errStopped, err)
			}
		}
	}
	// Sent: never again. The rest is fileSent, queued in the same step.
	settled := context.WithoutCancel(r.ctx)
	if _, err := st.SettleSend(settled, p.ID, draftID, ready.OwnCopy, r.now, mime.IsEncryptedShape(ready.OwnCopy)); err != nil {
		return false, storeErr(err)
	}
	r.s.tell(Change{Folder: row.Folder, Removed: []model.MessageID{draftID}})
	if copied, err := st.Message(settled, draftID); err == nil {
		r.s.tell(Change{Folder: copied.Folder, Added: []model.MessageID{draftID}})
	}
	return true, nil
}

// refusalCodes are the journal's codes of a send refused before it went to the server.
var refusalCodes = map[model.SendRefusal]string{
	model.ProtectionUnavailable: "send.protection_unavailable",
	model.ProtectionKeyMissing:  "send.protection_key_missing",
	model.SenderUnknown:         "send.sender_unknown",
}

// sender is the account's address the draft goes out from, with the name it goes out under (the
// account's when the address has none of its own): its From's, the account's own for a draft
// without one; false when its From is not an address the account sends from.
func (r *runner) sender(draft mime.Message) (model.SenderAddress, bool) {
	email := r.account.Email
	if len(draft.From) > 0 {
		email = draft.From[0].Email
	}
	s, ok := r.account.Sender(email)
	if !ok {
		return model.SenderAddress{}, false
	}
	if strings.TrimSpace(s.Name) == "" {
		s.Name = r.account.DisplayName
	}
	return s, true
}

// prepare makes the message ready as the draft's requirement asks: as written (no requirement, a
// signature whose protection is not here, or plain chosen for these very recipients; plain), or
// through the protection asked for. A protection that is not here or makes nothing, or a plain
// choice made for other recipients, refuses it; so does a protection lacking a recipient's key.
// A protected message also comes with a way to make it inline when its protection has one.
func (r *runner) prepare(m mime.Outgoing, draft model.MessageID) (Sealed, bool, func() (mime.Outgoing, error), model.SendRefusal, error) {
	req, err := r.s.store.Protection(r.ctx, draft)
	if err != nil {
		return Sealed{}, false, nil, "", storeErr(err)
	}
	plain := true
	if req != nil {
		// Plain chosen for some recipients holds for them alone, signed or not.
		if req.PlainChosen && !slices.Equal(req.Recipients, model.RecipientSet(modelAddresses(m.To), modelAddresses(m.Cc), modelAddresses(m.Bcc))) {
			return Sealed{}, false, nil, model.ProtectionUnavailable, nil
		}
		_, here := r.s.protections.Get(req.Protection)
		switch {
		case req.Kind == model.ProtectSign:
			// A signature hides nothing: without its protection the message goes as written.
			plain = !here
		default:
			plain = req.PlainChosen
		}
	}
	if plain {
		out, err := outgoing(m)
		if err != nil {
			return Sealed{}, false, nil, "", err
		}
		return Sealed{Submissions: []Submission{{Wire: out.wire, Recipients: out.recipients}}, OwnCopy: out.ownCopy}, true, nil, "", nil
	}
	p, ok := r.s.protections.Get(req.Protection)
	if !ok {
		return Sealed{}, false, nil, model.ProtectionUnavailable, nil
	}
	sealed, err := p.Protect(r.ctx, r.account, Request{Message: m, Requirement: *req})
	switch {
	case r.ctx.Err() != nil:
		return Sealed{}, false, nil, "", ErrCancelled
	case errors.Is(err, model.ErrKeyMissing):
		return Sealed{}, false, nil, model.ProtectionKeyMissing, nil
	case err != nil, len(sealed.Submissions) == 0:
		// Nothing to send is no send.
		return Sealed{}, false, nil, model.ProtectionUnavailable, nil
	}
	var inline func() (mime.Outgoing, error)
	if ip, ok := p.(InlineProtection); ok {
		request := Request{Message: m, Requirement: *req}
		inline = func() (mime.Outgoing, error) { return ip.ProtectInline(r.ctx, r.account, request) }
	}
	return sealed, false, inline, "", nil
}

// sendRefusal is a refusal for good (a 5xx, a recipient that is no address); false for anything
// worth trying again (a 4xx, the network, signing in).
func sendRefusal(err error) (model.SendRefusal, bool) {
	var se *smtp.Error
	if !errors.As(err, &se) {
		return "", false
	}
	permanent := se.Code >= 500 && se.Code < 600
	switch {
	case se.Kind == smtp.KindRecipientRejected && permanent:
		return model.RecipientRefused, true
	case se.Kind == smtp.KindRejected && permanent:
		return model.MessageRefused, true
	case se.Kind == smtp.KindNoRecipients, se.Kind == smtp.KindInvalidRecipient:
		return model.InvalidRecipient, true
	case se.Kind == smtp.KindSMTPUTF8NotOffered:
		return model.AddressNeedsSMTPUTF8, true
	}
	return "", false
}

// messageID is the draft's Message-ID. One is made for a draft without (or with one the writer
// cannot carry) and kept on its row and in its body before the first try, so a second try sends
// the same message.
func (r *runner) messageID(draft mime.Message, row model.MessageRow, sender model.SenderAddress) (string, error) {
	own := draft.MessageID
	if own == "" {
		own = row.MessageIDHeader
	}
	if own != "" && mime.CanWriteMessageID(own) {
		return own, nil
	}
	minted := mime.NewMessageID(sender.Email)
	calendar, attachments := calendarAndAttachments(draft)
	from := mime.Address{Name: sender.Name, Email: sender.Email}
	date := draft.Date
	if date.IsZero() {
		date = r.now
	}
	body, err := mime.Write(mime.Outgoing{
		From: from, To: draft.To, Cc: draft.Cc, Bcc: draft.Bcc, Subject: draft.Subject, TextBody: draft.TextBody,
		HTMLBody: html(draft), Attachments: attachments, InReplyTo: first(draft.InReplyTo), References: draft.References,
		Date: date, MessageID: minted, Calendar: calendar,
	}, true)
	if err != nil {
		return "", errDraftUnreadable
	}
	row.MessageIDHeader = minted
	if _, err := r.s.store.UpsertMessages(r.ctx, row.Folder, []model.MessageRow{row}); err != nil {
		return "", storeErr(err)
	}
	if _, err := r.s.protections.keepBody(r.ctx, r.s.store, r.account, row.ID, body); err != nil {
		return "", storeErr(err)
	}
	return minted, nil
}

func html(m mime.Message) string {
	if !m.HasHTML {
		return ""
	}
	return m.HTMLBody
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// calendarAndAttachments: a reply draft written with a calendar part (text and an iTIP REPLY, no
// HTML) keeps it as that part, and the reader's copy of it among the attachments is left out so
// it is not sent twice. Any other calendar file stays an ordinary attachment.
func calendarAndAttachments(draft mime.Message) (*mime.CalendarPart, []mime.Attachment) {
	if draft.Calendar == nil || draft.Calendar.Method != "REPLY" || draft.HasHTML {
		return nil, draft.Attachments
	}
	attachments := slices.Clone(draft.Attachments)
	if i := slices.IndexFunc(attachments, func(a mime.Attachment) bool {
		return a.MIMEType == "text/calendar" && bytes.Equal(a.Data, draft.Calendar.Data)
	}); i >= 0 {
		attachments = slices.Delete(attachments, i, i+1)
	}
	return draft.Calendar, attachments
}

// outgoingMessage is the draft rewritten for sending, dated now and from the sender, with the
// headers the protections add to every message from it.
func (r *runner) outgoingMessage(draft mime.Message, messageID string, sender model.SenderAddress) mime.Outgoing {
	calendar, attachments := calendarAndAttachments(draft)
	return mime.Outgoing{
		From: mime.Address{Name: sender.Name, Email: sender.Email}, To: draft.To, Cc: draft.Cc,
		Bcc: draft.Bcc, Subject: draft.Subject, TextBody: draft.TextBody, HTMLBody: html(draft),
		Attachments: attachments, InReplyTo: first(draft.InReplyTo), References: draft.References, Date: r.now,
		MessageID: messageID, Calendar: calendar, ExtraHeaders: r.s.protections.headers(r.ctx, r.account, sender.Email),
	}
}

// prepared is the message written for sending: as the recipients get it (no Bcc), as the owner
// keeps it in Sent (with Bcc), and who gets it.
type prepared struct {
	wire, ownCopy []byte
	recipients    []string
}

func outgoing(m mime.Outgoing) (prepared, error) {
	wire, err := mime.Write(m, false)
	if err != nil {
		return prepared{}, errDraftUnreadable
	}
	own, err := mime.Write(m, true)
	if err != nil {
		return prepared{}, errDraftUnreadable
	}
	seen := map[string]bool{}
	var recipients []string
	for _, list := range [][]mime.Address{m.To, m.Cc, m.Bcc} {
		for _, a := range list {
			if key := strings.ToLower(a.Email); !seen[key] {
				seen[key] = true
				recipients = append(recipients, a.Email)
			}
		}
	}
	return prepared{wire: wire, ownCopy: own, recipients: recipients}, nil
}

// fileSent files the owner's copy of a sent message in the server's Sent, once, and takes the
// draft it was sent from off the server. Sent it is even when the row has been moved since: the
// move, queued later, then takes the copy from there.
func (r *runner) fileSent(id model.MessageID, p store.PendingAction) (bool, error) {
	row, ok, err := r.row(id)
	if err != nil || !ok {
		return true, err
	}
	raw, err := r.s.store.Body(r.ctx, id)
	if errors.Is(err, store.ErrSealedLost) {
		return false, errDraftUnreadable
	}
	if err != nil {
		return true, storeErr(err)
	}
	// No body here: nothing to send, keep or file, and never counted as done.
	if raw == nil {
		return false, errDraftUnreadable
	}
	sent, ok := r.folderOfKind(model.FolderSent)
	if !ok {
		return true, nil
	}
	return r.ops.fileSent(p, row, raw, sent)
}

// saveDraft stores the draft in Drafts and removes every copy saved before: the one the row holds,
// and any left by a save whose connection dropped between the two steps (found by Message-ID).
func (r *runner) saveDraft(id model.MessageID, p store.PendingAction) (bool, error) {
	row, ok, err := r.row(id)
	if err != nil || !ok {
		return true, err
	}
	raw, err := r.s.store.Body(r.ctx, id)
	if errors.Is(err, store.ErrSealedLost) {
		return false, errDraftUnreadable
	}
	if err != nil {
		return true, storeErr(err)
	}
	// No body here: nothing to send, keep or file, and never counted as done.
	if raw == nil {
		return false, errDraftUnreadable
	}
	drafts, ok := r.folderOfKind(model.FolderDrafts)
	if !ok {
		return true, nil
	}
	// Deleted or sent since it was queued: no longer a draft to keep.
	if in, ok := r.folderByID(row.Folder); !ok || in.Kind != model.FolderDrafts {
		return true, nil
	}
	kept, form, err := r.keptForm(raw, id, p)
	if err != nil || form != keepBytes {
		return form == keepDone, err
	}
	return true, r.ops.appendDraft(row, drafts, raw, kept)
}

// markKeptProtected marks the draft's row when the server holds it protected (kept is not raw, as
// written), so the server's outer headers never overwrite what it was written with.
func (r *runner) markKeptProtected(id model.MessageID, raw, kept []byte) error {
	if !bytes.Equal(kept, raw) && mime.IsEncryptedShape(kept) {
		return storeErr(r.s.store.MarkProtected(r.ctx, id))
	}
	return nil
}

// keptForm is what a draft's save keeps on the server.
type keptForm int

const (
	// keepBytes: the bytes given.
	keepBytes keptForm = iota
	// keepDone: nothing; a later action of the draft takes over.
	keepDone
	// keepWaiting: not yet; tried again on a later run.
	keepWaiting
)

// keptForm is the draft as the server keeps it. One that asks to be hidden is kept as its
// protection makes it, while the body here stays as written. One the protection cannot make (or
// that is not in this build) never goes there in the clear: a later save, send, move or delete
// of it takes over, else it waits for a later run, quietly (never counted as a miss nor given
// up; the draft's later actions wait with it).
func (r *runner) keptForm(raw []byte, id model.MessageID, p store.PendingAction) ([]byte, keptForm, error) {
	req, err := r.s.store.Protection(r.ctx, id)
	if err != nil {
		return nil, 0, storeErr(err)
	}
	if req == nil || !req.Kind.Encrypts() {
		return raw, keepBytes, nil
	}
	if prot, ok := r.s.protections.Get(req.Protection); ok {
		if kept, ok := prot.ProtectDraft(r.ctx, r.account, raw); ok {
			return kept, keepBytes, nil
		}
	}
	if req.PlainChosen {
		return raw, keepBytes, nil
	}
	superseded := slices.ContainsFunc(r.queue, func(later store.PendingAction) bool {
		switch later.Action.Kind {
		case model.ActionSaveDraft, model.ActionSend, model.ActionDelete, model.ActionMove, model.ActionMoveTo:
			return later.ID > p.ID && later.Action.Target() == id
		}
		return false
	})
	if superseded {
		return nil, keepDone, nil
	}
	r.waiting = true
	return nil, keepWaiting, nil
}
