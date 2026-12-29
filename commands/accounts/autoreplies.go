// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// AutoRepliesAnswer is an account's automatic replies (L73): the owner's setting, and what its
// server allows. Path "none" is an account whose server keeps none; "" one not looked at yet.
type AutoRepliesAnswer struct {
	Account         string `json:"account"`
	Enabled         bool   `json:"enabled"`
	Message         string `json:"message"`
	ExternalMessage string `json:"externalMessage,omitempty"`
	Audience        string `json:"audience,omitempty"`
	Start           string `json:"start,omitempty"`
	End             string `json:"end,omitempty"`
	SetElsewhere    bool   `json:"setElsewhere,omitempty"`
	ReplacedByOther bool   `json:"replacedByOther,omitempty"`
	NeedsSignIn     bool   `json:"needsSignIn,omitempty"`
	CanSchedule     bool   `json:"canSchedule,omitempty"`
	CanAudience     bool   `json:"canAudience,omitempty"`
	Refused         string `json:"refused,omitempty"`
	// Pending is a change not yet on the server.
	Pending bool   `json:"pending,omitempty"`
	Path    string `json:"path"`
}

// autoRepliesTrusted is what the answer says that no one else wrote: not the messages (which
// another app may have set) or a server's reason.
var autoRepliesTrusted = []string{"account", "enabled", "audience", "start", "end", "setElsewhere", "replacedByOther",
	"needsSignIn", "canSchedule", "canAudience", "pending", "path"}

// AutoReplies is accounts.autoreplies (read) and accounts.autoreplies.set (accounts: an agent's
// call is asked of the owner, since the reply goes to anyone who writes).
func AutoReplies(d Deps) []commands.Spec {
	account := protocol.Param{Name: "account", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount,
		Help: "The account: its address or name, such as me@example.org"}
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "accounts.autoreplies", CLIPath: "accounts autoreplies", Title: "Automatic replies", Group: group,
				Summary: "An account's automatic replies (out of office): on or off, the message, the time period, and what its server allows.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{account},
				Trusted: autoRepliesTrusted,
			},
			Run: d.autoReplies,
		},
		{
			Command: protocol.Command{
				Name: "accounts.autoreplies.set", CLIPath: "accounts autoreplies set", Title: "Set automatic replies", Group: group,
				Summary: "Turn an account's automatic replies (out of office) on or off, with their message and, where the server allows, a time period; the server sends them.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{account,
					{Name: "enabled", Kind: protocol.KindBool, Required: true, Help: "On (yes) or off (no)"},
					{Name: "message", Kind: protocol.KindString, Help: "The reply's text"},
					{Name: "start", Kind: protocol.KindDate, Help: "When the replies start: 2026-12-20 or 2026-12-20T09:00:00; with end"},
					{Name: "end", Kind: protocol.KindDate, Help: "When they stop; with start"},
					{Name: "audience", Kind: protocol.KindString, Choices: []string{"all", "organization", "contacts"},
						Help: "Microsoft work accounts: who outside the organization gets a reply"},
					{Name: "external_message", Kind: protocol.KindString,
						Help: "Microsoft work accounts: a different reply for people outside the organization"},
				},
				Trusted: autoRepliesTrusted,
			},
			Run: d.setAutoReplies,
		},
	}
}

func (d Deps) autoReplies(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	held, err := d.Mail.AutoReplies().Get(ctx, string(a.ID))
	if err != nil {
		return commands.Result{Log: []any{"cause", err.Error()}}, errors.New("the automatic replies could not be read")
	}
	return commands.Result{Payload: autoRepliesAnswer(a.ID, held), Answer: autoRepliesSaid(held)}, nil
}

func (d Deps) setAutoReplies(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	held, err := d.Mail.AutoReplies().Get(ctx, string(a.ID))
	if err != nil {
		return commands.Result{Log: []any{"cause", err.Error()}}, errors.New("the automatic replies could not be read")
	}
	// What the call leaves out stays as held: turning off keeps the message for next time.
	s := held.AutoReplySetting
	s.Enabled = req.Params["enabled"] == protocol.BoolYes
	if v, ok := req.Params["message"]; ok {
		s.Message = v
	}
	if v, ok := req.Params["external_message"]; ok {
		s.ExternalMessage = v
	}
	if v, ok := req.Params["audience"]; ok {
		s.Audience = model.AutoReplyAudience(v)
	}
	startText, endText := strings.TrimSpace(req.Params["start"]), strings.TrimSpace(req.Params["end"])
	if (startText == "") != (endText == "") {
		return commands.Result{}, commands.Fail(protocol.CodeInvalidInput, "give both a start and an end, or neither")
	}
	if startText != "" {
		if s.Start, err = whenOf(startText); err == nil {
			s.End, err = whenOf(endText)
		}
		if err != nil || !s.End.After(s.Start) {
			return commands.Result{}, commands.Fail(protocol.CodeInvalidInput, "the end must come after the start")
		}
	}
	err = d.Mail.AutoReplies().Set(ctx, string(a.ID), s)
	switch {
	case errors.Is(err, mailservice.ErrAutoReplyEmpty):
		return commands.Result{}, commands.Fail(protocol.CodeInvalidInput, "an automatic reply needs a message")
	case errors.Is(err, mailservice.ErrAutoReplyUnsupported):
		return commands.Result{}, commands.Fail(protocol.CodeInvalidInput, "the account's server cannot keep that automatic reply")
	case err != nil:
		return commands.Result{Log: []any{"cause", err.Error()}}, errors.New("the automatic replies could not be kept")
	}
	held, err = d.Mail.AutoReplies().Get(ctx, string(a.ID))
	if err != nil {
		return commands.Result{Log: []any{"cause", err.Error()}}, errors.New("the automatic replies could not be read")
	}
	return commands.Result{Payload: autoRepliesAnswer(a.ID, held), Answer: autoRepliesSaid(held)}, nil
}

// whenOf is a date param as a time: a day at its start, a wall time, or an RFC 3339 time, in the
// owner's zone where it names none.
func whenOf(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation(protocol.WallTime, s, time.Local); err == nil {
		return t, nil
	}
	return time.ParseInLocation(time.DateOnly, s, time.Local)
}

func autoRepliesAnswer(account model.AccountID, a model.AutoReplies) AutoRepliesAnswer {
	out := AutoRepliesAnswer{Account: string(account), Enabled: a.Enabled, Message: a.Message,
		ExternalMessage: a.ExternalMessage, Audience: string(a.Audience), SetElsewhere: a.SetElsewhere,
		ReplacedByOther: a.ReplacedByOther, NeedsSignIn: a.NeedsSignIn, CanSchedule: a.CanSchedule,
		CanAudience: a.CanAudience, Refused: a.Refused, Pending: a.Pending, Path: string(a.Path)}
	if a.HasPeriod() {
		out.Start, out.End = a.Start.UTC().Format(time.RFC3339), a.End.UTC().Format(time.RFC3339)
	}
	return out
}

func autoRepliesSaid(a model.AutoReplies) string {
	switch {
	case a.Path == model.AutoReplyPathNone:
		return "The account's server keeps no automatic replies."
	case a.SetElsewhere:
		return "Automatic replies are set up on the server by another app."
	case a.Enabled:
		return "Automatic replies are on."
	}
	return "Automatic replies are off."
}
