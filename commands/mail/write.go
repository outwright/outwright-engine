// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// Bounds on a message written.
const (
	// maxAttachments is the most files one message takes.
	maxAttachments = 100
	// attachmentsSlack is room in the attachments' text beyond their base64 for names and JSON.
	attachmentsSlack = 64 << 10
	// askedRecipients is how many recipients the owner's question names.
	askedRecipients = 5
	// askedSubject is the most characters of the subject the question names.
	askedSubject = 100
)

// CodeOriginalUnavailable: a forward, or a draft written again, whose body can't be had even
// fetched; nothing is written from the preview.
const CodeOriginalUnavailable = "original_unavailable"

// The kinds mail.write takes.
var writeKinds = []string{
	string(writing.KindNew), string(writing.KindReply), string(writing.KindReplyAll), string(writing.KindForward),
	string(writing.KindDraft),
}

// The protections mail.write takes: none, sign, encrypt (unsigned) or both. Left out, a new
// message is plain and a draft keeps what it asked before.
var protects = []string{
	string(writing.ProtectNone), string(writing.ProtectSign), string(writing.ProtectEncrypt), string(writing.ProtectBoth),
}

// CodeSendPending: a draft written again that is queued to be sent; what goes is what the owner
// confirmed, so it is not changed.
const CodeSendPending = "send_pending"

// The codes of a protected write.
const (
	// CodeProtectionUnavailable: no protection of this build can protect the message as asked.
	CodeProtectionUnavailable = "protection_unavailable"
	// CodeKeyMissing: the protection lacks some recipients' keys; the message names them.
	CodeKeyMissing = "key_missing"
)

// WriteAnswer is mail.write's answer: the draft kept, and whether it was queued to be sent
// (false: it stays a draft, as asked or under the owner's drafts rule).
type WriteAnswer struct {
	Draft string `json:"draft"`
	Sent  bool   `json:"sent"`
	// Pending is the change queued to send it (as mail.pending names it), which
	// mail.pending_discard takes back; "" when it was not queued to be sent.
	Pending string `json:"pending,omitempty"`
}

// attachmentWire is one file as mail.write takes it: its name, its type, and its bytes in base64
// or the upload that holds them; a picture in the owner's own text with the Content-ID its HTML's
// cid: names (as mail.compose listed it).
type attachmentWire struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Data      string `json:"data"`
	Upload    string `json:"upload"`
	ContentID string `json:"content_id"`
}

// Write is mail.write (send): a new message, a reply, a reply to all, a forward, or a draft
// written again, kept as a draft and, with send and not the owner's drafts rule, sent; and
// mail.save_draft (change): the same kept as a draft, which sends nothing, so an agent the owner
// lets send nothing still writes drafts.
func Write(d Deps) []commands.Spec {
	d = d.withTransfers()
	write := writeSpec(d)
	draft := commands.Spec{
		Command: protocol.Command{
			Name: "mail.save_draft", Title: "Save a draft", Group: group,
			Summary: "Write a message and keep it as a draft; it sends nothing. " +
				"It can be a new message, a reply, a reply to all, a forward, or a draft written again.",
			Class:   protocol.ClassChange,
			Params:  slices.DeleteFunc(slices.Clone(write.Params), func(p protocol.Param) bool { return p.Name == "send" }),
			Trusted: write.Trusted,
		},
		Prepare:  write.Prepare,
		Run:      write.Run,
		Accounts: write.Accounts,
	}
	return []commands.Spec{write, draft}
}

// writeSpec is mail.write.
func writeSpec(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "mail.write", CLIPath: "mail write", CLICommon: true, Title: "Write a message", Group: group,
			Summary: "Write a message and keep it as a draft, or send it. " +
				"It can be a new message, a reply, a reply to all, a forward, or a draft written again.",
			Class: protocol.ClassSend,
			CLIAliases: []protocol.CLIAlias{
				{Path: "mail send", Params: map[string]string{"send": protocol.BoolYes, "kind": string(writing.KindNew)},
					Words: []string{"to"}, Summary: "Write a new message and send it."},
				{Path: "mail reply", Params: map[string]string{"kind": string(writing.KindReply)}, Needs: []string{"id"}, Summary: "Reply to a message."},
				{Path: "mail reply-all", Params: map[string]string{"kind": string(writing.KindReplyAll)}, Needs: []string{"id"},
					Summary: "Reply to everyone on a message."},
				{Path: "mail forward", Params: map[string]string{"kind": string(writing.KindForward)}, Needs: []string{"id"}, Summary: "Forward a message."},
				{Path: "mail draft", Params: map[string]string{"kind": string(writing.KindDraft)}, Needs: []string{"id"}, Summary: "Go on writing a draft."},
			},
			Params: []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Default: string(writing.KindNew), Choices: writeKinds,
					CLIChoices: map[string]string{"reply-all": string(writing.KindReplyAll)},
					Help:       "What to write: a new message, a reply, a reply to all, a forward, or a draft written again"},
				{Name: "id", Kind: protocol.KindID, Positional: 1, CLIName: "message",
					Help: "The message replied to or forwarded, or the draft, such as m123"},
				{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount,
					Help: "The account to write from: its address or name, such as me@example.org"},
				// The address it goes out from, the account's own or one of its extra ones; left
				// out: as mail.compose chooses.
				{Name: "from", Kind: protocol.KindString,
					Help: "The address it goes out from, when the account has more than one, such as sales@example.org"},
				{Name: "to", Kind: protocol.KindString, Help: "Who it goes to, such as anna@example.org, bo@example.org"},
				{Name: "cc", Kind: protocol.KindString, Help: "Who gets a copy"},
				{Name: "bcc", Kind: protocol.KindString, Help: "Who gets a copy the others don't see"},
				{Name: "subject", Kind: protocol.KindString, Help: "The subject, such as \"Lunch on Friday\""},
				{Name: "text", Kind: protocol.KindString, Help: "The message's text"},
				// The owner's part as HTML (cleaned as a quote is); text is its text.
				{Name: "html", Kind: protocol.KindString, CLIHidden: true},
				// The lists, subject, text and files given are the message as the owner made it.
				{Name: "whole", Kind: protocol.KindBool, Default: protocol.BoolNo, CLIHidden: true},
				{Name: "attachments", Kind: protocol.KindObjects, CLIName: "attach",
					Help: "A file to attach, such as ~/report.pdf", Fields: []protocol.Param{
						{Name: "name", Kind: protocol.KindString, Required: true},
						{Name: "type", Kind: protocol.KindString},
						// One of the two: the bytes inline, at most 1 MiB for all the files together, or
						// the upload transfer.upload holds them in.
						{Name: "data", Kind: protocol.KindData},
						{Name: "upload", Kind: protocol.KindUpload},
						// A picture in the owner's own text: the Content-ID its HTML's cid: names,
						// as mail.compose listed it.
						{Name: "content_id", Kind: protocol.KindString},
					}},
				{Name: "send", Kind: protocol.KindBool, Default: protocol.BoolNo,
					Help: "Send it now; without it, it is kept as a draft"},
				{Name: "protect", Kind: protocol.KindString, Choices: protects,
					Help: "Sign it, encrypt it, or both"},
				// The app's Undo send: seconds the send waits before it goes (at most a minute).
				{Name: "hold", Kind: protocol.KindInt, CLIHidden: true},
			},
			Trusted: []string{"draft", "pending"},
		},
		Prepare: func(ctx context.Context, req commands.Request) (any, error) {
			return d.compose(ctx, req)
		},
		Run:      d.write,
		Confirm:  d.confirmWrite,
		Accounts: d.writeAccounts,
	}
}

// written is a message composed once, before the owner is asked: what the question names is
// exactly what is kept and sent.
type written struct {
	draft writing.Draft
	send  bool
	// from is the sending account's address.
	from string
	// leaving is, for a draft written again from another account, the account it leaves (its
	// old draft deleted there).
	leaving model.AccountID
}

// compose reads mail.write's params and composes the message. A request that can't be written
// fails here, before the owner is asked.
func (d Deps) compose(ctx context.Context, req commands.Request) (written, error) {
	r, send, err := d.writeRequest(req.Params)
	r.Writer, r.Owner = model.Writer{Agent: req.Writer.Agent, Platform: d.Platform}, req.Owner
	if err != nil {
		return written{}, err
	}
	draft, err := d.Mail.Compose(ctx, r, d.attachmentLimit())
	if err != nil {
		return written{}, writeErr(err)
	}
	w := written{draft: draft, send: send}
	a, err := d.account(ctx, draft.Account)
	if err != nil {
		return written{}, writeErr(err)
	}
	w.from = a.Email
	if draft.From.Email != "" {
		w.from = draft.From.Email
	}
	if draft.Replaces != 0 {
		row, err := d.Mail.Message(ctx, draft.Replaces)
		switch {
		case errors.Is(err, mailservice.ErrNoSuchMessage):
			// Gone meanwhile: kept as a new draft.
		case err != nil:
			return written{}, writeErr(err)
		case row.Account != draft.Account:
			w.leaving = row.Account
		}
	}
	return w, nil
}

// MustAsk is whether the gate must ask the owner about this write whatever the standing rules:
// a send that goes unencrypted where encryption must not be dropped without the owner's word.
func (w written) MustAsk() bool { return w.send && w.draft.Unencrypted }

// composed is the message the gate composed for this request, else composed now (a run with no
// gate before it).
func (d Deps) composed(ctx context.Context, req commands.Request) (written, error) {
	if w, ok := req.Prepared.(written); ok {
		return w, nil
	}
	return d.compose(ctx, req)
}

// writeRequest reads mail.write's params: a kind other than new needs the id it starts from, and
// the attachments must be base64 within the limit. Nothing is looked up.
func (d Deps) writeRequest(params map[string]string) (writing.Request, bool, error) {
	r := writing.Request{
		Kind: writing.Kind(params["kind"]), Account: model.AccountID(params["account"]), Sender: params["from"],
		Subject: params["subject"], Text: params["text"], HTML: params["html"], Locale: d.locale(),
		Protect: writing.Protect(params["protect"]), Whole: params["whole"] == protocol.BoolYes,
	}
	if r.Kind == "" {
		r.Kind = writing.KindNew
	}
	switch id := params["id"]; {
	case r.Kind == writing.KindNew && id != "":
		return r, false, commands.Fail(protocol.CodeResolveFailed, "a new message is not written from another one; reply to it or forward it instead")
	case r.Kind != writing.KindNew && id == "":
		return r, false, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: fmt.Sprintf("say which message this %s is for", kindWords(r.Kind)), Param: "id"}
	case id != "":
		from, err := messageID(id)
		if err != nil {
			return r, false, err
		}
		r.From = from
	}
	for _, list := range []struct {
		to   *[]string
		text string
	}{{&r.To, params["to"]}, {&r.Cc, params["cc"]}, {&r.Bcc, params["bcc"]}} {
		if strings.TrimSpace(list.text) != "" {
			*list.to = []string{list.text}
		}
	}
	files, err := d.attachments(params["attachments"])
	if err != nil {
		return r, false, err
	}
	r.Attachments = files
	return r, params["send"] == protocol.BoolYes, nil
}

// attachments reads the files of mail.write: inline over protocol.InlineMax together is
// upload_needed, and over the limit too_large, both before anything over is decoded or kept. An
// upload named is taken from the transfers, so it goes however the write ends.
func (d Deps) attachments(text string) ([]writing.Attachment, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	limit := d.attachmentLimit()
	switch {
	case len(text) > base64.StdEncoding.EncodedLen(limit)+attachmentsSlack:
		return nil, commands.Fail(protocol.CodeTooLarge, "the attachments are more than the %s a message takes", size(limit))
	case len(text) > base64.StdEncoding.EncodedLen(protocol.InlineMax)+attachmentsSlack:
		return nil, errUploadNeeded
	}
	var list []attachmentWire
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, commands.Fail(protocol.CodeResolveFailed, "the attachments can't be read")
	}
	if len(list) > maxAttachments {
		return nil, commands.Fail(protocol.CodeResolveFailed, "%d attachments are more than the %d a message takes", len(list), maxAttachments)
	}
	// The text's length bounds what is decoded; the bytes decoded are then held to the limits.
	out := make([]writing.Attachment, 0, len(list))
	inline := 0
	for i, a := range list {
		switch {
		case strings.TrimSpace(a.Name) == "":
			return nil, commands.Fail(protocol.CodeResolveFailed, "attachment %d has no name", i+1)
		case a.Upload != "" && a.Data != "":
			return nil, commands.Fail(protocol.CodeResolveFailed, "attachment %d is given twice over", i+1)
		}
		kind := a.Type
		if kind == "" {
			kind = "application/octet-stream"
		}
		if a.Upload != "" {
			out = append(out, writing.Attachment{Name: a.Name, Type: kind, ContentID: a.ContentID})
			continue
		}
		data, err := base64.StdEncoding.DecodeString(a.Data)
		if err != nil {
			return nil, commands.Fail(protocol.CodeResolveFailed, "attachment %d is not base64", i)
		}
		inline += len(data)
		out = append(out, writing.Attachment{Name: a.Name, Type: kind, Data: data, ContentID: a.ContentID})
	}
	if inline > protocol.InlineMax {
		return nil, errUploadNeeded
	}
	sum := 0
	for i, a := range list {
		if a.Upload != "" {
			data, err := d.Transfers.Take(a.Upload)
			if err != nil {
				return nil, err
			}
			out[i].Data = data
		}
		sum += len(out[i].Data)
	}
	if sum > limit {
		return nil, commands.Fail(protocol.CodeTooLarge, "the attachments are %s, more than the %s a message takes", size(sum), size(limit))
	}
	return out, nil
}

// errUploadNeeded is files given inline over protocol.InlineMax.
var errUploadNeeded = &commands.Failure{Code: protocol.CodeUploadNeeded,
	Msg: fmt.Sprintf("files over %s together are sent in pieces first, each attachment naming its upload", size(protocol.InlineMax)),
	Use: "transfer.upload"}

// writeAccounts is the accounts a message touches, for the gate: the one it is written from,
// and for a draft written again from another account the one it leaves.
func (d Deps) writeAccounts(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	w, err := d.composed(ctx, req)
	if err != nil {
		return nil, err
	}
	out := []model.AccountID{w.draft.Account}
	if w.leaving != "" {
		out = append(out, w.leaving)
	}
	return out, nil
}

// confirmWrite is what the owner is asked: the message as composed, from which account, to
// whom (everyone it goes to, a reply's own recipients among them) and with what subject. The
// text quotes each, so nothing in them can forge the question; the report carries each as a
// field.
func (d Deps) confirmWrite(req commands.Request) protocol.Ask {
	w, ok := req.Prepared.(written)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
		defer cancel()
		var err error
		if w, err = d.compose(ctx, req); err != nil {
			return protocol.Ask{Text: "Write a message?"}
		}
	}
	to, cc, bcc := emails(w.draft.To), emails(w.draft.Cc), emails(w.draft.Bcc)
	everyone := slices.Concat(to, cc, bcc)
	named := make([]string, 0, askedRecipients+1)
	for i, e := range everyone {
		if i == askedRecipients {
			named = append(named, fmt.Sprintf("and %d more", len(everyone)-i))
			break
		}
		named = append(named, strconv.Quote(e))
	}
	who := "nobody yet"
	if len(named) > 0 {
		who = strings.Join(named, ", ")
	}
	quoted := strconv.Quote(cut(w.draft.Subject, askedSubject))
	text := fmt.Sprintf("Save a draft %s from %s to %s?", quoted, strconv.Quote(w.from), who)
	if w.send {
		text = fmt.Sprintf("Send %s from %s to %s?", quoted, strconv.Quote(w.from), who)
	}
	fields := map[string]any{
		"from": w.from, "to": to, "cc": cc, "bcc": bcc, "subject": w.draft.Subject,
		"attachments": w.draft.Files, "send": w.send, "protect": protectOf(w.draft),
	}
	if w.MustAsk() {
		text = fmt.Sprintf("Send %s from %s to %s unencrypted? It should go encrypted.", quoted, strconv.Quote(w.from), who)
		fields["unencrypted"] = true
	}
	report, _ := json.Marshal(fields)
	return protocol.Ask{Text: text, Report: report}
}

// protectOf is the protection a message composed asks to be sent with, as mail.write names it.
func protectOf(d writing.Draft) string {
	if d.Protection == nil || d.Protection.PlainChosen {
		return string(writing.ProtectNone)
	}
	switch d.Protection.Kind {
	case model.ProtectSign:
		return string(writing.ProtectSign)
	case model.ProtectEncryptUnsigned:
		return string(writing.ProtectEncrypt)
	}
	return string(writing.ProtectBoth)
}

// account is the account with the id.
func (d Deps) account(ctx context.Context, id model.AccountID) (model.Account, error) {
	list, err := d.Mail.Accounts(ctx)
	if err != nil {
		return model.Account{}, err
	}
	for _, a := range list {
		if a.ID == id {
			return a, nil
		}
	}
	return model.Account{}, mailservice.ErrNoSuchAccount
}

func emails(list []model.Address) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Email)
	}
	return out
}

// cut is text cut at limit characters.
func cut(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "…"
}

// write keeps the message composed, the one the owner was asked about, and queues its save or
// its send.
func (d Deps) write(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	w, err := d.composed(ctx, req)
	if err != nil {
		return commands.Result{}, err
	}
	send, draft := w.send, w.draft
	sending := send && !req.DraftsOnly
	if sending && len(draft.Recipients) == 0 {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say who the message goes to", Param: "to"}
	}
	var hold time.Duration
	if !req.Writer.Agent {
		// Only the owner's app holds a send; an agent's goes as it always has.
		hold = holdOf(req.Params["hold"])
	}
	id, queued, err := d.Mail.KeepDraftHeld(ctx, draft, sending, hold)
	if err != nil {
		return commands.Result{}, writeErr(err)
	}
	answer := "Saved as a draft."
	switch {
	case sending:
		answer = "Sent."
	case send:
		answer = "Saved as a draft, not sent: you let agents only save drafts in this account."
	}
	a := WriteAnswer{Draft: id.Wire(), Sent: sending}
	if sending && queued != 0 {
		a.Pending = pendingWire(queued)
	}
	return commands.Result{Payload: a, Answer: answer}, nil
}

// holdOf is mail.write's hold: whole seconds, clamped to 0 through model.MaxHold.
func holdOf(text string) time.Duration {
	n, err := strconv.Atoi(text)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(min(n, int(model.MaxHold/time.Second))) * time.Second
}

// kindWords is a kind of message as a sentence says it.
func kindWords(k writing.Kind) string {
	switch k {
	case writing.KindReplyAll:
		return "reply to all"
	case writing.KindDraft:
		return "draft"
	}
	return string(k)
}

// writeErr is a failure to write as its code.
func writeErr(err error) error {
	var missing *model.KeyMissingError
	switch {
	case errors.As(err, &missing):
		quoted := make([]string, 0, len(missing.Recipients))
		for _, r := range missing.Recipients {
			quoted = append(quoted, strconv.Quote(r))
		}
		return commands.Fail(CodeKeyMissing, "there is no key to encrypt it for %s", strings.Join(quoted, ", "))
	case errors.Is(err, model.ErrProtectionUnavailable):
		return commands.Fail(CodeProtectionUnavailable, "this version of Outwright can't sign or encrypt the message as asked")
	case errors.Is(err, writing.ErrUnknownProtect):
		return commands.Fail(protocol.CodeResolveFailed, "%v", err)
	case errors.Is(err, writing.ErrTooLarge):
		return commands.Fail(protocol.CodeTooLarge, "the message is larger than a message may be")
	case errors.Is(err, writing.ErrNotAnAddress):
		return commands.Fail(protocol.CodeResolveFailed, "%v", err)
	case errors.Is(err, writing.ErrNoSuchSender):
		return commands.Fail(protocol.CodeResolveFailed, "the account does not send from this address")
	case errors.Is(err, writing.ErrOriginalUnavailable):
		return commands.Fail(CodeOriginalUnavailable, "the original message's text can't be had from the server")
	case errors.Is(err, mailservice.ErrSendPending):
		return commands.Fail(CodeSendPending, "the draft is being sent as you confirmed it, so it can't be changed")
	case errors.Is(err, mailservice.ErrNotADraft):
		return commands.Fail(protocol.CodeResolveFailed, "the message is not a draft")
	case errors.Is(err, mailservice.ErrNoDraftsFolder):
		return commands.Fail(CodeNoFolder, "the account has no Drafts folder")
	case errors.Is(err, writing.ErrNoAccount), errors.Is(err, mailservice.ErrNoSuchAccount):
		return commands.Fail(protocol.CodeNotFound, "you have no such account to write from")
	case errors.Is(err, mailservice.ErrNoSuchMessage):
		return commands.Fail(protocol.CodeNotFound, "there is no such message")
	}
	// The service's own codes stay inside: the answer carries the protocol's (read.go's failure).
	return failure(err)
}
