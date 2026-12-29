// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// The refusals of a send over Graph made before anything is sent.
var (
	errSeveralSubmissions = &SyncError{Kind: KindGraph, Detail: DetailSeveralSubmissions}
	errProtectedTooLarge  = &SyncError{Kind: KindGraph, Detail: DetailProtectedTooLarge}
	// errProtectionKeyMissing is an inline form a recipient's key is missing for.
	errProtectionKeyMissing = &SyncError{Kind: KindGraph, Detail: DetailProtectionKeyMissing}
	// errMaybeSent is a send whose answer was lost, sent by sendMail or as a draft Graph no longer
	// has, never found in the Outbox or Sent Items within lostSendLimit.
	errMaybeSent = &SyncError{Kind: KindGraph, Detail: DetailMaybeSent}
	// errSubmissionOff and errSubmissionNotGranted are a message only SMTP submission can carry
	// that it cannot: SMTP sign-in off for the mailbox, or never consented to.
	errSubmissionOff        = &SyncError{Kind: KindGraph, Detail: DetailSubmissionOff}
	errSubmissionNotGranted = &SyncError{Kind: KindGraph, Detail: DetailSubmissionNotGranted}
)

// errDraftGone is a lost send's draft Graph no longer has: sent (a sent draft takes another id),
// or deleted elsewhere.
var errDraftGone = errors.New("mail: the draft of a send whose answer was lost is gone")

// graphMailboxCodes are Graph's codes, in lower case, for a 403 that refuses the mailbox's mail
// (consent, or an organization's block), not one message.
var graphMailboxCodes = map[string]bool{"erroraccessdenied": true, "accessdenied": true,
	"authorization_requestdenied": true}

// graphRecipientCodes are Graph's error codes for a recipient it will not send to.
var graphRecipientCodes = map[string]bool{"ErrorInvalidRecipients": true, "ErrorRecipientNotFound": true}

// graphOps is serverOps over Graph. A message is found on Graph by the Graph id its row has, else
// the one it had when its change was queued, else by its Message-ID in the folder it was in. A call
// that makes something (a send, a draft, a folder) looks first for what an earlier try whose
// answer was lost may have made, so nothing is made twice; a 429 or 503 made nothing, and is
// simply tried again.
type graphOps struct {
	r *runner
	s *GraphSyncer
	c *graph.Client

	// listed is Graph's folder list as last read in this run, nil until read or after a change.
	listed []listedFolder
}

func newGraphOps(r *runner, s *GraphSyncer, c *graph.Client) *graphOps {
	return &graphOps{r: r, s: s, c: c}
}

// err is a Graph call's error as the runner reads it: a 401 after the one renewal is a sign-in
// again, never a refusal for good.
func (o *graphOps) err(err error) error {
	if errors.Is(err, graph.ErrUnauthorized) {
		return &SyncError{Kind: KindNeedsSignIn, Err: err}
	}
	return o.s.mailErr(o.r.ctx, err)
}

// bracketed is a Message-ID as Graph's internetMessageId has it: in angle brackets.
func bracketed(id string) string {
	return "<" + strings.TrimSuffix(strings.TrimPrefix(id, "<"), ">") + ">"
}

// message is the message's Graph id; false when Graph has no message of it.
func (o *graphOps) message(p store.PendingAction, id model.MessageID) (string, bool, error) {
	r := o.r
	gid, ok, err := r.s.store.GraphIDOf(r.ctx, id)
	if err != nil {
		return "", false, storeErr(err)
	}
	if ok {
		return gid, true, nil
	}
	if p.SourceGraph != "" {
		return p.SourceGraph, true, nil
	}
	// Never numbered from Graph here (a draft saved by an answer lost): its Message-ID tells.
	row, held, err := r.row(id)
	if err != nil || !held || row.MessageIDHeader == "" {
		return "", false, err
	}
	folder, ok := r.folderByID(p.SourceFolder)
	if !ok {
		return "", false, nil
	}
	fgid, ok, err := o.folderID(folder)
	if err != nil || !ok {
		return "", false, err
	}
	found, err := o.c.MailWithMessageID(r.ctx, fgid, bracketed(row.MessageIDHeader))
	if err != nil {
		return "", false, o.err(err)
	}
	if len(found) == 0 {
		return "", false, nil
	}
	return found[0], true, nil
}

func (o *graphOps) setFlag(p store.PendingAction, id model.MessageID, kind model.ActionKind, on bool) (bool, error) {
	gid, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil, err
	}
	if kind == model.ActionSetFlagged {
		err = o.c.SetFlagged(o.r.ctx, gid, on)
	} else {
		err = o.c.SetRead(o.r.ctx, gid, on)
	}
	return o.done(err)
}

// done is a change's answer: a message Graph no longer has is done with.
func (o *graphOps) done(err error) (bool, error) {
	if err == nil || errors.Is(err, graph.ErrNotFound) {
		return true, nil
	}
	return false, o.err(err)
}

// reportTryGap is how far apart a report's failed tries are counted, however often the queue runs.
const reportTryGap = 10 * time.Minute

// reportTries is how many counted tries a report Graph keeps failing for a passing reason holds
// its move back: the first and a day's more reportTryGap apart. After them the message moves
// without it.
const reportTries = int(24*time.Hour/reportTryGap) + 1

// reportActions are Graph's ReportAction for each report.
var reportActions = map[model.Report]string{
	model.ReportJunk: "junk", model.ReportPhishing: "phish", model.ReportNotJunk: "notJunk",
}

// report tells Microsoft the owner's report. A refusal for good (the tenant forbids it, a request
// Graph will not take) leaves the move to go ahead; what may work later (a throttle, a 5xx) holds
// the move back and is retried with it, for reportTries counted tries (attempts so far, counted
// reportTryGap apart: a day), and then the move goes without it.
func (o *graphOps) report(gid string, r model.Report, attempts int) error {
	err := o.c.ReportMessage(o.r.ctx, gid, reportActions[r])
	if err == nil {
		return nil
	}
	var ge *graph.Error
	if errors.As(err, &ge) && ge.Kind != graph.KindToken && ge.Kind != graph.KindUnauthorized &&
		(!failure.Of(ge).Retryable() || attempts >= o.r.s.reportTryLimit()) {
		return nil
	}
	return o.err(err)
}

// transfer moves the message; its row follows with its Graph id and a uid in the folder.
func (o *graphOps) transfer(p store.PendingAction, id model.MessageID, to model.Folder) (bool, error) {
	r := o.r
	dest, err := o.ensureFolder(to, 0)
	if err != nil {
		return false, destinationFailed(err)
	}
	gid, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil, err
	}
	if p.Action.Report != "" {
		if err := o.report(gid, p.Action.Report, p.Attempts); err != nil {
			return false, err
		}
	}
	if p.SourceFolder == to.ID {
		return true, nil // only the report: the message is where it goes
	}
	moved, err := o.c.MoveMessage(r.ctx, gid, dest)
	if err != nil {
		return o.done(err)
	}
	row, held, err := r.row(id)
	if err != nil || !held {
		return true, err
	}
	if err := r.s.store.SetGraphMessage(r.ctx, id, to.ID, moved, ""); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
		return false, storeErr(err)
	}
	// Settle only a row still waiting in that folder, and only by the last move queued: a later one
	// has it elsewhere, or brings it back here.
	if row.Folder == to.ID && row.UID == 0 && !r.movedLater(p, id) {
		uid, err := r.s.store.NextGraphUID(r.ctx, to.ID)
		if err != nil {
			return false, storeErr(err)
		}
		if err := r.s.settleMove(r.ctx, id, to.ID, uid); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (o *graphOps) remove(p store.PendingAction, id model.MessageID) (bool, error) {
	gid, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil, err
	}
	return o.done(o.c.DeleteMessage(o.r.ctx, gid))
}

// answerLostWait is how long a send whose answer was lost waits before it is tried again. Graph
// sends asynchronously: a message it took passes the Outbox before its copy is in Sent Items, so
// one that went shows in either within this while.
const answerLostWait = 2 * time.Minute

// errSendWaits is a send whose answer was lost, waiting out answerLostWait before it is tried
// again (quietly: no failure counted).
var errSendWaits = errors.New("mail: a send whose answer was lost waits")

// lostSendLimit is how long a send whose answer was lost (sent by sendMail, or as a draft Graph
// no longer has) is looked for in the Outbox and Sent Items before it is refused as maybe sent: it
// is never sent a second time.
const lostSendLimit = time.Hour

// submitter sends a message's one submission by sendMail: a plain one as the owner's copy (Graph
// takes the recipients from its headers, Bcc too), a protected one as its wire with a Bcc header
// for the recipients To and Cc do not name. Past Graph's MIME limit a plain message goes as a
// draft made as JSON, then sent; a protected one goes so in its protection's inline form
// (InlineProtection), else by SMTP submission where the account has it (submit). A protection that makes several
// submissions is refused: Graph's documentation does not say a draft made from MIME keeps its
// body when its recipients are changed. A send in the Outbox or Sent Items already (by its
// Message-ID) is not sent again. One whose answer was lost, or that failed in a way Graph may
// have taken it first (graph.MayHaveBeenDone), is noted so with the queued send, stamped with the
// clock at that moment, and is looked at again only answerLostWait later. One sent by sendMail is
// never sent again: Graph may file its copy later still. It is looked for each time, until
// lostSendLimit after its first loss, when it is refused as maybe sent for the owner to decide. So
// is one sent as a draft that went missing meanwhile (taken as sent); one whose draft Graph still
// has sends that draft again, and never anything else (no sendMail, whatever its size now).
func (o *graphOps) submitter(out outbound) (func(Submission) (model.SendRefusal, error), error) {
	ctx := o.r.ctx
	return func(sub Submission) (model.SendRefusal, error) {
		if len(out.Ready.Submissions) > 1 {
			return model.ProtectedBcc, errSeveralSubmissions
		}
		if out.Message.MessageID != "" {
			gone, err := o.sentAlready(out.Message.MessageID)
			if err != nil || gone {
				return "", err
			}
		}
		if lost := out.Pending.AnswerLost; !lost.IsZero() {
			if since := o.s.now().Sub(lost); since >= 0 && since < answerLostWait {
				return "", errSendWaits
			}
			if out.Pending.LostMailSend {
				return o.awaitCopy(out.Pending)
			}
		}
		data := out.Ready.OwnCopy
		if !out.Plain {
			data = withBcc(sub.Wire, sub.Recipients, out.Message)
		}
		draft, asDraft := "", false
		var err error
		if out.Pending.LostDraft == "" {
			// What a lost try's draft making left goes first, as sendParts would have it go.
			if err := o.dropLeftDrafts(out); err != nil {
				return "", o.err(err)
			}
			err = o.c.SendMIME(ctx, data)
		}
		if out.Pending.LostDraft != "" || errors.Is(err, graph.ErrTooLargeForMIME) {
			parts := out
			if !out.Plain && out.Pending.LostDraft == "" {
				// A protected message goes inline, its text and files each protected, when its
				// protection can make it so; else it can't go.
				if out.Inline == nil {
					return o.submit(out, sub)
				}
				inline, ierr := out.Inline()
				switch {
				case ctx.Err() != nil:
					return "", ErrCancelled
				case errors.Is(ierr, model.ErrKeyMissing):
					return model.ProtectionKeyMissing, errProtectionKeyMissing
				case ierr != nil:
					return model.ProtectedTooLarge, errProtectedTooLarge
				}
				// The same Message-ID, by which a lost try's draft or copy is found.
				inline.MessageID = out.Message.MessageID
				parts.Message = inline
			}
			asDraft = true
			draft, err = o.sendParts(parts)
		}
		if err == nil {
			return "", nil
		}
		if errors.Is(err, errDraftGone) {
			return o.awaitCopy(out.Pending)
		}
		if graph.MayHaveBeenDone(err) {
			// It may have gone: noted, so it waits and looks again, and is never sent again by
			// sendMail.
			if err := o.noteLost(out.Pending.ID, draft, !asDraft); err != nil {
				return "", err
			}
		}
		if refusal := refusedForGood(err); refusal != "" {
			// This message's refusal, not the account's: never read as mail blocked.
			return refusal, graphErr(err)
		}
		return "", o.err(err)
	}, nil
}

// exchangeSMTPOff is the enhanced status code Exchange Online refuses an SMTP sign-in with when
// SMTP AUTH is turned off for the mailbox or its organization ("535 5.7.139 Authentication
// unsuccessful, SmtpClientAuthentication is disabled for the Mailbox").
const exchangeSMTPOff = "5.7.139"

// submit sends a protected message too large for Graph, with no inline form (as S/MIME: Exchange
// cannot convert its protected body from an upload session), by SMTP submission to the account's
// SMTP endpoint with its submission token (accounts.ResourceSubmission), its bytes as sealed.
// Exchange files the copy in Sent Items, where sentAlready finds it. An account whose provider
// has no submission refuses it as too large; SMTP sign-in off is SubmissionOff, for the owner to
// turn on; a token never consented to, or refused again after one renewal, SubmissionNotGranted,
// for the owner to sign in again. A submission whose reply to its data was lost is noted lost as
// one by sendMail is: never submitted again, waited for in the Outbox and Sent Items.
func (o *graphOps) submit(out outbound, sub Submission) (model.SendRefusal, error) {
	r := o.r
	at, ok := accounts.Endpoint(r.account.SMTP)
	if !ok {
		return model.ProtectedTooLarge, errProtectedTooLarge
	}
	pause := smtpPause(at, r.account.User)
	if r.s.sendHold.on() || r.smtpPaused(pause) {
		// The sending is held for the owner, or the server asked to come back later: the send
		// waits.
		return "", errSendWaits
	}
	var err error
	for try := range 2 {
		var cred accounts.Credential
		cred, err = r.s.accounts.SubmissionCredential(r.ctx, r.account)
		switch {
		case errors.Is(err, accounts.ErrNoSubmission):
			return model.ProtectedTooLarge, errProtectedTooLarge
		case errors.Is(err, accounts.ErrSubmissionNotGranted):
			return model.SubmissionNotGranted, errSubmissionNotGranted
		case err != nil:
			return "", credentialErr(err)
		}
		err = smtp.Send(r.ctx, at, r.s.accounts.TLS, r.account.User, cred.SMTP(), out.Sender.Email, sub.Recipients, sub.Wire)
		r.noteSMTPAnswer(pause, err)
		var se *smtp.Error
		if !errors.As(err, &se) || se.Kind != smtp.KindAuthenticationFailed {
			break
		}
		if se.Status == exchangeSMTPOff {
			return model.SubmissionOff, errSubmissionOff
		}
		// A token refused: dropped and renewed once; refused again, it is not one the server takes.
		if try > 0 || !o.invalidateSubmission(cred.AccessToken) {
			return model.SubmissionNotGranted, errSubmissionNotGranted
		}
	}
	var se *smtp.Error
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return "", ErrCancelled
	case errors.As(err, &se) && se.MayHaveBeenTaken():
		if err := o.noteLost(out.Pending.ID, "", true); err != nil {
			return "", err
		}
	}
	if refusal, final := sendRefusal(err); final {
		return refusal, smtpErr(err)
	}
	return "", &SyncError{Kind: KindGraph, Detail: DetailSubmissionFailed, Err: err}
}

// invalidateSubmission tells the account's provider the server refused its submission token;
// whether a renewed one is worth a try.
func (o *graphOps) invalidateSubmission(token model.Secret) bool {
	p, ok := o.r.s.accounts.Providers.Provider(o.r.account.Provider)
	if !ok {
		return false
	}
	inv, ok := p.Tokens().(invalidator)
	return ok && inv.Invalidate(o.r.account.ID, accounts.ResourceSubmission, token)
}

// refusedForGood is the refusal a send's failure is for good; "" for none. A 403 is this
// message's refusal unless its code is one of the mailbox's (graphMailboxCodes) or it has none:
// those are the mailbox's mail, read by mailErr.
func refusedForGood(err error) model.SendRefusal {
	var ge *graph.Error
	if errors.As(err, &ge) {
		switch {
		case ge.Code == "ErrorMessageSizeExceeded":
			return model.MessageRefused
		case graphRecipientCodes[ge.Code]:
			return model.RecipientRefused
		case ge.Kind == graph.KindForbidden && ge.Code == "ErrorSendAsDenied":
			return model.SenderUnknown
		case ge.Kind == graph.KindForbidden && ge.Code != "" && !graphMailboxCodes[strings.ToLower(ge.Code)]:
			return model.MessageRefused
		}
	}
	return ""
}

// noteLost notes that a try of the send lost its answer now, sending draft ("" for none), or the
// message itself by sendMail when mailSend.
func (o *graphOps) noteLost(id int64, draft string, mailSend bool) error {
	err := o.r.s.store.NoteAnswerLost(context.WithoutCancel(o.r.ctx), id, o.s.now(), draft, mailSend)
	if err != nil && !errors.Is(err, store.ErrNoSuchAction) {
		return storeErr(err)
	}
	return nil
}

// awaitCopy is a lost send that is never sent again (sent by sendMail, or as a draft Graph no
// longer has), and whose copy is not in the Outbox or Sent Items yet: it waits for it, noted
// again so it looks again answerLostWait later, until lostSendLimit after its answer was first
// lost, when it is refused as maybe sent.
func (o *graphOps) awaitCopy(p store.PendingAction) (model.SendRefusal, error) {
	first := p.LostSince
	if first.IsZero() {
		first = p.AnswerLost
	}
	if o.s.now().Sub(first) >= lostSendLimit {
		return model.MaybeSent, errMaybeSent
	}
	if err := o.noteLost(p.ID, p.LostDraft, p.LostMailSend); err != nil {
		return "", err
	}
	return "", errSendWaits
}

// sentAlready is whether Graph has a message with the Message-ID in the Outbox (taken, on its way)
// or in Sent Items (gone).
func (o *graphOps) sentAlready(messageID string) (bool, error) {
	for _, folder := range []string{"outbox", "sentitems"} {
		found, err := o.c.MailWithMessageID(o.r.ctx, folder, bracketed(messageID))
		if errors.Is(err, graph.ErrNotFound) {
			continue // a mailbox without that folder has nothing in it
		}
		if err != nil {
			return false, o.err(err)
		}
		if len(found) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// sendParts sends the message as a draft made as JSON, its large attachments by upload sessions,
// and is that draft's id. After a lost answer of that draft's send, the same draft is sent again;
// when Graph no longer has it, it is errDraftGone (it went: a sent draft takes another id), never
// made again. The drafts Graph has with the message's Message-ID before the first try are noted;
// by every later try, any other draft in Drafts with it (what an earlier try left: maybe half made
// after a lost answer, or one whose delete was given up) is deleted first. A draft whose send failed is taken away again, unless Graph may
// have taken it (it may have gone); the draft of a lost send stays unless refused for good, so
// the next try sends that same draft again.
func (o *graphOps) sendParts(out outbound) (string, error) {
	ctx := o.r.ctx
	p := out.Pending
	switch {
	case p.LostDraft != "":
		err := o.c.SendDraft(ctx, p.LostDraft)
		if errors.Is(err, graph.ErrNotFound) {
			return p.LostDraft, errDraftGone
		}
		if refusedForGood(err) != "" {
			o.cleanUp(p.LostDraft)
		}
		return p.LostDraft, err
	case p.KeptDrafts != nil:
		if err := o.dropLeftDrafts(out); err != nil {
			return "", err
		}
	default:
		if err := o.noteKeptDrafts(out); err != nil {
			return "", err
		}
	}
	id, err := o.c.CreateDraftParts(ctx, outgoingParts(out.Message))
	if err != nil {
		return "", err
	}
	return id, o.afterDraftSend(id, o.c.SendDraft(ctx, id))
}

// afterDraftSend is a draft's send's error, the draft deleted when the send failed for sure.
func (o *graphOps) afterDraftSend(id string, err error) error {
	if err != nil && !graph.MayHaveBeenDone(err) {
		o.cleanUp(id)
	}
	return err
}

// cleanUp deletes the draft of a send that failed for good, though the run is stopping, within
// graph.CleanupLimit.
func (o *graphOps) cleanUp(draft string) {
	ctx, cancel := graph.ForCleanup(o.r.ctx)
	defer cancel()
	_ = o.c.DeleteMessage(ctx, draft)
}

// noteKeptDrafts notes, before the send's first try makes a draft, the drafts Graph has with the
// message's Message-ID: the owner's own, which no later try takes for its leftover. Only the first
// try notes them: by a later one, Graph may hold what an earlier try left.
func (o *graphOps) noteKeptDrafts(out outbound) error {
	if out.Message.MessageID == "" || out.Pending.KeptDrafts != nil {
		return nil
	}
	found, err := o.c.MailWithMessageID(o.r.ctx, "drafts", bracketed(out.Message.MessageID))
	if err != nil && !errors.Is(err, graph.ErrNotFound) {
		return err
	}
	if err := o.r.s.store.NoteKeptDrafts(o.r.ctx, out.Pending.ID, found); err != nil && !errors.Is(err, store.ErrNoSuchAction) {
		return storeErr(err)
	}
	return nil
}

// dropLeftDrafts deletes the drafts in Drafts with the message's Message-ID that an earlier try
// made: every one but those there before the first try (noteKeptDrafts) and the copy the owner's
// draft is saved as. When what was there before is not known, it deletes none.
func (o *graphOps) dropLeftDrafts(out outbound) error {
	if out.Message.MessageID == "" || out.Pending.KeptDrafts == nil {
		return nil
	}
	r := o.r
	own, _, err := r.s.store.GraphIDOf(r.ctx, out.Draft)
	if err != nil {
		return storeErr(err)
	}
	found, err := o.c.MailWithMessageID(r.ctx, "drafts", bracketed(out.Message.MessageID))
	if err != nil {
		return err
	}
	for _, gid := range found {
		if gid == own || gid == out.Pending.SourceGraph || slices.Contains(out.Pending.KeptDrafts, gid) {
			continue
		}
		if err := o.c.DeleteMessage(r.ctx, gid); err != nil && !errors.Is(err, graph.ErrNotFound) {
			return err
		}
	}
	return nil
}

// withBcc is a protected message's wire with a Bcc header naming the recipients of the
// submission that To and Cc do not; the top-level headers are outside what is protected.
func withBcc(wire []byte, recipients []string, m mime.Outgoing) []byte {
	shown := map[string]bool{}
	for _, list := range [][]mime.Address{m.To, m.Cc} {
		for _, a := range list {
			shown[strings.ToLower(a.Email)] = true
		}
	}
	var hidden []string
	for _, a := range recipients {
		if clean := headerSafe(a); clean != "" && !shown[strings.ToLower(clean)] {
			hidden = append(hidden, clean)
			shown[strings.ToLower(clean)] = true
		}
	}
	if len(hidden) == 0 {
		return wire
	}
	return append([]byte("Bcc: "+strings.Join(hidden, ", ")+"\r\n"), wire...)
}

// outgoingParts is m as a draft made as JSON.
func outgoingParts(m mime.Outgoing) graph.OutgoingParts {
	headers := map[string]string{}
	set := func(name, value string) {
		if value != "" {
			headers[name] = value
		}
	}
	for _, h := range m.ExtraHeaders {
		set(h.Name, h.Value)
	}
	if m.MessageID != "" {
		set("Message-ID", bracketed(m.MessageID))
	}
	if m.InReplyTo != "" {
		set("In-Reply-To", bracketed(m.InReplyTo))
	}
	refs := make([]string, 0, len(m.References))
	for _, ref := range m.References {
		refs = append(refs, bracketed(ref))
	}
	set("References", strings.Join(refs, " "))
	addresses := func(list []mime.Address) []graph.MailAddress {
		out := make([]graph.MailAddress, 0, len(list))
		for _, a := range list {
			out = append(out, graph.MailAddress{Name: a.Name, Email: a.Email})
		}
		return out
	}
	p := graph.OutgoingParts{Headers: headers, From: &graph.MailAddress{Name: m.From.Name, Email: m.From.Email},
		Subject: m.Subject, To: addresses(m.To), Cc: addresses(m.Cc), Bcc: addresses(m.Bcc),
		BodyHTML: m.HTMLBody, BodyText: m.TextBody}
	for _, a := range m.Attachments {
		p.Attachments = append(p.Attachments, graph.OutgoingAttachment{Name: a.Filename, ContentType: a.MIMEType,
			ContentID: a.ContentID, Inline: a.Inline, Data: a.Data})
	}
	if m.Calendar != nil {
		p.Attachments = append(p.Attachments, graph.OutgoingAttachment{Name: "invite.ics",
			ContentType: "text/calendar; method=" + m.Calendar.Method, Data: m.Calendar.Data})
	}
	return p
}

// draftParts is a draft's bytes as a draft made as JSON; false when they do not read.
func draftParts(raw []byte) (graph.OutgoingParts, bool) {
	d, err := mime.Parse(raw, mime.DefaultLimits())
	if err != nil {
		return graph.OutgoingParts{}, false
	}
	var from mime.Address
	if len(d.From) > 0 {
		from = d.From[0]
	}
	calendar, attachments := calendarAndAttachments(d)
	return outgoingParts(mime.Outgoing{From: from, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject,
		TextBody: d.TextBody, HTMLBody: html(d), Attachments: attachments, InReplyTo: first(d.InReplyTo),
		References: d.References, MessageID: d.MessageID, Calendar: calendar}), true
}

// appendDraft saves the draft in Drafts, then deletes every copy saved before: the row's, and
// any a save whose answer was lost left (by Message-ID). Past Graph's MIME limit a plain draft is
// made as JSON; a protected one is not saved there (it can't be rebuilt without its protection,
// and never goes in the clear), and stays here.
func (o *graphOps) appendDraft(row model.MessageRow, drafts model.Folder, raw, kept []byte) error {
	r, ctx := o.r, o.r.ctx
	dest, err := o.ensureFolder(drafts, 0)
	if err != nil {
		return err
	}
	var older []string
	if gid, ok, err := r.s.store.GraphIDOf(ctx, row.ID); err != nil {
		return storeErr(err)
	} else if ok {
		older = append(older, gid)
	}
	if row.MessageIDHeader != "" {
		found, err := o.c.MailWithMessageID(ctx, dest, bracketed(row.MessageIDHeader))
		if err != nil {
			return o.err(err)
		}
		older = append(older, found...)
	}
	saved, err := o.c.SaveDraftMIME(ctx, kept)
	if errors.Is(err, graph.ErrTooLargeForMIME) {
		parts, ok := draftParts(raw)
		if !bytes.Equal(kept, raw) || !ok {
			return nil
		}
		saved, err = o.c.CreateDraftParts(ctx, parts)
	}
	if err != nil {
		return o.err(err)
	}
	if err := r.s.store.SetGraphMessage(ctx, row.ID, drafts.ID, saved, ""); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
		return storeErr(err)
	}
	if row.Folder == drafts.ID && row.UID == 0 {
		uid, err := r.s.store.NextGraphUID(ctx, drafts.ID)
		if err != nil {
			return storeErr(err)
		}
		if err := r.s.store.SetUID(ctx, row.ID, uid); err != nil {
			return storeErr(err)
		}
	}
	for _, gid := range older {
		if gid == saved {
			continue
		}
		if err := o.c.DeleteMessage(ctx, gid); err != nil && !errors.Is(err, graph.ErrNotFound) {
			return o.err(err)
		}
	}
	return r.markKeptProtected(row.ID, raw, kept)
}

// fileSent files nothing (Graph keeps its own copy in Sent Items, which Sent's next sync gives
// the row) and deletes the server's copy of the draft: the one the row was, and any other in
// Drafts with its Message-ID.
func (o *graphOps) fileSent(p store.PendingAction, row model.MessageRow, _ []byte, sent model.Folder) (bool, error) {
	r, ctx := o.r, o.r.ctx
	if from, ok := r.folderByID(p.SourceFolder); p.SourceGraph != "" && (!ok || from.ID != sent.ID) {
		if err := o.c.DeleteMessage(ctx, p.SourceGraph); err != nil && !errors.Is(err, graph.ErrNotFound) {
			return false, o.err(err)
		}
	}
	drafts, ok := r.folderOfKind(model.FolderDrafts)
	if !ok || row.MessageIDHeader == "" {
		return true, nil
	}
	dest, ok, err := o.folderID(drafts)
	if err != nil || !ok {
		return err == nil, err
	}
	found, err := o.c.MailWithMessageID(ctx, dest, bracketed(row.MessageIDHeader))
	if err != nil {
		return false, o.err(err)
	}
	for _, gid := range found {
		if err := o.c.DeleteMessage(ctx, gid); err != nil && !errors.Is(err, graph.ErrNotFound) {
			return false, o.err(err)
		}
	}
	return true, nil
}

// folderID is the folder's Graph id; false when it has none yet.
func (o *graphOps) folderID(f model.Folder) (string, bool, error) {
	gid, _, ok, err := o.r.s.store.GraphFolder(o.r.ctx, f.ID)
	return gid, ok, storeErr(err)
}

// listing is Graph's folders with their paths, read once until a folder changes.
func (o *graphOps) listing() ([]listedFolder, error) {
	if o.listed == nil {
		listed, err := o.c.MailFolders(o.r.ctx)
		if err != nil {
			return nil, o.err(err)
		}
		o.listed = listedFolders(listed, o.s.reserved)
	}
	return o.listed, nil
}

// onGraph is the Graph id of the folder Graph has at path; false when it has none.
func (o *graphOps) onGraph(path string) (string, bool, error) {
	listed, err := o.listing()
	if err != nil {
		return "", false, err
	}
	for _, f := range listed {
		if f.path == path {
			return f.ID, true, nil
		}
	}
	return "", false, nil
}

// splitPath is a folder path's parent path ("" at the top) and its last segment (graphSegment).
func splitPath(path string) (string, string) {
	if i := strings.LastIndex(path, graphDelimiter); i >= 0 {
		return path[:i], path[i+len(graphDelimiter):]
	}
	return "", path
}

// graphName is the name a folder has on Graph: its own, else its path's last segment read back.
func graphName(f model.Folder) string {
	if strings.TrimSpace(f.Name) != "" {
		return f.Name
	}
	_, last := splitPath(f.Path)
	if name, ok := imap.DecodeUTF7(last); ok {
		return name
	}
	return last
}

// ensureFolder is the folder's Graph id, the folder made on Graph (its parents first) when it
// has none: unless Graph has it at its path already, made by an earlier try whose answer was lost.
func (o *graphOps) ensureFolder(f model.Folder, depth int) (string, error) {
	r := o.r
	if gid, ok, err := o.folderID(f); err != nil || ok {
		return gid, err
	}
	if depth > maxGraphFolderDepth {
		return "", errFolderWaits
	}
	if gid, ok, err := o.onGraph(f.Path); err != nil {
		return "", err
	} else if ok {
		return gid, storeErr(r.s.store.SetGraphFolder(r.ctx, f.ID, gid, ""))
	}
	parentPath, _ := splitPath(f.Path)
	parent := ""
	if parentPath != "" {
		held, ok := o.folderAt(parentPath)
		if !ok {
			return "", errFolderWaits
		}
		var err error
		if parent, err = o.ensureFolder(held, depth+1); err != nil {
			return "", err
		}
	}
	made, err := o.c.CreateMailFolder(r.ctx, parent, graphName(f), false)
	o.listed = nil
	if errors.Is(err, graph.ErrConflict) {
		// Made meanwhile, by another client or a try whose answer was lost.
		gid, ok, lerr := o.onGraph(f.Path)
		if lerr != nil {
			return "", lerr
		}
		if ok {
			made.ID, err = gid, nil
		}
	}
	if err != nil {
		return "", o.err(err)
	}
	return made.ID, storeErr(r.s.store.SetGraphFolder(r.ctx, f.ID, made.ID, ""))
}

// folderAt is the runner's folder at path.
func (o *graphOps) folderAt(path string) (model.Folder, bool) {
	for _, f := range o.r.folders {
		if f.Path == path {
			return f, true
		}
	}
	return model.Folder{}, false
}

func (o *graphOps) createFolder(f model.Folder) error {
	_, err := o.ensureFolder(f, 0)
	return err
}

// renameFolder renames the folder at from, and moves it when its parent changes; the folders
// under it follow on Graph by themselves. One Graph never had is made at its new path by its own
// create.
func (o *graphOps) renameFolder(from, to string) error {
	if err := o.renameOnGraph(from, to); err != nil {
		return err
	}
	o.r.repath(from, to)
	return nil
}

func (o *graphOps) renameOnGraph(from, to string) error {
	r := o.r
	held, ok := o.folderAt(from)
	if !ok {
		return nil
	}
	gid, ok, err := o.folderID(held)
	if err != nil || !ok {
		return err
	}
	fromParent, fromName := splitPath(from)
	toParent, toName := splitPath(to)
	o.listed = nil
	if toName != fromName {
		if err := o.c.RenameMailFolder(r.ctx, gid, graphName(held)); err != nil {
			return o.err(err)
		}
	}
	if toParent == fromParent {
		return nil
	}
	parent := ""
	if toParent != "" {
		dest, ok := o.folderAt(toParent)
		if !ok {
			return errFolderWaits
		}
		if parent, err = o.ensureFolder(dest, 0); err != nil {
			return err
		}
	}
	if err := o.c.MoveMailFolder(r.ctx, gid, parent); err != nil {
		return o.err(err)
	}
	return nil
}

// deleteFolder deletes the top folder for good, and with it every folder under it; one Graph has
// not (deleted already, its answer lost) is done with.
func (o *graphOps) deleteFolder(paths []model.FolderPath) ([]string, error) {
	gid, ok, err := o.onGraph(paths[0].Path)
	if err != nil {
		return nil, err
	}
	if ok {
		o.listed = nil
		if err := o.c.DeleteMailFolder(o.r.ctx, gid); err != nil && !errors.Is(err, graph.ErrNotFound) {
			return nil, o.err(err)
		}
	}
	deleted := make([]string, 0, len(paths))
	for _, p := range paths {
		deleted = append(deleted, p.Path)
	}
	return deleted, nil
}
