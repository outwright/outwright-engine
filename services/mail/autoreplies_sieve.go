// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/managesieve"
	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/model"
)

// The Sieve paths and JMAP's VacationResponse. On a Sieve path the reply is a region of the active
// script, read and written through the blocked senders' script access (the same turn, the same
// checks); on a JMAP server that also keeps a VacationResponse (Stalwart), one turned on there is
// another app's.

// scriptAccess is the account's active script over ManageSieve or JMAP.
type scriptAccess interface {
	readScript(ctx context.Context) (string, error)
	writeScript(ctx context.Context, content string) error
	extensions() []string
	close()
}

// sieveReply is the automatic reply in the account's script.
type sieveReply struct {
	s       scriptAccess
	account model.Account
	// vacation is the JMAP session's VacationResponse, nil when it keeps none.
	vacation *jmap.Client
	content  string
}

// openManageSieve is the account's script over ManageSieve: errNoSieve when the host has none
// or it takes no vacation.
func (r *AutoReplies) openManageSieve(ctx context.Context, a model.Account) (replyServer, error) {
	m, err := r.blocks.openManageSieveFor(ctx, a, "vacation")
	if err != nil {
		return nil, err
	}
	return &sieveReply{s: m, account: a}, nil
}

// openJMAPSieve is the account's script over JMAP: errNoSieve when the session offers no Sieve
// taking vacation, with whether it offers a VacationResponse.
func (r *AutoReplies) openJMAPSieve(ctx context.Context, a model.Account) (replyServer, bool, error) {
	c, err := r.accounts.JMAP(ctx, a)
	if err != nil {
		if errors.Is(err, jmap.ErrAuth) {
			r.accounts.JMAPRefused(a)
		}
		return nil, false, jmapErr(err)
	}
	s := c.Session()
	if !s.HasSieve() || !hasExtension(s.SieveExtensions, "vacation") {
		return nil, s.HasVacation(), errNoSieve
	}
	srv := &sieveReply{s: &jmapSieve{c: c, exts: s.SieveExtensions}, account: a}
	if s.HasVacation() {
		srv.vacation = c
	}
	return srv, s.HasVacation(), nil
}

func (v *sieveReply) read(ctx context.Context) (replyRead, error) {
	content, err := v.s.readScript(ctx)
	if err != nil {
		return replyRead{}, err
	}
	v.content = content
	exts := v.s.extensions()
	got := replyRead{AutoReplies: model.AutoReplies{CanSchedule: hasExtension(exts, "date") && hasExtension(exts, "relational")}}
	if mine, ok := sieve.ReadVacation(content); ok {
		got.ours, got.Enabled, got.Message, got.Start, got.End = true, true, mine.Message, mine.Start, mine.End
	}
	got.foreign = sieve.ForeignVacation(content)
	if v.vacation != nil && !got.foreign {
		// Another app's VacationResponse, which such a server runs as a script of its own: another
		// app's reply like one in the script, its setting known.
		if other, err := v.vacation.Vacation(ctx); err == nil && other.IsEnabled {
			got.foreign, got.known = true, true
			got.AutoReplySetting = model.AutoReplySetting{Enabled: true, Message: model.AutoReplyMessage(other.TextBody),
				Start: other.FromDate, End: other.ToDate}
		}
	}
	return got, nil
}

func (v *sieveReply) write(ctx context.Context, s model.AutoReplySetting) error {
	var reply *sieve.Vacation
	if s.Enabled {
		reply = &sieve.Vacation{Message: s.Message, From: v.account.Email, Addresses: accountAddresses(v.account)}
		if s.HasPeriod() {
			reply.Start, reply.End = s.Start, s.End
		}
	}
	err := v.s.writeScript(ctx, sieve.ApplyVacation(v.content, reply))
	if errors.Is(err, errScriptRefused) {
		return replyRefused(scriptReason(err))
	}
	return err
}

func (v *sieveReply) close() { v.s.close() }

// scriptReason is a refused script's reason as the server gave it.
func scriptReason(err error) string {
	var ms *managesieve.Refused
	if errors.As(err, &ms) {
		return ms.Text
	}
	var m *jmap.MethodError
	if errors.As(err, &m) {
		return m.Type
	}
	return ""
}

// accountAddresses is every address of the account: its own first, then its extra ones.
func accountAddresses(a model.Account) []string {
	out := []string{a.Email}
	for _, s := range a.Addresses {
		if s.Email != "" && s.Email != a.Email {
			out = append(out, s.Email)
		}
	}
	return out
}

// vacationReply is the account's JMAP VacationResponse.
type vacationReply struct {
	c *jmap.Client
	// text is the reply's text as read last.
	text string
}

// openVacation is the account's JMAP VacationResponse.
func (r *AutoReplies) openVacation(ctx context.Context, a model.Account) (replyServer, error) {
	c, err := r.accounts.JMAP(ctx, a)
	if err != nil {
		return nil, jmapErr(err)
	}
	if !c.Session().HasVacation() {
		return nil, errNoSieve
	}
	return &vacationReply{c: c}, nil
}

func (v *vacationReply) read(ctx context.Context) (replyRead, error) {
	got, err := v.c.Vacation(ctx)
	if err != nil {
		return replyRead{}, jmapErr(err)
	}
	// The text as Outwright keeps a message, so one only switched is not taken for one changed.
	v.text = model.AutoReplyMessage(got.TextBody)
	return replyRead{AutoReplies: model.AutoReplies{CanSchedule: true, AutoReplySetting: model.AutoReplySetting{
		Enabled: got.IsEnabled, Message: v.text, Start: got.FromDate, End: got.ToDate}}}, nil
}

func (v *vacationReply) write(ctx context.Context, s model.AutoReplySetting) error {
	err := v.c.SetVacation(ctx, jmap.VacationResponse{IsEnabled: s.Enabled, FromDate: s.Start, ToDate: s.End,
		TextBody: s.Message}, s.Message != v.text)
	var m *jmap.MethodError
	if errors.As(err, &m) {
		return replyRefused(m.Type)
	}
	if err != nil {
		return jmapErr(err)
	}
	return nil
}

func (v *vacationReply) close() {}
