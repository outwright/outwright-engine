// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// testClock is a clock the test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// grantGate is a gate whose owner answers in a verified app with the answer the test sets, and
// whose grants run on a clock the test moves.
type grantGate struct {
	*gateFixture
	clock *testClock
	app   *testClient
	mu    sync.Mutex
	reply string
	asks  []protocol.Ask
}

func newGrantGate(t *testing.T) *grantGate {
	t.Helper()
	g := &grantGate{gateFixture: newGate(t, true), clock: &testClock{now: time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC)}, reply: protocol.AnswerOK}
	g.s.cfg.Grants = commands.NewGrants(g.clock.Now)
	g.app = dial(t, g.s, answering(func(q protocol.Ask) (protocol.Answer, bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.asks = append(g.asks, q)
		return protocol.Answer{Text: g.reply}, q.Kind == protocol.KindConfirm
	}))
	return g
}

func (g *grantGate) answer(text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reply = text
}

func (g *grantGate) asked() []protocol.Ask {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.asks)
}

var choices = []string{protocol.AnswerOK, protocol.AnswerOKForAWhile, protocol.AnswerAlways, protocol.AnswerCancel}

// An agent's send or delete the owner is asked about offers a while and always beside yes and no;
// an account change and a send that must be asked about offer only yes and no.
func TestAnAgentsSendOffersAWhileAndAlways(t *testing.T) {
	g := newGrantGate(t)
	if _, end := dial(t, g.s).run(sendIn("a1")); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	if _, end := dial(t, g.s).run(protocol.CommandRequest{Command: "test.account"}); end.Type != protocol.TypeResult {
		t.Fatalf("account: got %+v", end)
	}
	asks := g.asked()
	if len(asks) != 2 || !slices.Equal(asks[0].Options, choices) ||
		!slices.Equal(asks[1].Options, []string{protocol.AnswerOK, protocol.AnswerCancel}) {
		t.Fatalf("asks %+v", asks)
	}
}

// A while lets this send go and the next ones in that account without asking, for ten minutes.
func TestAWhileLetsTheAccountsSendsGoForTenMinutes(t *testing.T) {
	g := newGrantGate(t)
	g.answer(protocol.AnswerOKForAWhile)
	agent := dial(t, g.s)
	if _, end := agent.run(sendIn("a1")); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	g.answer(protocol.AnswerCancel)
	g.clock.pass(9 * time.Minute)
	if _, end := agent.run(sendIn("a1")); end.Type != protocol.TypeResult || g.sender.sent.Load() != 2 || len(g.asked()) != 1 {
		t.Fatalf("within the while: got %+v, sent %d, asked %d", end, g.sender.sent.Load(), len(g.asked()))
	}
	// Another account still asks.
	if _, end := agent.run(sendIn("a2")); end.Code != protocol.CodeDeclined {
		t.Fatalf("a2: got %+v", end)
	}
	g.clock.pass(2 * time.Minute)
	if _, end := agent.run(sendIn("a1")); end.Code != protocol.CodeDeclined || g.sender.sent.Load() != 2 {
		t.Fatalf("after the while: got %+v, sent %d", end, g.sender.sent.Load())
	}
}

// A while is for its class: a send's does not let a delete in the account go.
func TestAWhileIsForItsClass(t *testing.T) {
	f, d := newDeleteGate(t)
	clock := &testClock{now: time.Now()}
	f.s.cfg.Grants = commands.NewGrants(clock.Now)
	f.s.cfg.Grants.Grant("A", "send", 10*time.Minute)
	f.s.cfg.Grants.Grant("B", "send", 10*time.Minute)
	f.alert.Allow = false
	if _, end := dial(t, f.s).run(mixedDelete); end.Code != protocol.CodeDeclined || d.deleted.Load() != 0 {
		t.Fatalf("got %+v, deleted %d", end, d.deleted.Load())
	}
	f.s.cfg.Grants.Grant("A", "delete", 10*time.Minute)
	f.s.cfg.Grants.Grant("B", "delete", 10*time.Minute)
	if _, end := dial(t, f.s).run(mixedDelete); end.Type != protocol.TypeResult || d.deleted.Load() != 2 {
		t.Fatalf("got %+v, deleted %d", end, d.deleted.Load())
	}
}

// Never refuses during a while, and a send that must be asked about still asks.
func TestAWhileOverridesNeitherNeverNorAForcedAsk(t *testing.T) {
	g := newGrantGate(t)
	g.s.cfg.Grants.Grant("a1", "send", 10*time.Minute)
	_ = g.rules.SetRule("a1", "send", "never")
	if _, end := dial(t, g.s).run(sendIn("a1")); end.Code != protocol.CodeRefused {
		t.Fatalf("never: got %+v", end)
	}
	_ = g.rules.SetRule("a1", "send", "ask")
	g.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.plain", Title: "Send plain", Group: "Test", Class: protocol.ClassSend,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		Prepare: func(context.Context, commands.Request) (any, error) { return forcedAsk(true), nil },
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Answer: "Sent."}, nil
		},
	})
	g.answer(protocol.AnswerCancel)
	plain := protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}
	if _, end := dial(t, g.s).run(plain); end.Code != protocol.CodeDeclined {
		t.Fatalf("forced: got %+v", end)
	}
	if asks := g.asked(); len(asks) != 1 || len(asks[0].Options) != 2 {
		t.Fatalf("a forced ask offered %+v", asks)
	}
}

// Always lets the send go and sets the account's rule to always.
func TestAlwaysSetsTheAccountsRule(t *testing.T) {
	g := newGrantGate(t)
	g.answer(protocol.AnswerAlways)
	if _, end := dial(t, g.s).run(sendIn("a1")); end.Type != protocol.TypeResult || g.sender.sent.Load() != 1 {
		t.Fatalf("got %+v", end)
	}
	if r, _ := g.rules.Rule("a1", "send"); r != "always" {
		t.Fatalf("rule %q", r)
	}
	if r, _ := g.rules.Rule("a1", "delete"); r != "ask" {
		t.Fatalf("the delete rule changed too: %q", r)
	}
}

// An answer the ask did not offer is a no: always on an account change allows nothing.
func TestAnAnswerNotOfferedIsANo(t *testing.T) {
	g := newGrantGate(t)
	g.answer(protocol.AnswerAlways)
	if _, end := dial(t, g.s).run(protocol.CommandRequest{Command: "test.account"}); end.Code != protocol.CodeDeclined {
		t.Fatalf("got %+v", end)
	}
}

// Setting a rule ends the while of its account and class.
func TestSettingARuleEndsItsWhile(t *testing.T) {
	g := newGrantGate(t)
	g.s.cfg.Grants.Grant("a1", "send", 10*time.Minute)
	g.s.cfg.Grants.Grant("a1", "delete", 10*time.Minute)
	if err := setRule(t, g.app, "gate.a1.send", `"ask"`); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.s.cfg.Grants.Until("a1", "send"); ok {
		t.Fatal("the send's while outlived its rule being set")
	}
	if _, ok := g.s.cfg.Grants.Until("a1", "delete"); !ok {
		t.Fatal("the delete's while ended too")
	}
}

// A send that must be asked about offers only yes and no, also when another account's rule makes
// it a draft.
func TestAForcedAskBesideDraftsOffersOnlyYesAndNo(t *testing.T) {
	g := newGrantGate(t)
	g.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.plain2", Title: "Send plain", Group: "Test", Class: protocol.ClassSend,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		Accounts: func(context.Context, commands.Request) ([]model.AccountID, error) {
			return []model.AccountID{"A", "B"}, nil
		},
		Prepare: func(context.Context, commands.Request) (any, error) { return forcedAsk(true), nil },
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Answer: "Saved."}, nil
		},
	})
	_ = g.rules.SetRule("B", "send", "drafts")
	g.answer(protocol.AnswerAlways)
	dial(t, g.s).run(protocol.CommandRequest{Command: "test.plain2", Params: map[string]string{"account": "A"}})
	if asks := g.asked(); len(asks) != 1 || len(asks[0].Options) != 2 {
		t.Fatalf("asks %+v", asks)
	}
	if r, _ := g.rules.Rule("A", "send"); r != "ask" {
		t.Fatalf("rule %q", r)
	}
}

// failingRules refuses to set a rule for one account.
type failingRules struct {
	*memRules
	fails string
}

func (f failingRules) SetRule(account, class, rule string) error {
	if account == f.fails {
		return errors.New("disk full")
	}
	return f.memRules.SetRule(account, class, rule)
}

// An always that cannot be kept for every account asked about is kept for none.
func TestAnAlwaysKeptForSomeAccountsIsUndone(t *testing.T) {
	f, d := newDeleteGate(t)
	f.s.cfg.Rules = failingRules{memRules: f.rules, fails: "B"}
	if err := f.s.grant(protocol.AnswerAlways, []string{"A", "B"}, "delete"); err == nil {
		t.Fatal("a failed always answered success")
	}
	if r, _ := f.rules.Rule("A", "delete"); r != "ask" || d.deleted.Load() != 0 {
		t.Fatalf("A kept %q", r)
	}
}
