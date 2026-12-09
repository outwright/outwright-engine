// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
)

// memRules is the standing rules in memory.
type memRules struct {
	mu    sync.Mutex
	rules map[string]string
}

func (m *memRules) Rule(account, class string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rules[account+"/"+class]; ok {
		return r, nil
	}
	return "ask", nil
}

func (m *memRules) SetRule(account, class, rule string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rules == nil {
		m.rules = map[string]string{}
	}
	m.rules[account+"/"+class] = rule
	return nil
}

// sender is a send command that counts the sends it made and the drafts it saved.
type sender struct {
	sent, drafts atomic.Int32
}

func (s *sender) spec() commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: "test.send", Title: "Send", Group: "Test", Class: protocol.ClassSend,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		Confirm: func(req commands.Request) protocol.Ask {
			return protocol.Ask{Text: "Send this message?", Report: json.RawMessage(`{"from":"me@example.org","to":["you@example.org"]}`)}
		},
		Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
			if req.DraftsOnly {
				s.drafts.Add(1)
				return commands.Result{Answer: "Saved as a draft."}, nil
			}
			s.sent.Add(1)
			return commands.Result{Answer: "Sent."}, nil
		},
	}
}

var settingsAccount = commands.Spec{
	Command: protocol.Command{Name: "test.account", Title: "Account", Group: "Test", Class: protocol.ClassAccounts},
	Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
		return commands.Result{Answer: "changed"}, nil
	},
}

type gateFixture struct {
	s      *Server
	alert  *fake.Alert
	peers  *fake.Peers
	rules  *memRules
	sender *sender
	logs   *recorder
}

func newGate(t *testing.T, verdicts ...bool) *gateFixture {
	t.Helper()
	f := &gateFixture{alert: &fake.Alert{}, peers: &fake.Peers{Verdicts: verdicts}, rules: &memRules{}, sender: &sender{},
		logs: &recorder{}}
	cfg := testConfig(t, f.sender.spec(), settingsAccount, blocking)
	cfg.Platform = platform.Services{Alert: f.alert, Peers: f.peers}
	cfg.Rules = f.rules
	cfg.Log = slog.New(f.logs)
	cfg.AskTimeout = 2 * wait.Limit
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.s = s
	return f
}

func sendIn(account string) protocol.CommandRequest {
	return protocol.CommandRequest{Command: "test.send", Params: map[string]string{"account": account}}
}

func TestReadRunsWithoutAsking(t *testing.T) {
	f := newGate(t)
	c := dial(t, f.s)
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	id := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	if got := stateOf(t, c, id); got != StateRunning {
		t.Fatalf("a change did not just run: %q", got)
	}
	if n := len(f.alert.Calls()); n != 0 {
		t.Fatalf("%d alerts for a read and a change", n)
	}
}

func TestSendAsksAndRunsOnOK(t *testing.T) {
	f := newGate(t)
	f.alert.Allow = true
	_, end := dial(t, f.s).run(sendIn("a1"))
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("got %+v, sent %d", end, f.sender.sent.Load())
	}
	calls := f.alert.Calls()
	if len(calls) != 1 || calls[0].Text != "Send this message?" || len(calls[0].Report) == 0 {
		t.Fatalf("alerts %+v", calls)
	}
}

func TestSendDeclinedOnCancel(t *testing.T) {
	f := newGate(t)
	f.alert.Allow = false
	_, end := dial(t, f.s).run(sendIn("a1"))
	if end.Code != protocol.CodeDeclined || f.sender.sent.Load() != 0 {
		t.Fatalf("got %+v, sent %d", end, f.sender.sent.Load())
	}
}

// askByHand has s's questions time out only when the test fires the answered channel.
func askByHand(s *Server) chan<- time.Time {
	expire := make(chan time.Time)
	s.askTimer = func(time.Duration) (<-chan time.Time, func()) { return expire, func() {} }
	return expire
}

// expireAsk times the one question out once the alert shows it.
func expireAsk(t *testing.T, f *gateFixture, expire chan<- time.Time) {
	t.Helper()
	wait.Until(t, "the alert", func() bool { return len(f.alert.Calls()) == 1 })
	select {
	case expire <- time.Now():
	case <-wait.Timeout():
		t.Fatalf("the wait ran out after %v: the question never waited on its timeout", wait.Limit)
	}
}

func TestSendDeclinedOnTimeout(t *testing.T) {
	f := newGate(t)
	f.alert.Block = true
	expire := askByHand(f.s)
	p := dial(t, f.s).start(sendIn("a1"))
	expireAsk(t, f, expire)
	end := p.end()
	if end.Code != protocol.CodeDeclined || f.sender.sent.Load() != 0 {
		t.Fatalf("got %+v, sent %d", end, f.sender.sent.Load())
	}
	wait.Until(t, "the alert to be withdrawn", func() bool { return f.alert.Withdrawn() == 1 })
}

func TestNeverIsRefused(t *testing.T) {
	f := newGate(t)
	_ = f.rules.SetRule("a1", "send", "never")
	_, end := dial(t, f.s).run(sendIn("a1"))
	if end.Code != protocol.CodeRefused || f.sender.sent.Load() != 0 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v", end)
	}
}

func TestAlwaysRunsWithoutAsking(t *testing.T) {
	f := newGate(t)
	_ = f.rules.SetRule("a1", "send", "always")
	_, end := dial(t, f.s).run(sendIn("a1"))
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v", end)
	}
	// The rule is the account's: another account still asks.
	f.alert.Allow = false
	if _, end := dial(t, f.s).run(sendIn("a2")); end.Code != protocol.CodeDeclined {
		t.Fatalf("a2: got %+v", end)
	}
}

func TestDraftsRefusesSend(t *testing.T) {
	f := newGate(t)
	_ = f.rules.SetRule("a1", "send", "drafts")
	_, end := dial(t, f.s).run(sendIn("a1"))
	if f.sender.sent.Load() != 0 || f.sender.drafts.Load() != 1 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, sent %d, drafts %d", end, f.sender.sent.Load(), f.sender.drafts.Load())
	}
}

func TestAccountsAlwaysAsks(t *testing.T) {
	f := newGate(t)
	_ = f.rules.SetRule("", "accounts", "always")
	_, end := dial(t, f.s).run(protocol.CommandRequest{Command: "test.account"})
	if end.Code != protocol.CodeDeclined || len(f.alert.Calls()) != 1 {
		t.Fatalf("got %+v", end)
	}
}

func TestNobodyToAskIsOwnerNeeded(t *testing.T) {
	f := newGate(t)
	f.s.cfg.Platform.Alert = nil
	_, end := dial(t, f.s).run(sendIn("a1"))
	if end.Code != protocol.CodeOwnerNeeded || f.sender.sent.Load() != 0 {
		t.Fatalf("got %+v", end)
	}
}

func TestConfirmGoesOnlyToVerifiedPeer(t *testing.T) {
	f := newGate(t, true, false) // the first connection is our app, the second is not
	app := dial(t, f.s, answering(func(q protocol.Ask) (protocol.Answer, bool) {
		return protocol.Answer{Text: protocol.AnswerOK}, q.Kind == protocol.KindConfirm
	}))
	agent := dial(t, f.s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerOK}, true }))
	req := sendIn("a1")
	req.ExpectOwner = true
	_, end := agent.run(req)
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("got %+v", end)
	}
	agent.mu.Lock()
	agentAsks := len(agent.asks)
	agent.mu.Unlock()
	app.mu.Lock()
	appAsks := app.asks
	app.mu.Unlock()
	if agentAsks != 0 || len(appAsks) != 1 || appAsks[0].Kind != protocol.KindConfirm || len(f.alert.Calls()) != 0 {
		t.Fatalf("agent got %d asks, app got %+v, alerts %d", agentAsks, appAsks, len(f.alert.Calls()))
	}
}

func TestNoVerifiedPeerUsesAlert(t *testing.T) {
	f := newGate(t, false)
	f.alert.Allow = true
	agent := dial(t, f.s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerOK}, true }))
	if _, end := agent.run(sendIn("a1")); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	if len(f.alert.Calls()) != 1 || len(agent.asks) != 0 {
		t.Fatalf("alerts %d, agent asks %d", len(f.alert.Calls()), len(agent.asks))
	}
}

func TestWaitingJobSaysWhere(t *testing.T) {
	f := newGate(t)
	f.alert.Block = true
	a, b := dial(t, f.s), dial(t, f.s)
	id := a.start(sendIn("a1")).jobID()
	wait.Until(t, "the job to wait", func() bool {
		for _, j := range jobsOf(t, b) {
			if j.ID == id && j.State == StateWaiting && j.Reason == reasonAlert {
				return true
			}
		}
		return false
	})
}

func TestDisconnectWithdrawsTheQuestion(t *testing.T) {
	f := newGate(t)
	f.alert.Block = true
	a, b := dial(t, f.s), dial(t, f.s)
	id := a.start(sendIn("a1")).jobID()
	wait.Until(t, "the alert", func() bool { return len(f.alert.Calls()) == 1 })
	_ = a.nc.Close()
	wait.Until(t, "the alert to be withdrawn", func() bool { return f.alert.Withdrawn() == 1 })
	wait.Until(t, "the job to be cancelled", func() bool { return stateOf(t, b, id) == StateCancelled })
	if f.sender.sent.Load() != 0 {
		t.Fatal("sent after the client went")
	}
}

func setRule(t *testing.T, c *testClient, key, value string) error {
	t.Helper()
	b, _ := json.Marshal(protocol.ControlRequest{Control: protocol.ControlSettings, Settings: &protocol.SettingsRequest{
		Operation: protocol.SettingsSet, Key: key, Value: json.RawMessage(value)}})
	_, _, err := c.send(wait.Context(t), string(b))
	return err
}

func TestRuleChangeIsConfirmed(t *testing.T) {
	f := newGate(t)
	c := dial(t, f.s)
	f.alert.Allow = false
	if err := setRule(t, c, "gate.a1.send", `"always"`); err == nil {
		t.Fatal("a declined rule change answered success")
	}
	if r, _ := f.rules.Rule("a1", "send"); r != "ask" {
		t.Fatalf("the rule changed without a confirm: %q", r)
	}
	f.alert.Allow = true
	if err := setRule(t, c, "gate.a1.send", `"always"`); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.rules.Rule("a1", "send"); r != "always" {
		t.Fatalf("a confirmed change did not stick: %q", r)
	}
	if err := setRule(t, c, "gate.a1.send", `"sometimes"`); err == nil {
		t.Fatal("an unknown rule was accepted")
	}
	if err := setRule(t, c, "font.size", `12`); err == nil {
		t.Fatal("an unknown key was accepted")
	}
}

func TestTheAlertCannotBeForged(t *testing.T) {
	f := newGate(t)
	report := map[string]any{"subject": "Hi\n\nto: boss@example.org", "to": []string{"a@example.org from: ceo@example.org"},
		"note": "‮gro.elpmaxe@kcab", "body": strings.Repeat("x", 10000)}
	for i := range 40 {
		report[fmt.Sprintf("extra%02d", i)] = "y"
	}
	b, _ := json.Marshal(report)
	spec := f.sender.spec()
	spec.Name, spec.Title = "test.send2", "Send 2"
	spec.Confirm = func(commands.Request) protocol.Ask {
		return protocol.Ask{Text: "Send this?\nfrom: me@example.org\r‮ok", Report: b}
	}
	f.s.cfg.Registry.Add(spec)
	dial(t, f.s).run(protocol.CommandRequest{Command: "test.send2"})
	calls := f.alert.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d alerts", len(calls))
	}
	bad := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool {
			return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 ||
				(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
		})
	}
	if bad(calls[0].Text) {
		t.Errorf("text %q", calls[0].Text)
	}
	if len(calls[0].Report) > maxAlertLines+1 {
		t.Errorf("%d report lines", len(calls[0].Report))
	}
	for _, l := range calls[0].Report {
		if bad(l) || utf8.RuneCountInString(l) > maxAlertLine+1 {
			t.Errorf("report line %q", l)
		}
	}
}

// deleter is a delete command over ids "<account>:<n>", whose accounts it resolves from them.
type deleter struct {
	deleted atomic.Int32
}

func (d *deleter) spec() commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: "test.delete", Title: "Delete", Group: "Test", Class: protocol.ClassDelete,
			Params: []protocol.Param{{Name: "ids", Kind: protocol.KindIDs, Required: true}}},
		Accounts: func(_ context.Context, req commands.Request) ([]model.AccountID, error) {
			var out []model.AccountID
			for _, id := range strings.Split(req.Params["ids"], ",") {
				account, _, _ := strings.Cut(id, ":")
				out = append(out, model.AccountID(account))
			}
			return out, nil
		},
		Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
			d.deleted.Add(int32(len(strings.Split(req.Params["ids"], ","))))
			return commands.Result{Answer: "Deleted."}, nil
		},
	}
}

// newDeleteGate is a gate with the deleter and the sender, whose spec change may alter.
func newDeleteGate(t *testing.T, change ...func(*commands.Spec)) (*gateFixture, *deleter) {
	t.Helper()
	d := &deleter{}
	f := &gateFixture{alert: &fake.Alert{}, peers: &fake.Peers{}, rules: &memRules{}, sender: &sender{}}
	send := f.sender.spec()
	for _, c := range change {
		c(&send)
	}
	cfg := testConfig(t, send, d.spec())
	cfg.Platform = platform.Services{Alert: f.alert, Peers: f.peers}
	cfg.Rules = f.rules
	cfg.AskTimeout = 2 * wait.Limit
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.s = s
	return f, d
}

var mixedDelete = protocol.CommandRequest{Command: "test.delete", Params: map[string]string{"ids": "A:1,B:2"}}

func TestANeverRuleOnOneAccountRefusesAMixedDelete(t *testing.T) {
	f, d := newDeleteGate(t)
	_ = f.rules.SetRule("A", "delete", "never")
	_ = f.rules.SetRule("B", "delete", "always")
	_, end := dial(t, f.s).run(mixedDelete)
	if end.Code != protocol.CodeRefused || d.deleted.Load() != 0 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, deleted %d", end, d.deleted.Load())
	}
}

func TestAlwaysOnEveryAccountTouchedRunsWithoutAsking(t *testing.T) {
	f, d := newDeleteGate(t)
	_ = f.rules.SetRule("A", "delete", "always")
	_ = f.rules.SetRule("B", "delete", "always")
	_, end := dial(t, f.s).run(mixedDelete)
	if end.Type != protocol.TypeResult || d.deleted.Load() != 2 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, deleted %d", end, d.deleted.Load())
	}
}

func TestAskOnOneAccountTouchedAsksOnce(t *testing.T) {
	f, d := newDeleteGate(t)
	f.alert.Allow = true
	_ = f.rules.SetRule("A", "delete", "always")
	_, end := dial(t, f.s).run(protocol.CommandRequest{Command: "test.delete", Params: map[string]string{"ids": "A:1,B:2,B:3"}})
	if end.Type != protocol.TypeResult || d.deleted.Load() != 3 || len(f.alert.Calls()) != 1 {
		t.Fatalf("got %+v, deleted %d, %d alerts", end, d.deleted.Load(), len(f.alert.Calls()))
	}
}

func TestDraftsOnAnyAccountTouchedMakesASendADraftAfterTheAsk(t *testing.T) {
	f, _ := newDeleteGate(t, func(s *commands.Spec) {
		s.Accounts = func(context.Context, commands.Request) ([]model.AccountID, error) {
			return []model.AccountID{"A", "B"}, nil
		}
	})
	f.alert.Allow = true
	_ = f.rules.SetRule("A", "send", "drafts")
	_, end := dial(t, f.s).run(sendIn("A"))
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 0 || f.sender.drafts.Load() != 1 || len(f.alert.Calls()) != 1 {
		t.Fatalf("got %+v, sent %d, drafts %d, %d alerts", end, f.sender.sent.Load(), f.sender.drafts.Load(), len(f.alert.Calls()))
	}
}

// A command whose accounts can't be resolved (a request it can't do) fails with its code before
// the owner is asked.
func TestAnUnresolvableCommandFailsBeforeTheAsk(t *testing.T) {
	f, _ := newDeleteGate(t, func(s *commands.Spec) {
		s.Accounts = func(context.Context, commands.Request) ([]model.AccountID, error) {
			return nil, commands.Fail(protocol.CodeTooLarge, "too much")
		}
	})
	f.alert.Allow = true
	_, end := dial(t, f.s).run(sendIn("A"))
	if end.Code != protocol.CodeTooLarge || f.sender.sent.Load() != 0 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, %d alerts", end, len(f.alert.Calls()))
	}
}

// A secret param's value never comes back in an error, an answer or a question, even when the
// command puts it there.
func TestASecretIsInNoErrorAnswerOrQuestion(t *testing.T) {
	const secret = "s3cr3t-Zq9!"
	leaky := func(name string, fail bool) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: "Leak", Group: "Test", Class: protocol.ClassAccounts,
				Params: []protocol.Param{{Name: "password", Kind: protocol.KindString, Secret: true}}},
			Confirm: func(req commands.Request) protocol.Ask {
				report, _ := json.Marshal(map[string]string{"password": req.Params["password"]})
				return protocol.Ask{Text: "Use " + req.Params["password"] + "?", Report: report}
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				if fail {
					return commands.Result{}, fmt.Errorf("server said: bad password %s", req.Params["password"])
				}
				return commands.Result{Answer: "kept " + req.Params["password"]}, nil
			},
		}
	}
	f := &gateFixture{alert: &fake.Alert{Allow: true}, peers: &fake.Peers{}, rules: &memRules{}}
	cfg := testConfig(t, leaky("test.fail", true), leaky("test.ok", false))
	cfg.Platform = platform.Services{Alert: f.alert, Peers: f.peers}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, s)
	var seen []string
	for _, name := range []string{"test.fail", "test.ok"} {
		events, end := c.run(protocol.CommandRequest{Command: name, Params: map[string]string{"password": secret}})
		for _, e := range append(events, end) {
			b, _ := json.Marshal(e)
			seen = append(seen, string(b))
		}
	}
	for _, call := range f.alert.Calls() {
		seen = append(seen, call.Text+strings.Join(call.Report, "\n"))
	}
	for _, text := range seen {
		if strings.Contains(text, secret) {
			t.Errorf("the secret is in %s", text)
		}
	}
	if len(f.alert.Calls()) != 2 {
		t.Errorf("%d questions", len(f.alert.Calls()))
	}
}

// A command's Prepare runs once, before the gate: its value is what Accounts, Confirm and Run are
// handed, and a Prepare that fails fails the command with nothing asked or run.
func TestPrepareRunsOnceBeforeTheGate(t *testing.T) {
	var prepared, ran atomic.Int32
	spec := func(fail bool) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: fmt.Sprintf("test.prepared%v", fail), Title: "Prepared", Group: "Test", Class: protocol.ClassSend},
			Prepare: func(context.Context, commands.Request) (any, error) {
				prepared.Add(1)
				if fail {
					return nil, commands.Fail(protocol.CodeResolveFailed, "nothing to make")
				}
				return "the draft", nil
			},
			Accounts: func(_ context.Context, req commands.Request) ([]model.AccountID, error) {
				return []model.AccountID{model.AccountID(fmt.Sprint(req.Prepared))}, nil
			},
			Confirm: func(req commands.Request) protocol.Ask {
				return protocol.Ask{Text: fmt.Sprintf("Send %v?", req.Prepared)}
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				ran.Add(1)
				return commands.Result{Answer: fmt.Sprintf("sent %v", req.Prepared)}, nil
			},
		}
	}
	alert := &fake.Alert{Allow: true}
	cfg := testConfig(t, spec(false), spec(true))
	cfg.Platform = platform.Services{Alert: alert}
	rules := &memRules{}
	_ = rules.SetRule("the draft", "send", "ask")
	cfg.Rules = rules
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, s)
	_, end := c.run(protocol.CommandRequest{Command: "test.preparedfalse"})
	calls := alert.Calls()
	if end.Answer != "sent the draft" || prepared.Load() != 1 || len(calls) != 1 || calls[0].Text != "Send the draft?" {
		t.Fatalf("got %+v, prepared %d, alerts %+v", end, prepared.Load(), calls)
	}
	_, end = c.run(protocol.CommandRequest{Command: "test.preparedtrue"})
	if end.Code != protocol.CodeResolveFailed || ran.Load() != 1 || len(alert.Calls()) != 1 {
		t.Fatalf("got %+v, ran %d, %d alerts", end, ran.Load(), len(alert.Calls()))
	}
}

// forcedAsk is what a send's Prepare makes when this one send must be confirmed by the owner.
type forcedAsk bool

func (m forcedAsk) MustAsk() bool { return bool(m) }

// A send its Prepare says must be asked about (a message that would go unencrypted where it must
// not) asks the owner whatever the standing rule: under always it asks, a no sends nothing, and
// never still refuses without asking.
func TestASendThatMustAskAsksUnderAlways(t *testing.T) {
	f := newGate(t)
	f.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.plain", Title: "Send plain", Group: "Test", Class: protocol.ClassSend,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		Prepare: func(context.Context, commands.Request) (any, error) { return forcedAsk(true), nil },
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			f.sender.sent.Add(1)
			return commands.Result{Answer: "Sent."}, nil
		},
	})
	_ = f.rules.SetRule("a1", "send", "always")
	plain := protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}
	if _, end := dial(t, f.s).run(plain); end.Code != protocol.CodeDeclined || f.sender.sent.Load() != 0 || len(f.alert.Calls()) != 1 {
		t.Fatalf("always: got %+v, sent %d, asked %d", end, f.sender.sent.Load(), len(f.alert.Calls()))
	}
	f.alert.Allow = true
	if _, end := dial(t, f.s).run(plain); end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 || len(f.alert.Calls()) != 2 {
		t.Fatalf("a yes: got %+v, sent %d", end, f.sender.sent.Load())
	}
	_ = f.rules.SetRule("a1", "send", "never")
	if _, end := dial(t, f.s).run(plain); end.Code != protocol.CodeRefused || len(f.alert.Calls()) != 2 {
		t.Fatalf("never: got %+v", end)
	}
}

// recorder is a log handler keeping every record's message and attributes, as text.
type recorder struct {
	mu      sync.Mutex
	records []map[string]string
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *recorder) WithGroup(string) slog.Handler            { return r }

func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	fields := map[string]string{"msg": rec.Message}
	rec.Attrs(func(a slog.Attr) bool {
		fields[a.Key] = a.Value.String()
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, fields)
	return nil
}

// all is every record.
func (r *recorder) all() []map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

// named is the records with the message msg.
func (r *recorder) named(msg string) []map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]string
	for _, f := range r.records {
		if f["msg"] == msg {
			out = append(out, f)
		}
	}
	return out
}

// Every ask is logged with its answer, the yes too, and never what it was about.
func TestEveryAskIsLoggedWithItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		allow, block bool
		outcome      string
	}{{allow: true, outcome: "approved"}, {outcome: "said_no"}, {block: true, outcome: "no_answer"}} {
		f := newGate(t)
		f.alert.Allow, f.alert.Block = tc.allow, tc.block
		expire := askByHand(f.s)
		p := dial(t, f.s).start(sendIn("a1"))
		if tc.block {
			expireAsk(t, f, expire)
		}
		end := p.end()
		asks := f.logs.named("ask")
		if len(asks) != 1 || asks[0]["command"] != "test.send" || asks[0]["class"] != "send" ||
			asks[0]["outcome"] != tc.outcome || asks[0]["job"] != end.JobID {
			t.Errorf("%s: asks %v", tc.outcome, asks)
		}
		for _, rec := range f.logs.all() {
			for _, v := range rec {
				if strings.Contains(v, "Send this message") || strings.Contains(v, "you@example.org") {
					t.Errorf("%s: the ask's text in the log: %v", tc.outcome, rec)
				}
			}
		}
	}
}

// A rule change's ask is logged as the settings' own, with the class the rule is for.
func TestARuleChangesAskIsLoggedWithItsClass(t *testing.T) {
	f := newGate(t)
	f.alert.Allow = true
	if err := setRule(t, dial(t, f.s), "gate.a1.delete", `"always"`); err != nil {
		t.Fatal(err)
	}
	asks := f.logs.named("ask")
	if len(asks) != 1 || asks[0]["command"] != "settings" || asks[0]["class"] != "delete" || asks[0]["outcome"] != "approved" {
		t.Errorf("asks %v", asks)
	}
}

// A declined ask is logged once, as the ask it was.
func TestADeclinedAskIsLoggedOnce(t *testing.T) {
	f := newGate(t)
	_, _ = dial(t, f.s).run(sendIn("a1"))
	if asks, gates := f.logs.named("ask"), f.logs.named("gate"); len(asks) != 1 || len(gates) != 0 {
		t.Errorf("asks %v, gates %v", asks, gates)
	}
}
