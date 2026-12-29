// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// Bounds on mail.people.
const (
	defaultPeople = 500
	maxPeople     = 2000
)

// ComposeAnswer is mail.compose's answer: a message as a compose screen starts it.
type ComposeAnswer struct {
	Account string `json:"account"`
	// From is the address it goes out from: the account's own or one of its extra ones.
	From Address `json:"from"`
	// FromGone is the address a draft was kept from when it is no longer one of the account's:
	// the draft goes from From instead.
	FromGone string    `json:"from_gone,omitempty"`
	To       []Address `json:"to"`
	Cc       []Address `json:"cc"`
	Bcc      []Address `json:"bcc"`
	Subject  string    `json:"subject"`
	Text     string    `json:"text"`
	// HTML is the owner's part as HTML, the signature in it marked (<div id="Signature">).
	HTML      string `json:"html,omitempty"`
	Signature string `json:"signature"`
	// SignatureHTML is the signature alone as HTML, what a compose screen puts in the marked
	// element when another account or address is chosen; "" for none.
	SignatureHTML string `json:"signature_html"`
	// RemotePictures: a compose screen may show the owner's part's pictures from the web.
	RemotePictures bool          `json:"remote_pictures,omitempty"`
	Quote          *ComposeQuote `json:"quote,omitempty"`
	Files          []ComposeFile `json:"files"`
	LeftOut        int           `json:"left_out,omitempty"`
	Unquoted       bool          `json:"unquoted,omitempty"`
	Reply          bool          `json:"reply,omitempty"`
	Calendar       bool          `json:"calendar,omitempty"`
	Protect        string        `json:"protect"`
	Original       string        `json:"original,omitempty"`
}

// ComposeQuote is the quote as shown under the editor: its header lines and the original's text,
// and how many bytes its pictures take (counted with the files against the attachment limit).
type ComposeQuote struct {
	Header   []string `json:"header"`
	Text     string   `json:"text"`
	Pictures int      `json:"pictures"`
}

// ComposeFile is a file a message starts with; index is what mail.attachment takes for the
// message it starts from. ContentID is a picture's in the starting message's own text, what its
// HTML's cid: names, for mail.write to write the part with again; omitted for a file.
type ComposeFile struct {
	Index     int    `json:"index"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Size      int    `json:"size"`
	ContentID string `json:"content_id,omitempty"`
}

// PeopleAnswer is mail.people's answer.
type PeopleAnswer struct {
	People []Address `json:"people"`
}

// PendingAnswer is mail.pending's answer.
type PendingAnswer struct {
	Pending []PendingChange `json:"pending"`
}

// PendingChange is one change waiting for the server.
type PendingChange struct {
	ID       string `json:"id"`
	Account  string `json:"account"`
	Kind     string `json:"kind"`
	Message  string `json:"message,omitempty"`
	Attempts int    `json:"attempts"`
	Code     string `json:"code,omitempty"`
	// HoldUntil is when a held send goes (Undo send), RFC 3339 in UTC; "" for none.
	HoldUntil string `json:"hold_until,omitempty"`
}

// ReleasedAnswer is mail.pending_release's answer: how many held sends were let go.
type ReleasedAnswer struct {
	Released int `json:"released"`
}

// PendingID is the answer of mail.pending_retry and mail.pending_discard: the change's id.
type PendingID struct {
	ID string `json:"id"`
}

// Outbox is the commands an app's compose and outbox use: mail.compose, mail.people,
// mail.pending, mail.pending_retry and mail.pending_discard.
func Outbox(d Deps) []commands.Spec {
	spec := func(name, title, summary string, class protocol.Class, params []protocol.Param, trusted []string,
		run func(context.Context, commands.Request, commands.Sink) (commands.Result, error)) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: title, Group: group, Summary: summary,
				Class: class, Read: class == protocol.ClassRead, Destructive: class == protocol.ClassDelete, Params: params, Trusted: trusted},
			Run: run,
		}
	}
	pendingID := []protocol.Param{{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, CLIName: "change",
		Help: "The change waiting, as the list of changes waiting shows it, such as p12"}}
	specs := []commands.Spec{
		spec("mail.compose", "Start a message",
			"Start a message, a reply, a reply to all, a forward or a draft as a compose screen shows it; nothing is kept.",
			protocol.ClassRead, []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Default: string(writing.KindNew), Choices: writeKinds},
				{Name: "id", Kind: protocol.KindID},
				{Name: "account", Kind: protocol.KindID},
				{Name: "from", Kind: protocol.KindString},
				{Name: "mailto", Kind: protocol.KindString},
			}, []string{"account", "signature", "signature_html", "remote_pictures", "protect", "original", "reply", "calendar", "unquoted",
				"left_out", "index", "size", "pictures"},
			d.composeStart),
		spec("mail.people", "List people", "List the people mail was exchanged with, the most first, then the contacts.",
			protocol.ClassRead, []protocol.Param{{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(defaultPeople)},
				{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount,
					Help: "Only this account's: its address or name, such as me@example.org"}},
			nil, d.people),
		spec("mail.pending", "List changes waiting", "List the mail and changes waiting to reach the servers. Mail being sent, and a change that failed, show here.",
			protocol.ClassRead, []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount, Positional: 1,
				Help: "Only this account's: its address or name, such as me@example.org"}},
			[]string{"id", "account", "kind", "message", "attempts", "code"}, d.pending),
		spec("mail.pending_retry", "Try a change again", "Try a change waiting for the servers again now.",
			protocol.ClassChange, pendingID, []string{"id"}, d.pendingRetry),
		spec("mail.pending_discard", "Stop a send", "Stop a message being sent. It stays in Drafts, not sent.",
			protocol.ClassDelete, pendingID, []string{"id"}, d.pendingDiscard),
		spec("mail.pending_release", "Send held mail now", "Send the mail an app holds for Undo send now.",
			protocol.ClassChange, []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount}},
			[]string{"released"}, d.pendingRelease),
	}
	paths := map[string]string{"mail.pending": "mail outbox", "mail.pending_retry": "mail outbox retry", "mail.pending_discard": "mail outbox discard"}
	for i := range specs {
		specs[i].CLIPath = paths[specs[i].Name]
		// The app's own, as it goes where it may be suspended: no agent or command line holds a send.
		specs[i].NotForAgents = specs[i].Name == "mail.pending_release"
		if name := specs[i].Name; name == "mail.pending_retry" || name == "mail.pending_discard" {
			specs[i].Accounts = d.pendingAccount
		}
	}
	return specs
}

func (d Deps) composeStart(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	params := map[string]string{"kind": req.Params["kind"], "id": req.Params["id"], "account": req.Params["account"],
		"from": req.Params["from"]}
	link, fromLink := req.Params["mailto"]
	var body string
	if fromLink {
		m, ok := model.ParseMailto(link)
		if kind := req.Params["kind"]; !ok || (kind != "" && kind != string(writing.KindNew)) {
			return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Param: "mailto",
				Msg: "That is not a mailto link for a new message."}
		}
		params["to"], params["cc"], params["bcc"] = strings.Join(m.To, ","), strings.Join(m.Cc, ","), strings.Join(m.Bcc, ",")
		params["subject"], body = m.Subject, m.Body
	}
	r, _, err := d.writeRequest(params)
	if err != nil {
		return commands.Result{}, err
	}
	r.StartText = body
	r.Writer, r.Owner = model.Writer{Agent: req.Writer.Agent, Platform: d.Platform}, req.Owner
	draft, err := d.Mail.Compose(ctx, r, d.attachmentLimit())
	if err != nil {
		return commands.Result{}, writeErr(err)
	}
	s := draft.Start
	a := ComposeAnswer{
		Account: string(draft.Account), From: address(draft.From), To: all(draft.To), Cc: all(draft.Cc), Bcc: all(draft.Bcc), Subject: draft.Subject,
		Text: s.Text, HTML: s.HTML, Signature: s.Signature, SignatureHTML: s.SignatureHTML, RemotePictures: s.RemotePictures,
		Files: []ComposeFile{}, LeftOut: draft.LeftOut,
		Unquoted: s.Unquoted, Reply: s.Reply, Calendar: s.Calendar, Protect: protectOf(draft), Original: string(s.Original),
		FromGone: s.FromGone,
	}
	if s.QuoteHeader != nil {
		a.Quote = &ComposeQuote{Header: s.QuoteHeader, Text: s.QuoteText, Pictures: s.QuotePictures}
	}
	for _, f := range s.Files {
		a.Files = append(a.Files, ComposeFile{Index: f.Index, Name: f.Name, Type: f.Type, Size: f.Size, ContentID: f.ContentID})
	}
	res := commands.Result{Payload: a}
	if r.Kind == writing.KindNew && !fromLink {
		// A fresh message's text is the owner's alone; any other, and one from a link another app
		// gave, starts from someone else's words.
		res.Trusted = []string{"text", "html"}
	}
	// The answer names the kind alone: the subject is someone else's words for all but a fresh
	// message, and only the payload is framed for an agent.
	res.Answer = startedAnswers[r.Kind]
	return res, nil
}

// startedAnswers are mail.compose's answers, by what it started.
var startedAnswers = map[writing.Kind]string{
	writing.KindNew: "Started a message.", writing.KindReply: "Started a reply.", writing.KindReplyAll: "Started a reply to all.",
	writing.KindForward: "Started a forward.", writing.KindDraft: "Started the draft again.",
}

// all is every address of a list.
func all(list []model.Address) []Address {
	out := make([]Address, 0, len(list))
	for _, a := range list {
		out = append(out, address(a))
	}
	return out
}

func (d Deps) people(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	limit, _ := strconv.Atoi(req.Params["limit"])
	if limit <= 0 {
		limit = defaultPeople
	}
	list, err := d.Mail.People(ctx, model.AccountID(req.Params["account"]), min(limit, maxPeople))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: PeopleAnswer{People: all(list)}, Answer: strconv.Itoa(len(list)) + " people."}, nil
}

// pendingPrefix starts a change's id on the wire.
const pendingPrefix = "p"

// ParsePendingID is the queue's number of a change's wire id ("p12").
func ParsePendingID(text string) (int64, error) {
	rest, ok := strings.CutPrefix(text, pendingPrefix)
	n, err := strconv.ParseInt(rest, 10, 64)
	if !ok || err != nil || n <= 0 || strconv.FormatInt(n, 10) != rest {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a change waiting; outbox shows them, such as p12", text)
	}
	return n, nil
}

func pendingWire(id int64) string { return pendingPrefix + strconv.FormatInt(id, 10) }

func (d Deps) pending(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	list, err := d.Mail.Pending(ctx, model.AccountID(req.Params["account"]))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	out := PendingAnswer{Pending: make([]PendingChange, 0, len(list))}
	for _, p := range list {
		out.Pending = append(out.Pending, pendingChange(p))
	}
	return commands.Result{Payload: out, Answer: noun(len(list), "change") + " waiting to reach the servers."}, nil
}

// pendingChange is a change waiting as the wire has it: a failure's code only as the protocol's.
func pendingChange(p mailservice.Waiting) PendingChange {
	c := PendingChange{ID: pendingWire(p.ID), Account: string(p.Account), Kind: string(p.Action.Kind), Attempts: p.Attempts}
	if p.Action.Message != 0 {
		c.Message = p.Action.Message.Wire()
	}
	if p.Action.HoldUntil > 0 {
		c.HoldUntil = time.Unix(p.Action.HoldUntil, 0).UTC().Format(time.RFC3339)
	}
	switch {
	case p.Code == "":
	case p.Code == protocol.CodeSignInNeeded:
		c.Code = p.Code
	default:
		c.Code = protocol.CodeServerFailed
	}
	return c
}

// pendingAccount is the account of the change a call names, which the gate applies its rules for;
// none for a change not waiting, which the command then says.
func (d Deps) pendingAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	id, err := ParsePendingID(req.Params["id"])
	if err != nil {
		return nil, err
	}
	account, err := d.Mail.PendingAccount(ctx, id)
	if errors.Is(err, mailservice.ErrNoSuchChange) {
		return nil, nil
	}
	if err != nil {
		return nil, failure(err)
	}
	return []model.AccountID{account}, nil
}

func (d Deps) pendingRetry(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	return d.pendingDo(ctx, req, d.Mail.RetryPending, "Trying it again now.")
}

func (d Deps) pendingDiscard(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	return d.pendingDo(ctx, req, d.Mail.DiscardSend, "Stopped: the message is not sent and stays in Drafts.")
}

func (d Deps) pendingRelease(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	n, err := d.Mail.ReleaseHeld(ctx, model.AccountID(req.Params["account"]))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: ReleasedAnswer{Released: n}, Answer: noun(n, "held message") + " sent now."}, nil
}

func (d Deps) pendingDo(ctx context.Context, req commands.Request,
	do func(context.Context, int64) error, done string) (commands.Result, error) {
	id, err := ParsePendingID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	switch err := do(ctx, id); {
	case errors.Is(err, mailservice.ErrNoSuchChange):
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "there is no such change waiting; it may have reached the server already")
	case errors.Is(err, mailservice.ErrNotASend):
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "only a message being sent can be stopped")
	case err != nil:
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: PendingID{ID: pendingWire(id)}, Answer: done}, nil
}
