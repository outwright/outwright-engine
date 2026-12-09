// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Rules is the owner's standing rules, per account and class: ask, always, drafts or never.
// The composition fills it with the store, so transport never imports the store.
type Rules interface {
	Rule(account, class string) (string, error)
	SetRule(account, class, rule string) error
}

// The standing rules.
const (
	ruleAsk    = "ask"
	ruleAlways = "always"
	ruleDrafts = "drafts"
	ruleNever  = "never"
)

// Where a job waiting on the owner says they are wanted.
const (
	reasonAlert = "Waiting for you to confirm in the alert"
	reasonApp   = "Waiting for you to confirm in Outwright"
)

// errDraftsOnly is the gate's answer for a send under the drafts rule: refused, reason drafts,
// which the command learns as Request.DraftsOnly.
var errDraftsOnly = &commands.Failure{Code: protocol.CodeRefused, Msg: "drafts"}

// ruleRank orders the standing rules from the most lenient to the strictest.
var ruleRank = map[string]int{ruleAlways: 0, ruleDrafts: 1, ruleAsk: 2, ruleNever: 3}

// mustAsk is what a command's Prepare makes when this one call must be confirmed by the owner
// whatever the standing rules: a message that would go unencrypted where it must not.
type mustAsk interface{ MustAsk() bool }

// classed is what a command's Prepare makes when this one call is gated as another class than
// its command's: a conflict settled by keeping the server's version drops the owner's changes, a
// delete, where settling it the other way is a change.
type classed interface{ GateClass() protocol.Class }

// gateCommand is the command as the gate classes this call of it.
func gateCommand(cmd protocol.Command, prepared any) protocol.Command {
	if c, ok := prepared.(classed); ok {
		cmd.Class = c.GateClass()
	}
	return cmd
}

// forced is whether the command's prepared value asks for the owner's confirm on its own.
func forced(prepared any) bool {
	m, ok := prepared.(mustAsk)
	return ok && m.MustAsk()
}

// check decides whether a command may run: read and change run, accounts always asks the owner,
// send and delete follow the standing rules of the accounts the command touches, the strictest
// among them: one never refuses, one ask asks once, and one drafts makes a send a draft (after
// the ask, when another account asks). An ask under a running grant counts as always. An ask
// that is not forced also offers a while (a grant of GrantWhile to the accounts that asked) and
// always (their rule set to always). Drafts is a rule for sending only; on another class it
// refuses. force (a call its Prepare says must be asked about) asks where always would let it
// run; never still refuses, and drafts still keeps a draft, sending nothing. j is the job it runs
// as, nil for a settings change. What a client says about itself never changes the answer.
func (s *Server) check(ctx context.Context, j *job, cmd protocol.Command, accounts []model.AccountID, ask protocol.Ask, force bool) error {
	switch cmd.Class {
	case protocol.ClassRead, protocol.ClassChange:
		return nil
	case protocol.ClassAccounts:
		return s.confirm(ctx, j, ask)
	}
	strictest, drafts := ruleAlways, false
	var asking []string
	for _, account := range accounts {
		rule := ruleAsk
		if s.cfg.Rules != nil {
			r, err := s.cfg.Rules.Rule(string(account), string(cmd.Class))
			if err != nil {
				return fmt.Errorf("transport: the gate's rule: %w", err)
			}
			rule = r
		}
		if rule == ruleAsk {
			if _, granted := s.cfg.Grants.Until(string(account), string(cmd.Class)); granted {
				rule = ruleAlways
			} else {
				asking = append(asking, string(account))
			}
		}
		if rule == ruleDrafts && cmd.Class != protocol.ClassSend {
			rule = ruleNever
		}
		rank, known := ruleRank[rule]
		if !known {
			rule, rank = ruleNever, ruleRank[ruleNever]
		}
		drafts = drafts || rule == ruleDrafts
		if rank > ruleRank[strictest] {
			strictest = rule
		}
	}
	switch {
	case strictest == ruleNever:
		return commands.Fail(protocol.CodeRefused, "the owner does not let agents %s in this account", cmd.Class)
	case force && !drafts:
		if err := s.confirm(ctx, j, ask); err != nil {
			return err
		}
	case strictest == ruleAsk && force:
		if err := s.confirm(ctx, j, ask); err != nil {
			return err
		}
	case strictest == ruleAsk:
		ask.Options = []string{protocol.AnswerOK, protocol.AnswerOKForAWhile, protocol.AnswerCancel}
		if s.cfg.Rules != nil {
			ask.Options = []string{protocol.AnswerOK, protocol.AnswerOKForAWhile, protocol.AnswerAlways, protocol.AnswerCancel}
		}
		answer, err := s.confirmChoice(ctx, j, ask)
		if err != nil {
			return err
		}
		if err := s.grant(answer, asking, string(cmd.Class)); err != nil {
			return err
		}
	}
	if drafts {
		return errDraftsOnly
	}
	return nil
}

// grant keeps the owner's answer beyond this call for the accounts that asked: a while grants
// them GrantWhile, always sets their rule of class to always.
// The accounts were all at ask, so an always that fails partway puts the ones set back to ask.
func (s *Server) grant(answer string, accounts []string, class string) error {
	switch answer {
	case protocol.AnswerOKForAWhile:
		for _, account := range accounts {
			s.cfg.Grants.Grant(account, class, commands.GrantWhile)
		}
	case protocol.AnswerAlways:
		for i, account := range accounts {
			if err := s.cfg.Rules.SetRule(account, class, ruleAlways); err != nil {
				for _, set := range accounts[:i] {
					_ = s.cfg.Rules.SetRule(set, class, ruleAsk)
				}
				return fmt.Errorf("transport: the gate's rule: %w", err)
			}
		}
		s.log.Info("gate rule changed", "class", class)
	}
	return nil
}

// ownerCheck is the gate on the owner's own connection: nothing is stopped, and what must be asked
// for its own reasons (force) is the owner's choice, answered with the question until the call
// carries the owner's answer (chosen).
func ownerCheck(ask protocol.Ask, force, chosen bool) error {
	if force && !chosen {
		return ownerChoice(ask)
	}
	return nil
}

// ownerChoice is the owner_choice failure for a question: its text, and its report as payload.
func ownerChoice(ask protocol.Ask) error {
	return &commands.Failure{Code: protocol.CodeOwnerChoice, Msg: ask.Text, Payload: ask.Report}
}

// prepare is what the command makes before the gate, nil when it makes nothing. A Prepare that
// fails or panics fails the command, never the daemon, and nothing is asked.
func prepare(ctx context.Context, spec commands.Spec, req commands.Request) (v any, err error) {
	if spec.Prepare == nil {
		return nil, nil
	}
	defer func() {
		if recover() != nil {
			v, err = nil, errors.New("the command could not make what it would do")
		}
	}()
	return spec.Prepare(ctx, req)
}

// touched is the accounts a command touches, as its Accounts says, else the one its account
// param names. One that resolves none is gated by the rules of no account in particular ("").
// An Accounts that fails or panics fails the command, never the daemon.
func touched(ctx context.Context, spec commands.Spec, req commands.Request) (accounts []model.AccountID, err error) {
	if spec.Accounts != nil {
		defer func() {
			if recover() != nil {
				accounts, err = nil, errors.New("the command could not say which accounts it touches")
			}
		}()
		if accounts, err = spec.Accounts(ctx, req); err != nil {
			return nil, err
		}
	}
	if len(accounts) == 0 {
		accounts = []model.AccountID{model.AccountID(req.Account)}
	}
	return accounts, nil
}

// confirm asks the owner about a job's command (ask) and logs the ask with its answer.
func (s *Server) confirm(ctx context.Context, j *job, ask protocol.Ask) error {
	_, err := s.confirmChoice(ctx, j, ask)
	return err
}

// confirmChoice is confirm answering which of the ask's options allowed it.
func (s *Server) confirmChoice(ctx context.Context, j *job, ask protocol.Ask) (string, error) {
	if j == nil {
		return s.confirmLogged(ctx, nil, ask, "", "")
	}
	return s.confirmLogged(ctx, j, ask, j.command, string(j.class))
}

// confirmSetting asks the owner about a change of the setting key and logs the ask with its
// answer, a standing rule's class as the class.
func (s *Server) confirmSetting(ctx context.Context, key string, ask protocol.Ask) error {
	_, class, _ := parseRuleKey(key)
	_, err := s.confirmLogged(ctx, nil, ask, "settings", class)
	return err
}

// confirmLogged asks the owner (ask) and logs the ask with its answer: the job, the command and
// its class, never what it was about.
func (s *Server) confirmLogged(ctx context.Context, j *job, ask protocol.Ask, command, class string) (string, error) {
	answer, err := s.ask(ctx, j, ask)
	id := ""
	if j != nil {
		id = j.id
	}
	s.log.Info("ask", "job", id, "command", command, "class", class, "outcome", askOutcome(err))
	return answer, err
}

// askOutcome names an ask's answer for the log.
func askOutcome(err error) string {
	var f *commands.Failure
	switch {
	case err == nil:
		return "approved"
	case errors.As(err, &f) && f.Code == protocol.CodeDeclined && f.Msg == protocol.DeclinedNoAnswer:
		return "no_answer"
	case errors.As(err, &f) && f.Code == protocol.CodeDeclined:
		return "said_no"
	case errors.As(err, &f):
		return f.Code
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	}
	return "failed"
}

// ask asks the owner: the verified Outwright apps connected, else the system alert (which answers
// only ok or cancel). It answers the option that allowed it: ask's own options, ok and cancel when
// it has none. No answer in time, a no, an answer not offered, or a dismissed alert is declined;
// a client that went is cancelled.
func (s *Server) ask(ctx context.Context, j *job, ask protocol.Ask) (string, error) {
	ask.Kind = protocol.KindConfirm
	if len(ask.Options) == 0 {
		ask.Options = []string{protocol.AnswerOK, protocol.AnswerCancel}
	}
	apps := s.verifiedConns()
	alert := s.cfg.Platform.Alert
	if len(apps) == 0 && alert == nil {
		return "", commands.Fail(protocol.CodeOwnerNeeded, "no Outwright app is connected and the system cannot ask")
	}
	reason := reasonAlert
	first := func(ctx context.Context) (protocol.Answer, error) {
		ok, err := alert.Confirm(ctx, "Outwright", alertSafe(ask.Text, maxAlertText), reportLines(ask.Report))
		if err != nil {
			return protocol.Answer{}, commands.Fail(protocol.CodeOwnerNeeded, "the system alert could not be shown")
		}
		if !ok {
			return protocol.Answer{Text: protocol.AnswerCancel}, nil
		}
		return protocol.Answer{Text: protocol.AnswerOK}, nil
	}
	if len(apps) > 0 {
		reason = reasonApp
		targets := make([]reach, 0, len(apps))
		for _, c := range apps {
			// A broadcast session: a verified app watches no job, so it is asked outside one.
			targets = append(targets, reach{c, c.broadcastSession})
		}
		first = func(ctx context.Context) (protocol.Answer, error) { return askFirst(ctx, targets, ask) }
	}
	a, err := s.waitForAnswer(ctx, j, ask, reason, first)
	if err != nil {
		return "", err
	}
	if a.Text == protocol.AnswerCancel || !slices.Contains(ask.Options, a.Text) {
		return "", commands.Fail(protocol.CodeDeclined, protocol.DeclinedSaidNo)
	}
	return a.Text, nil
}

func (s *Server) verifiedConns() []*conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*conn
	for c := range s.conns {
		if c.ownersApp() {
			out = append(out, c)
		}
	}
	return out
}

// What a system alert shows is capped, so no value can push the lines that matter out of view.
const (
	maxAlertLines = 20
	maxAlertLine  = 200
	maxAlertText  = 500
)

// reportLines turns a confirm's report into the lines of a system alert: one "key: value" per
// field, in key order, a list joined by commas. The values come from what an agent sent, so no
// value can start a line of its own, reorder the text or run on without end.
func reportLines(report json.RawMessage) []string {
	var fields map[string]any
	if len(report) == 0 || json.Unmarshal(report, &fields) != nil {
		return nil
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, min(len(keys), maxAlertLines)+1)
	for i, k := range keys {
		if i == maxAlertLines {
			lines = append(lines, fmt.Sprintf("…and %d more", len(keys)-i))
			break
		}
		lines = append(lines, alertSafe(k+": "+reportValue(fields[k]), maxAlertLine))
	}
	return lines
}

// alertSafe makes a text fit for one line of a system alert: every control, line or paragraph
// separator and direction override becomes a space, and it is cut at limit characters.
func alertSafe(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if protocol.UnsafeToShow(r) {
			return ' '
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > limit {
		s = string([]rune(s)[:limit]) + "…"
	}
	return s
}

func reportValue(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, p := range v {
			parts = append(parts, reportValue(p))
		}
		return strings.Join(parts, ", ")
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// confirmFor is what the owner is asked about a command: its own Confirm, or its title. A
// Confirm that panics fails the command, never the daemon.
func confirmFor(spec commands.Spec, req commands.Request) (ask protocol.Ask, err error) {
	if spec.Confirm == nil {
		return protocol.Ask{Text: spec.Title + "?"}, nil
	}
	defer func() {
		if recover() != nil {
			err = errors.New("the command could not say what it would do")
		}
	}()
	return spec.Confirm(req), nil
}

// gated runs the gate for a job's command, then the command.
func (s *Server) gated(ctx context.Context, j *job, spec commands.Spec, req commands.Request) (protocol.Event, protocol.Secrets) {
	secrets := secretValues(spec, req)
	var err error
	req.Prepared, err = prepare(ctx, spec, req)
	var accounts []model.AccountID
	if err == nil {
		accounts, err = touched(ctx, spec, req)
	}
	var ask protocol.Ask
	if err == nil {
		ask, err = confirmFor(spec, req)
		ask = scrubAsk(ask, secrets)
	}
	if err == nil {
		if req.Owner {
			err = ownerCheck(ask, forced(req.Prepared), req.Chosen)
		} else {
			err = s.check(ctx, j, gateCommand(spec.Command, req.Prepared), accounts, ask, forced(req.Prepared))
		}
	}
	switch {
	case errors.Is(err, errDraftsOnly):
		req.DraftsOnly = true
	case err != nil:
		// An ask's answer is logged with the ask (confirmLogged); this is the gate stopping it.
		if code := codeOf(err); code != protocol.CodeDeclined && code != protocol.CodeOwnerNeeded {
			s.log.Info("gate", "job", j.id, "command", spec.Name, "outcome", code)
		}
		return scrubEvent(failureEvent(j.id, spec.Name, err), secrets), nil
	}
	return s.execute(ctx, j.id, spec, req, &jobSink{s: s, j: j})
}

func codeOf(err error) string {
	var f *commands.Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return "failed"
}

var ruleNames = []string{ruleAsk, ruleAlways, ruleDrafts, ruleNever}

// parseRuleKey reads a settings key gate.<account>.<class>.
func parseRuleKey(key string) (account, class string, ok bool) {
	rest, isGate := strings.CutPrefix(key, "gate.")
	i := strings.LastIndex(rest, ".")
	if !isGate || i < 0 {
		return "", "", false
	}
	account, class = rest[:i], rest[i+1:]
	return account, class, class == string(protocol.ClassSend) || class == string(protocol.ClassDelete)
}

// setRule changes a standing rule, which is itself a confirm of the accounts class.
func (s *Server) setRule(ctx context.Context, key string, value json.RawMessage, reset bool, confirm func(context.Context, protocol.Ask) error) (string, error) {
	account, class, ok := parseRuleKey(key)
	if !ok {
		return "", fmt.Errorf("no setting %q", key)
	}
	rule := ruleAsk
	if !reset {
		if err := json.Unmarshal(value, &rule); err != nil || !slices.Contains(ruleNames, rule) {
			return "", fmt.Errorf("a rule is one of %s", strings.Join(ruleNames, ", "))
		}
	}
	if s.cfg.Rules == nil {
		return "", errors.New("this daemon keeps no rules")
	}
	what := map[string]string{ruleAsk: "ask you first", ruleAlways: "go ahead without asking", ruleDrafts: "only save drafts", ruleNever: "never be allowed"}[rule]
	report, _ := json.Marshal(map[string]string{"account": account, "class": class, "rule": rule})
	err := confirm(ctx, protocol.Ask{Text: fmt.Sprintf("Let agents %s: %s in this account?", class, what), Report: report})
	if err != nil {
		return "", err
	}
	if err := s.cfg.Rules.SetRule(account, class, rule); err != nil {
		return "", err
	}
	s.cfg.Grants.End(account, class)
	s.log.Info("gate rule changed", "class", class)
	return rule, nil
}
