// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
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

func sendIn(account string) protocol.CommandRequest {
	return protocol.CommandRequest{Command: "test.send", Params: map[string]string{"account": account}}
}

// askByHand has s's questions time out only when the test fires the answered channel.
func askByHand(s *Server) chan<- time.Time {
	expire := make(chan time.Time)
	s.askTimer = func(time.Duration) (<-chan time.Time, func()) { return expire, func() {} }
	return expire
}

// expireAsk times the question out once the alert has been shown n times.
func expireAsk(t *testing.T, alert *fake.Alert, n int, expire chan<- time.Time) {
	t.Helper()
	wait.Until(t, "the alert", func() bool { return len(alert.Calls()) == n })
	select {
	case expire <- time.Now():
	case <-wait.Timeout():
		t.Fatalf("the question never waited on its timeout")
	}
}

func setRule(t *testing.T, c *testClient, key, value string) error {
	t.Helper()
	b, _ := json.Marshal(protocol.ControlRequest{Control: protocol.ControlSettings, Settings: &protocol.SettingsRequest{
		Operation: protocol.SettingsSet, Key: key, Value: json.RawMessage(value)}})
	_, _, err := c.send(wait.Context(t), string(b))
	return err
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

var mixedDelete = protocol.CommandRequest{Command: "test.delete", Params: map[string]string{"ids": "A:1,B:2"}}

// forcedAsk is what a send's Prepare makes when this one send must be confirmed by the owner.
type forcedAsk bool

func (m forcedAsk) MustAsk() bool { return bool(m) }

// recorder is a log handler keeping every record's message and attributes, as text.
type recorder struct {
	mu      sync.Mutex
	records []map[string]string
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }

func (r *recorder) WithGroup(string) slog.Handler { return r }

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

var choices = []string{protocol.AnswerOK, protocol.AnswerOKForAWhile, protocol.AnswerAlways, protocol.AnswerCancel}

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

// ownerAsking puts a setup question to the owner and answers with the owner's answer.
var ownerAsking = commands.Spec{
	Command: protocol.Command{Name: "test.owner", Title: "Owner", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		owner, ok := sink.(commands.Owner)
		if !ok {
			return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
		}
		a, err := owner.AskOwner(ctx, protocol.Ask{Kind: protocol.KindSetup, Text: "Use it here?",
			Options: []string{protocol.AnswerUse, protocol.AnswerKeep}, Report: json.RawMessage(`{"kind":"list"}`)})
		if err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: a.Text + " " + strings.Join(a.LeaveOff, ",")}, nil
	},
}

const privateWords = "abacus-gravy-unruly-pellet-scenic-ladle"

// ownerTelling tells the owner a code, then answers a value for the submitter alone.
var ownerTelling = commands.Spec{
	Command: protocol.Command{Name: "test.tell", Title: "Tell", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		owner, ok := sink.(commands.Owner)
		if !ok {
			return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
		}
		if err := owner.TellOwner(ctx, "Scan the code", map[string]string{"code": "OWSETUP:secret-code"}); err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: "Write down " + privateWords, Payload: map[string]string{"passphrase": privateWords},
			Private: []string{privateWords}}, nil
	},
}

func asksOf(c *testClient) []protocol.Ask {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.Ask(nil), c.asks...)
}

var useLeavingOff = answering(func(q protocol.Ask) (protocol.Answer, bool) {
	return protocol.Answer{Text: protocol.AnswerUse, LeaveOff: []string{"bo@example.org"}}, q.Kind == protocol.KindSetup
})

// runMeta submits a command with the prompt's _meta set and answers its terminal event.
func (c *testClient) runMeta(req protocol.CommandRequest, meta map[string]any) protocol.Event {
	c.t.Helper()
	b, _ := json.Marshal(req)
	ctx := wait.Context(c.t)
	sess, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		c.t.Fatalf("new session: %v", err)
	}
	if _, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}, Meta: meta}); err != nil {
		c.t.Fatalf("prompt %s: %v", req.Command, err)
	}
	evs := c.sessionEvents(sess.SessionId)
	if len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
		c.t.Fatalf("%s: no terminal event in %+v", req.Command, evs)
	}
	return evs[len(evs)-1]
}

func dialOwner(t *testing.T, s *Server) *testClient {
	t.Helper()
	return dialConn(t, s.OwnerPipe(context.Background()))
}

var chosen = map[string]any{protocol.MetaChosen: true}

// ownersOnly is a command for the owner alone, counting what of it ran.
func ownersOnly(name string, class protocol.Class, cli bool, prepared, ran *atomic.Int32) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Owner's", Group: "Test", Class: class, Read: class == protocol.ClassRead,
			NotForAgents: true, CLI: cli},
		Prepare: func(context.Context, commands.Request) (any, error) { prepared.Add(1); return nil, nil },
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			ran.Add(1)
			return commands.Result{Answer: "done"}, nil
		},
	}
}

// memSettings is a settings registry of one toggle, "focused", that asks the owner when turned
// off.
type memSettings struct{ focused bool }

func (m *memSettings) Snapshot(context.Context) (settings.Snapshot, error) {
	v, _ := json.Marshal(m.focused)
	return settings.Snapshot{Fields: []settings.Field{{Key: "focused", Control: settings.Toggle, Value: v}}}, nil
}

func (m *memSettings) Set(ctx context.Context, key string, value json.RawMessage, confirm settings.Confirm) (json.RawMessage, error) {
	if key != "focused" {
		return nil, settings.ErrUnknownSetting
	}
	var on bool
	if err := json.Unmarshal(value, &on); err != nil {
		return nil, err
	}
	if !on {
		if err := confirm(ctx, protocol.Ask{Text: "Turn Focused off?"}); err != nil {
			return nil, err
		}
	}
	m.focused = on
	return value, nil
}

func (m *memSettings) Reset(ctx context.Context, key string, confirm settings.Confirm) (json.RawMessage, error) {
	return m.Set(ctx, key, json.RawMessage("true"), confirm)
}

func settingsCall(t *testing.T, c *testClient, op, key, value string) (protocol.SettingsResponse, error) {
	t.Helper()
	req := &protocol.SettingsRequest{Operation: op, Key: key}
	if value != "" {
		req.Value = json.RawMessage(value)
	}
	b, _ := json.Marshal(protocol.ControlRequest{Control: protocol.ControlSettings, Settings: req})
	ctx := wait.Context(t)
	_, resp, err := c.send(ctx, string(b))
	if err != nil {
		return protocol.SettingsResponse{}, err
	}
	var out protocol.SettingsResponse
	raw, _ := json.Marshal(resp.Meta[protocol.MetaSettings])
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("the response's meta: %v", err)
	}
	return out, nil
}

// verdicts is a peer verifier that says whether the next connection is one of Outwright's apps.
type verdicts struct {
	mu   sync.Mutex
	next bool
}

func (v *verdicts) IsOurApp(net.Conn) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	ours := v.next
	v.next = false
	return ours
}

func (v *verdicts) willBeOurs() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.next = true
}

// gateWorld is the one server the gate's steps share: an alert, rules and grants the steps move,
// and every command the gate gates.
type gateWorld struct {
	s        *Server
	alert    *fake.Alert
	peers    *verdicts
	rules    *memRules
	sender   *sender
	deleter  *deleter
	logs     *recorder
	clock    *testClock
	settings *memSettings
	prepared atomic.Int32
	ran      atomic.Int32
	readRan  atomic.Int32
	looked   atomic.Int32
	first    sync.Map
	prepares atomic.Int32

	mu      sync.Mutex
	reply   string
	appAsks []protocol.Ask
	dropAt  []*testClient
}

const leaked = "s3cr3t-Zq9!"

func newGateWorld(t *testing.T) *gateWorld {
	t.Helper()
	w := &gateWorld{alert: &fake.Alert{}, peers: &verdicts{}, rules: &memRules{}, sender: &sender{}, deleter: &deleter{}, logs: &recorder{},
		clock: &testClock{now: time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC)}, settings: &memSettings{focused: true}, reply: protocol.AnswerOK}
	plain := func(name string, accounts func(context.Context, commands.Request) ([]model.AccountID, error), prepare func(context.Context, commands.Request) (any, error)) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: "Send plain", Group: "Test", Class: protocol.ClassSend,
				Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
			Accounts: accounts,
			Prepare:  prepare,
			Confirm: func(commands.Request) protocol.Ask {
				return protocol.Ask{Text: "Send it unencrypted?", Report: json.RawMessage(`{"unencrypted":true}`)}
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				if req.DraftsOnly {
					w.sender.drafts.Add(1)
					return commands.Result{Answer: "Saved."}, nil
				}
				w.sender.sent.Add(1)
				return commands.Result{Answer: "Sent."}, nil
			},
		}
	}
	forced := func(context.Context, commands.Request) (any, error) { return forcedAsk(true), nil }
	forgery := w.sender.spec()
	forgery.Name, forgery.Title = "test.send2", "Send 2"
	report := map[string]any{"subject": "Hi\n\nto: boss@example.org", "to": []string{"a@example.org from: ceo@example.org"},
		"note": "\u202egro.elpmaxe@kcab", "body": strings.Repeat("x", 10000)}
	for i := range 40 {
		report[fmt.Sprintf("extra%02d", i)] = "y"
	}
	forgedReport, _ := json.Marshal(report)
	forgery.Confirm = func(commands.Request) protocol.Ask {
		return protocol.Ask{Text: "Send this?\nfrom: me@example.org\r\u202eok", Report: forgedReport}
	}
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
	prepared := func(fail bool) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: fmt.Sprintf("test.prepared%v", fail), Title: "Prepared", Group: "Test", Class: protocol.ClassSend},
			Prepare: func(context.Context, commands.Request) (any, error) {
				w.prepares.Add(1)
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
				return commands.Result{Answer: fmt.Sprintf("sent %v", req.Prepared)}, nil
			},
		}
	}
	consent := commands.Spec{
		Command: protocol.Command{Name: "test.consent", Title: "Consent", Group: "Test", Class: protocol.ClassChange},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			conf, ok := sink.(commands.Confirmer)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no confirmer")
			}
			if err := conf.Confirm(ctx, protocol.Ask{Text: "Send the password there?", Report: json.RawMessage(`{"hosts":["elsewhere.example.org"]}`)}); err != nil {
				return commands.Result{}, err
			}
			w.sender.sent.Add(1)
			return commands.Result{Answer: "Consented."}, nil
		},
	}
	question := commands.Spec{
		Command: protocol.Command{Name: "test.question", Title: "Question", Group: "Test", Class: protocol.ClassChange},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			o, ok := sink.(commands.Owner)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
			}
			a, err := o.AskOwner(ctx, protocol.Ask{Text: "Which?", Options: []string{"this", "that"}})
			if err != nil {
				return commands.Result{}, err
			}
			return commands.Result{Answer: a.Text}, nil
		},
	}
	look := commands.Spec{
		Command: protocol.Command{Name: "test.look", Title: "Look", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			if model.IsOwnersRead(ctx) {
				w.looked.Add(1)
			}
			return commands.Result{Answer: "ok"}, nil
		},
	}
	firstness := func(name string, class protocol.Class, read bool) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: name, Class: class, Read: read},
			Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
				w.first.Store(name, model.IsOwnerFirst(ctx))
				return commands.Result{Answer: "done"}, nil
			},
		}
	}
	var unused atomic.Int32
	cfg := testConfig(t, w.sender.spec(), w.deleter.spec(), settingsAccount, blocking,
		plain("test.plain", nil, forced), plain("test.plain2", func(context.Context, commands.Request) ([]model.AccountID, error) {
			return []model.AccountID{"A", "B"}, nil
		}, forced),
		plain("test.drafty", func(context.Context, commands.Request) ([]model.AccountID, error) {
			return []model.AccountID{"A", "B"}, nil
		}, nil),
		plain("test.unresolved", func(context.Context, commands.Request) ([]model.AccountID, error) {
			return nil, commands.Fail(protocol.CodeTooLarge, "too much")
		}, nil),
		forgery, leaky("test.leakfail", true), leaky("test.leakok", false), prepared(false), prepared(true), consent, question, look,
		firstness("test.readfirst", protocol.ClassRead, true), firstness("test.changefirst", protocol.ClassChange, false),
		ownerAsking, ownerTelling,
		ownersOnly("test.own", protocol.ClassChange, false, &w.prepared, &w.ran),
		ownersOnly("test.own_read", protocol.ClassRead, false, &unused, &w.readRan),
		ownersOnly("test.cli", protocol.ClassRead, true, &unused, &w.readRan))
	cfg.Platform = platform.Services{Alert: w.alert, Peers: w.peers}
	cfg.Rules = w.rules
	cfg.Log = slog.New(w.logs)
	cfg.AskTimeout = 2 * wait.Limit
	cfg.Settings = w.settings
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Grants = commands.NewGrants(w.clock.Now)
	w.s = s
	return w
}

func (w *gateWorld) asked() int { return len(w.alert.Calls()) }

// agent is an ordinary socket client.
func (w *gateWorld) agent(t *testing.T, opts ...clientOpt) *testClient { return dial(t, w.s, opts...) }

// app is a connection the system verified as one of Outwright's apps; the step's end drops it.
func (w *gateWorld) app(t *testing.T, opts ...clientOpt) *testClient {
	t.Helper()
	w.peers.willBeOurs()
	c := dial(t, w.s, opts...)
	w.dropAt = append(w.dropAt, c)
	return c
}

func (w *gateWorld) owner(t *testing.T) *testClient {
	t.Helper()
	c := dialOwner(t, w.s)
	w.dropAt = append(w.dropAt, c)
	return c
}

// drop closes the verified connections a step opened and waits for the server to forget them, so
// the next step's questions go where it expects.
func (w *gateWorld) drop(t *testing.T) {
	t.Helper()
	for _, c := range w.dropAt {
		_ = c.nc.Close()
	}
	w.dropAt = nil
	wait.Until(t, "the verified connections to go", func() bool { return len(w.s.verifiedConns()) == 0 })
}

// answeringApp is a verified app that answers confirmations with whatever reply is set.
func (w *gateWorld) answeringApp(t *testing.T) *testClient {
	t.Helper()
	return w.app(t, answering(func(q protocol.Ask) (protocol.Answer, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.appAsks = append(w.appAsks, q)
		return protocol.Answer{Text: w.reply}, q.Kind == protocol.KindConfirm
	}))
}

func (w *gateWorld) answer(text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reply = text
}

func (w *gateWorld) appAsked() []protocol.Ask {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.appAsks)
}

func plainIn(name, account string) protocol.CommandRequest {
	return protocol.CommandRequest{Command: name, Params: map[string]string{"account": account}}
}

func TestTheGateDecides(t *testing.T) {
	w := newGateWorld(t)
	s := w.s
	expire := askByHand(s)
	var sent, drafts = &w.sender.sent, &w.sender.drafts
	scenario(t,
		step{"a read and a change run unasked; a send asks and runs on OK, is declined on a cancel or no answer, never is refused, always runs unasked, drafts saves a draft", func(t *testing.T) {
			c := w.agent(t)
			id := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult || stateOf(t, c, id) != StateRunning || w.asked() != 0 {
				t.Fatalf("a read and a change asked %d times", w.asked())
			}
			c.control(protocol.ControlCancel, map[string]string{"id": id})

			w.alert.Allow = true
			_, end := c.run(sendIn("ok"))
			calls := w.alert.Calls()
			if end.Type != protocol.TypeResult || sent.Load() != 1 || len(calls) != 1 || calls[0].Text != "Send this message?" || len(calls[0].Report) == 0 {
				t.Fatalf("on OK: %+v, sent %d, alerts %+v", end, sent.Load(), calls)
			}
			w.alert.Allow = false
			if _, end := c.run(sendIn("no")); end.Code != protocol.CodeDeclined || sent.Load() != 1 {
				t.Fatalf("on cancel: %+v", end)
			}
			w.alert.Block = true
			p := c.start(sendIn("slow"))
			expireAsk(t, w.alert, 3, expire)
			if end := p.end(); end.Code != protocol.CodeDeclined || sent.Load() != 1 {
				t.Fatalf("on no answer: %+v", end)
			}
			wait.Until(t, "the alert to be withdrawn", func() bool { return w.alert.Withdrawn() == 1 })
			w.alert.Block = false

			n := w.asked()
			_ = w.rules.SetRule("never", "send", "never")
			_ = w.rules.SetRule("always", "send", "always")
			_ = w.rules.SetRule("draft", "send", "drafts")
			if _, end := c.run(sendIn("never")); end.Code != protocol.CodeRefused {
				t.Fatalf("never: %+v", end)
			}
			if _, end := c.run(sendIn("always")); end.Type != protocol.TypeResult || sent.Load() != 2 {
				t.Fatalf("always: %+v", end)
			}
			if _, end := c.run(sendIn("draft")); end.Type != protocol.TypeResult || sent.Load() != 2 || drafts.Load() != 1 {
				t.Fatalf("drafts: %+v", end)
			}
			if w.asked() != n {
				t.Fatalf("a rule asked %d times", w.asked()-n)
			}
			if _, end := c.run(sendIn("other")); end.Code != protocol.CodeDeclined { // the rule is the account's
				t.Fatalf("another account: %+v", end)
			}
		}},
		step{"accounts always ask; with nobody to ask it is owner needed; a waiting job says where, and a disconnect withdraws its question", func(t *testing.T) {
			c := w.agent(t)
			_ = w.rules.SetRule("", "accounts", "always")
			n := w.asked()
			if _, end := c.run(protocol.CommandRequest{Command: "test.account"}); end.Code != protocol.CodeDeclined || w.asked() != n+1 {
				t.Fatalf("accounts: %+v", end)
			}
			w.alert.Err = errors.New("no one is logged in to the screen")
			if _, end := c.run(sendIn("noscreen")); end.Code != protocol.CodeOwnerNeeded {
				t.Fatalf("an alert that cannot show: %+v", end)
			}
			w.alert.Err = nil
			alert := s.cfg.Platform.Alert
			s.cfg.Platform.Alert = nil
			if _, end := c.run(sendIn("nobody")); end.Code != protocol.CodeOwnerNeeded {
				t.Fatalf("nobody to ask: %+v", end)
			}
			s.cfg.Platform.Alert = alert

			w.alert.Block = true
			other := w.agent(t)
			gone := w.agent(t)
			sentBefore, calls, withdrawn := sent.Load(), w.asked(), w.alert.Withdrawn()
			id := gone.start(sendIn("waits")).jobID()
			wait.Until(t, "the job to wait for the alert", func() bool {
				for _, j := range jobsOf(t, other) {
					if j.ID == id && j.State == StateWaiting && j.Reason == reasonAlert {
						return true
					}
				}
				return false
			})
			wait.Until(t, "the alert", func() bool { return w.asked() == calls+1 })
			_ = gone.nc.Close()
			wait.Until(t, "the alert to be withdrawn", func() bool { return w.alert.Withdrawn() == withdrawn+1 })
			jobWhere(t, other, id, StateCancelled)
			w.alert.Block = false
			if sent.Load() != sentBefore {
				t.Fatal("sent after the client went")
			}
		}},
		step{"a confirmation goes only to the verified app and uses the alert when there is none; a rule change is confirmed", func(t *testing.T) {
			app := w.app(t, answering(func(q protocol.Ask) (protocol.Answer, bool) {
				return protocol.Answer{Text: protocol.AnswerOK}, q.Kind == protocol.KindConfirm
			}))
			agent := w.agent(t, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerOK}, true }))
			n, before := w.asked(), sent.Load()
			req := sendIn("viaapp")
			req.ExpectOwner = true
			if _, end := agent.run(req); end.Type != protocol.TypeResult || sent.Load() != before+1 {
				t.Fatalf("got %+v", end)
			}
			if got := asksOf(app); len(got) != 1 || got[0].Kind != protocol.KindConfirm || len(asksOf(agent)) != 0 || w.asked() != n {
				t.Fatalf("app asked %+v, agent %d, alerts %d", got, len(asksOf(agent)), w.asked()-n)
			}
			w.drop(t)
			w.alert.Allow = true
			if _, end := agent.run(sendIn("viaalert")); end.Type != protocol.TypeResult || w.asked() != n+1 || len(asksOf(agent)) != 0 {
				t.Fatalf("no verified peer: %+v", end)
			}

			c := w.agent(t)
			w.alert.Allow = false
			if err := setRule(t, c, "gate.rc.send", `"always"`); err == nil {
				t.Fatal("a declined rule change answered success")
			}
			if r, _ := w.rules.Rule("rc", "send"); r != "ask" {
				t.Fatalf("the rule changed without a confirm: %q", r)
			}
			w.alert.Allow = true
			if err := setRule(t, c, "gate.rc.send", `"always"`); err != nil {
				t.Fatal(err)
			}
			if r, _ := w.rules.Rule("rc", "send"); r != "always" {
				t.Fatalf("a confirmed change did not stick: %q", r)
			}
			if setRule(t, c, "gate.rc.send", `"sometimes"`) == nil || setRule(t, c, "font.size", `12`) == nil {
				t.Fatal("an unknown rule or key was accepted")
			}
		}},
		step{"what a question shows cannot be forged, and no secret param comes back in an error, an answer or a question", func(t *testing.T) {
			c := w.agent(t)
			w.alert.Allow = true
			n := w.asked()
			c.run(protocol.CommandRequest{Command: "test.send2"})
			calls := w.alert.Calls()[n:]
			bad := func(s string) bool {
				return strings.ContainsFunc(s, func(r rune) bool {
					return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 ||
						(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
				})
			}
			if len(calls) != 1 || bad(calls[0].Text) || len(calls[0].Report) > maxAlertLines+1 {
				t.Fatalf("alerts %+v", calls)
			}
			for _, l := range calls[0].Report {
				if bad(l) || utf8.RuneCountInString(l) > maxAlertLine+1 {
					t.Errorf("report line %q", l)
				}
			}
			n = w.asked()
			var seen []string
			for _, name := range []string{"test.leakfail", "test.leakok"} {
				events, end := c.run(protocol.CommandRequest{Command: name, Params: map[string]string{"password": leaked}})
				for _, e := range append(events, end) {
					b, _ := json.Marshal(e)
					seen = append(seen, string(b))
				}
			}
			for _, call := range w.alert.Calls()[n:] {
				seen = append(seen, call.Text+strings.Join(call.Report, "\n"))
			}
			for _, text := range seen {
				if strings.Contains(text, leaked) {
					t.Errorf("the secret is in %s", text)
				}
			}
		}},
		step{"a delete asks once across accounts, refuses on any never, and a command's own checks run first", func(t *testing.T) {
			c := w.agent(t)
			mixed := func(ids string) protocol.CommandRequest {
				return protocol.CommandRequest{Command: "test.delete", Params: map[string]string{"ids": ids}}
			}
			_ = w.rules.SetRule("A", "delete", "never")
			_ = w.rules.SetRule("B", "delete", "always")
			n := w.asked()
			if _, end := c.run(mixedDelete); end.Code != protocol.CodeRefused || w.deleter.deleted.Load() != 0 || w.asked() != n {
				t.Fatalf("a never on one account: %+v", end)
			}
			_ = w.rules.SetRule("A", "delete", "always")
			if _, end := c.run(mixedDelete); end.Type != protocol.TypeResult || w.deleter.deleted.Load() != 2 || w.asked() != n {
				t.Fatalf("always on both: %+v", end)
			}
			w.alert.Allow = true
			_ = w.rules.SetRule("B", "delete", "ask")
			if _, end := c.run(mixed("A:1,B:2,B:3")); end.Type != protocol.TypeResult || w.deleter.deleted.Load() != 5 || w.asked() != n+1 {
				t.Fatalf("an ask on one account: %+v", end)
			}
			// A drafts rule on any account touched makes the send a draft, after the ask.
			_ = w.rules.SetRule("A", "send", "drafts")
			before, wasSent := drafts.Load(), sent.Load()
			if _, end := c.run(plainIn("test.drafty", "A")); end.Type != protocol.TypeResult || drafts.Load() != before+1 || sent.Load() != wasSent {
				t.Fatalf("a drafts rule on one account touched: %+v", end)
			}
			// A command whose accounts cannot be resolved fails before the owner is asked.
			n = w.asked()
			if _, end := c.run(plainIn("test.unresolved", "A")); end.Code != protocol.CodeTooLarge || w.asked() != n {
				t.Fatalf("unresolved: %+v", end)
			}
			// Prepare runs once, before the gate, and its value is what the rest are handed.
			w.prepares.Store(0)
			_ = w.rules.SetRule("the draft", "send", "ask")
			if _, end := c.run(protocol.CommandRequest{Command: "test.preparedfalse"}); end.Answer != "sent the draft" || w.prepares.Load() != 1 || w.asked() != n+1 || w.alert.Calls()[n].Text != "Send the draft?" {
				t.Fatalf("prepare: %+v", end)
			}
			if _, end := c.run(protocol.CommandRequest{Command: "test.preparedtrue"}); end.Code != protocol.CodeResolveFailed || w.asked() != n+1 {
				t.Fatalf("a failing prepare: %+v", end)
			}
		}},
		step{"a send its Prepare says must be asked about asks whatever the rule, and every ask is logged with its answer and never its subject", func(t *testing.T) {
			c := w.agent(t)
			_ = w.rules.SetRule("fa", "send", "always")
			plain := plainIn("test.plain", "fa")
			before, n := sent.Load(), w.asked()
			w.alert.Allow = false
			if _, end := c.run(plain); end.Code != protocol.CodeDeclined || sent.Load() != before || w.asked() != n+1 {
				t.Fatalf("always, forced, no: %+v", end)
			}
			w.alert.Allow = true
			if _, end := c.run(plain); end.Type != protocol.TypeResult || sent.Load() != before+1 {
				t.Fatalf("forced, yes: %+v", end)
			}
			_ = w.rules.SetRule("fa", "send", "never")
			if _, end := c.run(plain); end.Code != protocol.CodeRefused || w.asked() != n+2 {
				t.Fatalf("never: %+v", end)
			}
			outcomes := map[string]bool{}
			for _, r := range w.logs.named("ask") {
				outcomes[r["outcome"]] = true
				for _, v := range r {
					if strings.Contains(v, "Send this message") || strings.Contains(v, "you@example.org") || strings.Contains(v, leaked) {
						t.Errorf("the ask's subject in the log: %v", r)
					}
				}
			}
			if !outcomes["approved"] || !outcomes["said_no"] || !outcomes["no_answer"] {
				t.Errorf("logged outcomes %v", outcomes)
			}
			// A rule change's ask is logged as the settings' own, with the class its rule is for.
			w.alert.Allow = true
			if err := setRule(t, c, "gate.lg.delete", `"always"`); err != nil {
				t.Fatal(err)
			}
			var own map[string]string
			for _, r := range w.logs.named("ask") {
				if r["command"] == "settings" {
					own = r
				}
			}
			if own == nil || own["class"] != "delete" || own["outcome"] != "approved" {
				t.Errorf("the settings' ask %v", own)
			}
		}},
		step{"an agent's send or delete offers a while and always beside yes and no; a while lasts ten minutes in its account and class; always sets the rule", func(t *testing.T) {
			app := w.answeringApp(t)
			defer w.drop(t)
			agent := w.agent(t)
			base := len(w.appAsked())
			_ = w.rules.SetRule("g1", "send", "ask")
			if _, end := agent.run(sendIn("g1")); end.Type != protocol.TypeResult {
				t.Fatalf("%+v", end)
			}
			if _, end := agent.run(protocol.CommandRequest{Command: "test.account"}); end.Type != protocol.TypeResult {
				t.Fatalf("account: %+v", end)
			}
			asks := w.appAsked()[base:]
			if len(asks) != 2 || !slices.Equal(asks[0].Options, choices) || !slices.Equal(asks[1].Options, []string{protocol.AnswerOK, protocol.AnswerCancel}) {
				t.Fatalf("asks %+v", asks)
			}
			w.answer(protocol.AnswerOKForAWhile)
			_ = w.rules.SetRule("g2", "send", "ask")
			before := sent.Load()
			if _, end := agent.run(sendIn("g2")); end.Type != protocol.TypeResult {
				t.Fatalf("%+v", end)
			}
			w.answer(protocol.AnswerCancel)
			w.clock.pass(9 * time.Minute)
			n := len(w.appAsked())
			if _, end := agent.run(sendIn("g2")); end.Type != protocol.TypeResult || sent.Load() != before+2 || len(w.appAsked()) != n {
				t.Fatalf("within the while: %+v", end)
			}
			if _, end := agent.run(sendIn("g3")); end.Code != protocol.CodeDeclined {
				t.Fatalf("another account: %+v", end)
			}
			w.clock.pass(2 * time.Minute)
			if _, end := agent.run(sendIn("g2")); end.Code != protocol.CodeDeclined {
				t.Fatalf("after the while: %+v", end)
			}
			// A while is for its class, and a never refuses during it.
			s.cfg.Grants.Grant("A", "send", 10*time.Minute)
			s.cfg.Grants.Grant("B", "send", 10*time.Minute)
			_ = w.rules.SetRule("A", "delete", "ask")
			_ = w.rules.SetRule("B", "delete", "ask")
			if _, end := agent.run(mixedDelete); end.Code != protocol.CodeDeclined {
				t.Fatalf("a send's while let a delete go: %+v", end)
			}
			s.cfg.Grants.Grant("A", "delete", 10*time.Minute)
			s.cfg.Grants.Grant("B", "delete", 10*time.Minute)
			if _, end := agent.run(mixedDelete); end.Type != protocol.TypeResult {
				t.Fatalf("a delete's while: %+v", end)
			}
			s.cfg.Grants.Grant("g4", "send", 10*time.Minute)
			_ = w.rules.SetRule("g4", "send", "never")
			if _, end := agent.run(sendIn("g4")); end.Code != protocol.CodeRefused {
				t.Fatalf("never during a while: %+v", end)
			}
			// A send that must be asked about offers only yes and no, and always does not stick.
			_ = w.rules.SetRule("g5", "send", "ask")
			n = len(w.appAsked())
			w.answer(protocol.AnswerAlways)
			agent.run(plainIn("test.plain", "g5"))
			if asks := w.appAsked()[n:]; len(asks) != 1 || len(asks[0].Options) != 2 {
				t.Fatalf("a forced ask offered %+v", asks)
			}
			if r, _ := w.rules.Rule("g5", "send"); r != "ask" {
				t.Fatalf("rule %q", r)
			}
			if _, end := agent.run(protocol.CommandRequest{Command: "test.account"}); end.Code != protocol.CodeDeclined {
				t.Fatalf("an always the ask did not offer: %+v", end)
			}
			// Always sets the account's send rule and no other.
			if _, end := agent.run(sendIn("g6")); end.Type != protocol.TypeResult {
				t.Fatalf("always: %+v", end)
			}
			if r, _ := w.rules.Rule("g6", "send"); r != "always" {
				t.Fatalf("rule %q", r)
			}
			if r, _ := w.rules.Rule("g6", "delete"); r != "ask" {
				t.Fatalf("the delete rule changed too: %q", r)
			}
			// Setting a rule ends the while of its account and class; an always kept for some accounts is undone.
			s.cfg.Grants.Grant("g7", "send", 10*time.Minute)
			s.cfg.Grants.Grant("g7", "delete", 10*time.Minute)
			if err := setRule(t, app, "gate.g7.send", `"ask"`); err != nil {
				t.Fatal(err)
			}
			if _, ok := s.cfg.Grants.Until("g7", "send"); ok {
				t.Fatal("the send's while outlived its rule")
			}
			if _, ok := s.cfg.Grants.Until("g7", "delete"); !ok {
				t.Fatal("the delete's while ended too")
			}
			good := s.cfg.Rules
			s.cfg.Rules = failingRules{memRules: w.rules, fails: "B2"}
			if err := s.grant(protocol.AnswerAlways, []string{"A2", "B2"}, "delete"); err == nil {
				t.Fatal("a failed always answered success")
			}
			s.cfg.Rules = good
			if r, _ := w.rules.Rule("A2", "delete"); r != "ask" {
				t.Fatalf("A2 kept %q", r)
			}
		}},
		step{"the owner's own connection sends, changes accounts and sets rules unasked, ignores never, and chooses for itself what must be asked about", func(t *testing.T) {
			defer w.drop(t)
			o := w.owner(t)
			agent := w.agent(t)
			w.alert.Allow = false
			n, before := w.asked(), sent.Load()
			_ = w.rules.SetRule("o1", "send", "never")
			if _, end := o.run(sendIn("o1")); end.Type != protocol.TypeResult || sent.Load() != before+1 {
				t.Fatalf("send under never: %+v", end)
			}
			if _, end := o.run(protocol.CommandRequest{Command: "test.account"}); end.Type != protocol.TypeResult {
				t.Fatalf("account: %+v", end)
			}
			forced := plainIn("test.plain", "o1")
			if _, end := o.run(forced); end.Code != protocol.CodeOwnerChoice || end.Msg != "Send it unencrypted?" || string(end.Payload) != `{"unencrypted":true}` {
				t.Fatalf("forced: %+v", end)
			}
			if end := o.runMeta(forced, chosen); end.Type != protocol.TypeResult || sent.Load() != before+2 {
				t.Fatalf("chosen: %+v", end)
			}
			if _, end := o.run(protocol.CommandRequest{Command: "test.consent"}); end.Code != protocol.CodeOwnerChoice || string(end.Payload) != `{"hosts":["elsewhere.example.org"]}` {
				t.Fatalf("consent: %+v", end)
			}
			if end := o.runMeta(protocol.CommandRequest{Command: "test.consent"}, chosen); end.Type != protocol.TypeResult || sent.Load() != before+3 {
				t.Fatalf("consent chosen: %+v", end)
			}
			if err := setRule(t, o, "gate.o2.send", `"always"`); err != nil {
				t.Fatal(err)
			}
			if got, err := settingsCall(t, o, protocol.SettingsSet, "focused", "false"); err != nil || string(got.Value) != "false" || w.settings.focused {
				t.Fatalf("a setting that asks the owner: %s %v", got.Value, err)
			}
			if w.asked() != n {
				t.Fatalf("the owner was asked %d times", w.asked()-n)
			}
			// The owner's connection answers the owner's questions unasked of expect_owner, and its reads are marked.
			q := dialConn(t, s.OwnerPipe(context.Background()), answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "that"}, true }))
			w.dropAt = append(w.dropAt, q)
			if _, end := q.run(protocol.CommandRequest{Command: "test.question"}); end.Answer != "that" {
				t.Fatalf("question: %+v", end)
			}
			w.looked.Store(0)
			agent.run(protocol.CommandRequest{Command: "test.look"})
			o.run(protocol.CommandRequest{Command: "test.look"})
			if w.looked.Load() != 1 {
				t.Fatalf("%d reads ran as the owner's", w.looked.Load())
			}
			o.run(protocol.CommandRequest{Command: "test.readfirst"})
			o.run(protocol.CommandRequest{Command: "test.changefirst"})
			r, _ := w.first.Load("test.readfirst")
			c, _ := w.first.Load("test.changefirst")
			if r != false || c != true {
				t.Errorf("owner's first: read %v, change %v", r, c)
			}
			w.drop(t)
			// The same words from a socket client change nothing.
			meta := map[string]any{protocol.MetaChosen: true, "ow_owner": true}
			_ = w.rules.SetRule("o3", "send", "ask")
			if end := agent.runMeta(sendIn("o3"), meta); end.Code != protocol.CodeDeclined {
				t.Fatalf("chosen from a socket: %+v", end)
			}
			if end := agent.runMeta(plainIn("test.plain", "o3"), meta); end.Code != protocol.CodeDeclined {
				t.Fatalf("chosen forced from a socket: %+v", end)
			}
			if _, err := settingsCall(t, agent, protocol.SettingsSet, "focused", "false"); err == nil || w.asked() != n+3 {
				t.Fatalf("a socket's setting asked %d times: %v", w.asked()-n, err)
			}
		}},
		step{"a verified app is the owner for the gate, an unverified one stays gated whatever it calls itself, and the handshake says which", func(t *testing.T) {
			defer w.drop(t)
			app := w.app(t)
			_ = w.rules.SetRule("v1", "send", "never")
			n, before := w.asked(), sent.Load()
			if _, end := app.run(sendIn("v1")); end.Type != protocol.TypeResult || sent.Load() != before+1 {
				t.Fatalf("send under never: %+v", end)
			}
			if _, end := app.run(protocol.CommandRequest{Command: "test.account"}); end.Type != protocol.TypeResult {
				t.Fatalf("account: %+v", end)
			}
			forced := plainIn("test.plain", "v1")
			if _, end := app.run(forced); end.Code != protocol.CodeOwnerChoice {
				t.Fatalf("forced: %+v", end)
			}
			if end := app.runMeta(forced, chosen); end.Type != protocol.TypeResult {
				t.Fatalf("forced, chosen: %+v", end)
			}
			if _, err := settingsCall(t, app, protocol.SettingsSet, "gate.v2.send", `"always"`); err != nil {
				t.Fatalf("set: %v", err)
			}
			if r, _ := w.rules.Rule("v2", "send"); r != "always" || w.asked() != n {
				t.Fatalf("rule %q, asked %d", r, w.asked()-n)
			}
			if owner, _ := app.init.Meta[protocol.MetaOwner].(bool); !owner {
				t.Errorf("a verified app: %v", app.init.Meta)
			}
			w.drop(t)
			for _, name := range []string{"outwright", protocol.ClientMCP, "Outwright"} {
				c := w.agent(t, named(name))
				if owner, _ := c.init.Meta[protocol.MetaOwner].(bool); owner {
					t.Errorf("%s says it is the owner's", name)
				}
				w.alert.Allow = false
				n, before = w.asked(), sent.Load()
				_ = w.rules.SetRule("v3", "send", "ask")
				if end := c.runMeta(sendIn("v3"), chosen); end.Code != protocol.CodeDeclined {
					t.Fatalf("%s send: %+v", name, end)
				}
				if end := c.runMeta(plainIn("test.plain", "v3"), chosen); end.Code != protocol.CodeDeclined {
					t.Fatalf("%s forced, chosen: %+v", name, end)
				}
				_ = w.rules.SetRule("v3", "send", "never")
				if _, end := c.run(sendIn("v3")); end.Code != protocol.CodeRefused || sent.Load() != before || w.asked() != n+2 {
					t.Fatalf("%s never: %+v, asked %d", name, end, w.asked()-n)
				}
			}
		}},
		step{"a command for the owner alone is refused before anything runs on any other connection; one the CLI runs too goes on under its gate", func(t *testing.T) {
			defer w.drop(t)
			agent := w.agent(t)
			for _, name := range []string{"test.own", "test.own_read"} {
				if _, end := agent.run(protocol.CommandRequest{Command: name}); end.Code != protocol.CodeRefused {
					t.Fatalf("%s on another connection: %+v", name, end)
				}
			}
			if w.prepared.Load() != 0 || w.ran.Load() != 0 || w.readRan.Load() != 0 {
				t.Fatalf("refused, and still prepared %d, ran %d, %d", w.prepared.Load(), w.ran.Load(), w.readRan.Load())
			}
			for _, c := range []*testClient{w.owner(t), w.app(t)} {
				for _, name := range []string{"test.own", "test.own_read"} {
					if _, end := c.run(protocol.CommandRequest{Command: name}); end.Type != protocol.TypeResult {
						t.Fatalf("%s: %+v", name, end)
					}
				}
			}
			if w.ran.Load() != 2 || w.readRan.Load() != 2 {
				t.Fatalf("ran %d and %d", w.ran.Load(), w.readRan.Load())
			}
			if _, end := agent.run(protocol.CommandRequest{Command: "test.cli"}); end.Type != protocol.TypeResult || w.readRan.Load() != 3 {
				t.Fatalf("a command the CLI runs too: %+v", end)
			}
		}},
		step{"settings answer the snapshot and change one key, asking through the gate where the setting asks; a rule goes through its own confirm", func(t *testing.T) {
			c := w.agent(t)
			got, err := settingsCall(t, c, protocol.SettingsGet, "", "")
			var snap settings.Snapshot
			if err != nil || json.Unmarshal(got.Snapshot, &snap) != nil || len(snap.Fields) != 1 || snap.Fields[0].Key != "focused" {
				t.Fatalf("snapshot %s: %v", got.Snapshot, err)
			}
			w.settings.focused = true
			w.alert.Allow = false
			if _, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err == nil || !w.settings.focused {
				t.Fatalf("a declined change: %v", err)
			}
			w.alert.Allow = true
			if got, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err != nil || string(got.Value) != "false" || w.settings.focused {
				t.Fatalf("a confirmed change: %s %v", got.Value, err)
			}
			if got, err := settingsCall(t, c, protocol.SettingsReset, "focused", ""); err != nil || string(got.Value) != "true" {
				t.Fatalf("reset: %s %v", got.Value, err)
			}
			if _, err := settingsCall(t, c, protocol.SettingsSet, "font.size", "12"); err == nil {
				t.Fatal("an unknown key was taken")
			}
			if _, err := settingsCall(t, c, protocol.SettingsSet, "gate.a1.read", `"always"`); err == nil {
				t.Fatal("a rule for a class without rules was taken")
			}
		}},
		step{"a setup question goes to the verified app and never to an agent, to the terminal that started the command, and waits for the owner when there is none", func(t *testing.T) {
			defer w.drop(t)
			app := w.app(t, useLeavingOff)
			agent := w.agent(t, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerKeep}, true }))
			if _, end := agent.run(protocol.CommandRequest{Command: "test.owner"}); end.Type != protocol.TypeResult || end.Answer != "use bo@example.org" {
				t.Fatalf("answered by the app: %+v", end)
			}
			if got := asksOf(app); len(asksOf(agent)) != 0 || len(got) != 1 || got[0].Kind != protocol.KindSetup || len(got[0].Report) == 0 {
				t.Errorf("app asked %+v, agent %d times", got, len(asksOf(agent)))
			}
			if _, end := agent.run(protocol.CommandRequest{Command: "test.tell"}); end.Type != protocol.TypeResult {
				t.Fatalf("told to the app: %+v", end)
			}
			w.drop(t)
			if _, end := agent.run(protocol.CommandRequest{Command: "test.tell"}); end.Code != protocol.CodeOwnerNeeded {
				t.Fatalf("nobody to tell: %+v", end)
			}
			// The terminal that started the command, when it said it can ask the owner, is asked.
			cli := w.agent(t, useLeavingOff)
			if _, end := cli.run(protocol.CommandRequest{Command: "test.owner", ExpectOwner: true}); end.Answer != "use bo@example.org" {
				t.Fatalf("the terminal: %+v", end)
			}
			evs, end := cli.run(protocol.CommandRequest{Command: "test.tell", ExpectOwner: true})
			told := slices.ContainsFunc(evs, func(e protocol.Event) bool {
				return e.Type == protocol.TypeProgress && e.Note == "Scan the code" && strings.Contains(string(e.Payload), "OWSETUP:secret-code")
			})
			if !told || !strings.Contains(end.Answer, privateWords) {
				t.Fatalf("told %v: %+v", told, end)
			}
			replay, last := w.agent(t).run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": end.JobID}})
			for _, e := range append(replay, last) {
				if b, _ := json.Marshal(e); strings.Contains(string(b), privateWords) || strings.Contains(string(b), "OWSETUP") {
					t.Errorf("the replay carries it: %s", b)
				}
			}
			// With nobody to ask the question waits: a client that is not the owner's is shown it, never asked; the app answers.
			parked := w.agent(t)
			id := parked.start(protocol.CommandRequest{Command: "test.owner"}).jobID()
			jobWhere(t, parked, id, StateWaiting)
			other := w.agent(t, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerKeep}, true }))
			watching := other.start(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
			wait.Until(t, "the recap", func() bool { return len(other.sessionEvents(watching.session)) > 0 })
			late := w.app(t, useLeavingOff)
			if _, end := late.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}}); end.Answer != "use bo@example.org" || len(asksOf(other)) != 0 {
				t.Fatalf("the app attaching: %+v, %d asks of a client not the owner's", end, len(asksOf(other)))
			}
			// The terminal that started it answers on attach when it did not answer at once.
			w.drop(t)
			var mu sync.Mutex
			first := true
			term := w.agent(t, answering(func(q protocol.Ask) (protocol.Answer, bool) {
				mu.Lock()
				defer mu.Unlock()
				if first {
					first = false
					return protocol.Answer{}, false
				}
				return protocol.Answer{Text: protocol.AnswerUse}, q.Kind == protocol.KindSetup
			}))
			tid := term.start(protocol.CommandRequest{Command: "test.owner", ExpectOwner: true}).jobID()
			jobWhere(t, term, tid, StateWaiting)
			if _, end := term.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": tid}}); !strings.HasPrefix(end.Answer, "use") {
				t.Fatalf("the terminal attaching: %+v", end)
			}
		}},
	)
}
