// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The Graph path: one Inbox rule of Outwright's, found by its name, first in order and stopping
// the rules after it, moving the blocked senders' mail to Junk; taken away with the last sender.

// errJunkNotHeld is a rule to write before the account's Junk folder (its Graph id) is held: the
// block waits queued for the folders' sync.
var errJunkNotHeld = errors.New("mail: the account's Junk folder is not held yet")

// graphRule is the list in the account's Graph inbox rule.
type graphRule struct {
	c *graph.Client
	// junk is the Junk folder's Graph id, "" while it is not held.
	junk string
	// rule is Outwright's rule as read last, nil for none; fresh while that read (openGraph's) is
	// the one a flush's first read takes.
	rule  *graph.MessageRule
	fresh bool
}

// openGraph is a Graph client of the account's that may read the Inbox's rules: errScriptRefused
// when the account has not consented to them (403 ErrorAccessDenied).
func (b *Blocks) openGraph(ctx context.Context, a model.Account) (blockServer, error) {
	base := ""
	if b.graphBase != nil {
		base = b.graphBase(a)
	}
	if base == "" {
		// The build has no Graph for the account's provider: nothing to keep a rule in.
		return nil, errScriptRefused
	}
	c, err := accounts.GraphClient(ctx, b.accounts, a, base, nil)
	if err != nil {
		return nil, credentialErr(err)
	}
	g := &graphRule{c: c}
	if f, ok := b.junkFolder(ctx, a.ID); ok {
		if id, _, held, err := b.store.GraphFolder(ctx, f.ID); err == nil && held && id != "" {
			g.junk = id
		}
	}
	if _, err := g.read(ctx); err != nil {
		return nil, err
	}
	g.fresh = true
	return g, nil
}

func (g *graphRule) read(ctx context.Context) ([]string, error) {
	if g.fresh {
		// Read as the rule was opened, a moment ago: listed once a flush.
		g.fresh = false
		return g.held(), nil
	}
	rules, err := g.c.MessageRules(ctx)
	if err != nil {
		return nil, refusedGraph(err)
	}
	g.rule = nil
	for i := range rules {
		if rules[i].DisplayName == graphRuleName {
			g.rule = &rules[i]
			break
		}
	}
	return g.held(), nil
}

// held is the addresses in the rule as read last.
func (g *graphRule) held() []string {
	if g.rule == nil {
		return nil
	}
	return g.rule.FromAddresses
}

func (g *graphRule) write(ctx context.Context, addrs []string) error {
	if len(addrs) == 0 {
		if g.rule == nil {
			return nil
		}
		return refusedGraph(g.c.DeleteMessageRule(ctx, g.rule.ID))
	}
	if g.junk == "" {
		return errJunkNotHeld
	}
	r := graph.MessageRule{DisplayName: graphRuleName, Sequence: 1, FromAddresses: addrs, MoveToFolder: g.junk,
		StopProcessingRules: true}
	if g.rule != nil {
		r.ID = g.rule.ID
		return refusedGraph(g.c.UpdateMessageRule(ctx, r))
	}
	_, err := g.c.CreateMessageRule(ctx, r)
	return refusedGraph(err)
}

// regionMayVanish is false: the rule is Outwright's own, gone only when deleted.
func (g *graphRule) regionMayVanish() bool { return false }

func (g *graphRule) close() {}

// refusedGraph is errScriptRefused for a rules call the account's consent does not cover, the
// error as a SyncError otherwise.
func refusedGraph(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, graph.ErrAccessDenied):
		return errors.Join(errScriptRefused, err)
	}
	return graphErr(err)
}
