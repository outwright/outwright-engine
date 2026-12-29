// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	stdhtml "html"
	"strings"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The Graph path: the mailbox's automatic replies. Graph keeps them as HTML: the owner's text is
// written escaped, one line to a <br>, and a message read is shown as text; a message the owner
// did not change is never written back, so one formatted elsewhere keeps its formatting.

// graphReply is the account's automatic replies over Graph.
type graphReply struct {
	c *graph.Client
	// audience is whether the account has an organization (a work or school account).
	audience bool
	// last is the setting as read last, and the texts its messages read as.
	last               graph.AutomaticReplies
	internal, external string
	readAudience       model.AutoReplyAudience
}

// openGraph is a Graph client of the account's.
func (r *AutoReplies) openGraph(ctx context.Context, a model.Account) (replyServer, error) {
	base := ""
	if r.graphBase != nil {
		base = r.graphBase(a)
	}
	if base == "" {
		return nil, errNoSieve
	}
	c, err := accounts.GraphClient(ctx, r.accounts, a, base, nil)
	if err != nil {
		return nil, credentialErr(err)
	}
	return &graphReply{c: c, audience: a.Tenant != "" && a.Tenant != graphConsumerTenant}, nil
}

func (g *graphReply) read(ctx context.Context) (replyRead, error) {
	got, err := g.c.AutomaticReplies(ctx)
	if errors.Is(err, graph.ErrAccessDenied) {
		return replyRead{}, errors.Join(errReplySignIn, err)
	}
	if err != nil {
		return replyRead{}, graphErr(err)
	}
	g.last = got
	g.internal, g.external = replyText(got.InternalHTML), replyText(got.ExternalHTML)
	g.readAudience = audienceOf(got.ExternalAudience)
	s := model.AutoReplySetting{Enabled: got.Status != "" && got.Status != "disabled", Message: g.internal}
	if got.Status == "scheduled" {
		s.Start, s.End = got.Start, got.End
	}
	if g.audience {
		s.Audience = g.readAudience
		if g.external != g.internal {
			s.ExternalMessage = g.external
		}
	}
	return replyRead{AutoReplies: model.AutoReplies{AutoReplySetting: s, CanSchedule: true, CanAudience: g.audience}}, nil
}

func (g *graphReply) write(ctx context.Context, s model.AutoReplySetting) error {
	p := graph.AutomaticRepliesPatch{Status: "disabled"}
	switch {
	case s.Enabled && s.HasPeriod():
		p.Status, p.Start, p.End = "scheduled", s.Start, s.End
	case s.Enabled:
		p.Status = "alwaysEnabled"
	}
	if s.Message != g.internal {
		h := replyHTML(s.Message)
		p.InternalHTML = &h
	}
	external := s.Message
	if g.audience {
		if s.Audience != g.readAudience && s.Audience != "" {
			p.ExternalAudience = graphAudience(s.Audience)
		}
		if s.ExternalMessage != "" {
			external = s.ExternalMessage
		}
	}
	if external != g.external {
		h := replyHTML(external)
		p.ExternalHTML = &h
	}
	err := g.c.SetAutomaticReplies(ctx, p)
	var e *graph.Error
	switch {
	case errors.Is(err, graph.ErrAccessDenied):
		return errors.Join(errReplySignIn, err)
	case errors.As(err, &e) && e.Kind == graph.KindStatus && e.Status == 400:
		return replyRefused(e.Code)
	case err != nil:
		return graphErr(err)
	}
	return nil
}

func (g *graphReply) close() {}

// replyText is a reply message's HTML as the owner's text.
func replyText(h string) string {
	if strings.TrimSpace(h) == "" {
		return ""
	}
	return model.AutoReplyMessage(strings.TrimSpace(mime.Text(h)))
}

// replyHTML is the owner's text as a reply message's HTML: escaped, one line to a <br>.
func replyHTML(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = stdhtml.EscapeString(l)
	}
	return strings.Join(lines, "<br>")
}

// audienceOf is Graph's externalAudience as the owner's audience.
func audienceOf(a string) model.AutoReplyAudience {
	switch a {
	case "none":
		return model.AutoReplyAudienceOrganization
	case "contactsOnly":
		return model.AutoReplyAudienceContacts
	}
	return model.AutoReplyAudienceAll
}

// graphAudience is the owner's audience as Graph's externalAudience.
func graphAudience(a model.AutoReplyAudience) string {
	switch a {
	case model.AutoReplyAudienceOrganization:
		return "none"
	case model.AutoReplyAudienceContacts:
		return "contactsOnly"
	}
	return "all"
}
