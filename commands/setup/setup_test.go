// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
	setupservice "github.com/outwright/outwright-engine/services/setup"
)

// testPart is a part holding two accounts, and on the side it is brought to, two differences.
type testPart struct {
	mu          sync.Mutex
	differences []setupservice.Difference
	imported    []setupservice.Choices
}

func (p *testPart) Name() string                           { return "accounts" }
func (p *testPart) Title() string                          { return "Accounts" }
func (p *testPart) Version() int                           { return 1 }
func (p *testPart) Export(context.Context) ([]byte, error) { return []byte(`{"accounts":2}`), nil }
func (p *testPart) Summary([]byte) ([]setupservice.Item, error) {
	return []setupservice.Item{{Kind: setupservice.ItemAccount, Label: "pat@example.org"},
		{Kind: setupservice.ItemAccount, Label: "bo@example.org"}}, nil
}
func (p *testPart) Items(ctx context.Context) []setupservice.Item {
	items, _ := p.Summary(nil)
	return items
}
func (p *testPart) Differences(context.Context, []byte) []setupservice.Difference {
	return p.differences
}
func (p *testPart) Import(_ context.Context, _ []byte, _ int, c setupservice.Choices) setupservice.Report {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.imported = append(p.imported, c)
	return setupservice.Report{Added: []setupservice.Item{{Kind: setupservice.ItemAccount, Label: "bo@example.org"}}}
}

func (p *testPart) imports() []setupservice.Choices {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.imported)
}

func twoDifferences() []setupservice.Difference {
	return []setupservice.Difference{
		{Kind: setupservice.DifferenceServers, Part: "accounts", Label: "pat@example.org", ID: "servers:pat", Here: "imap.here.example.org", There: "imap.there.example.org", State: "a"},
		{Kind: setupservice.DifferenceSignature, Part: "accounts", Label: "pat@example.org", ID: "signature:pat", State: "b"},
	}
}

func exchangeOf(p setupservice.Part) *setupservice.Exchange {
	r := &setupservice.Registry{}
	r.Register(p)
	return &setupservice.Exchange{Parts: r, Device: "Test Mac"}
}

// owner is the owner's app or terminal: it answers each setup question with answer, and records
// what it was asked and told. An agent's question is refused.
type owner struct {
	mu       sync.Mutex
	asked    []protocol.Ask
	told     []string
	notes    []string
	answer   func(n int, q protocol.Ask) (protocol.Answer, error)
	agentAsk int
}

func (o *owner) Progress(note string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.notes = append(o.notes, note)
}

func (o *owner) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.agentAsk++
	return protocol.Answer{}, errors.New("not the owner")
}

func (o *owner) AskOwner(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	o.mu.Lock()
	o.asked = append(o.asked, q)
	n := len(o.asked)
	o.mu.Unlock()
	return o.answer(n, q)
}

func (o *owner) TellOwner(_ context.Context, note string, _ any) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.told = append(o.told, note)
	return nil
}

// agent is a sink that cannot reach the owner.
type agent struct{}

func (agent) Progress(string) {}
func (agent) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("no")
}

func run(t *testing.T, d Deps, name string, params map[string]string, ctx context.Context, sink commands.Sink) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	if d.Transfers == nil {
		d.Transfers = transfer.New()
	}
	for _, s := range append(Commands(d), transfer.Commands(d.Transfers)...) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve(name, params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(ctx, commands.Request{Params: resolved}, sink)
}

type exported struct {
	Download   string `json:"download"`
	Size       int    `json:"size"`
	Passphrase string `json:"passphrase"`
}

// download is the file a setup.export answered, read piece by piece with transfer.download.
func download(t *testing.T, d Deps, e exported) []byte {
	t.Helper()
	var file []byte
	for len(file) < e.Size {
		res, err := run(t, d, "transfer.download", map[string]string{"download": e.Download, "offset": strconv.Itoa(len(file))},
			context.Background(), agent{})
		if err != nil {
			t.Fatal(err)
		}
		var piece struct {
			Data string `json:"data"`
		}
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &piece); err != nil {
			t.Fatal(err)
		}
		data, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil || len(data) == 0 || len(b) >= 1<<20 {
			t.Fatalf("a piece of %d octets: %v", len(b), err)
		}
		file = append(file, data...)
	}
	return file
}

// exportFile makes a setup file on the other device, with a passphrase it makes.
func exportFile(t *testing.T) (data, passphrase string) {
	t.Helper()
	d := Deps{Exchange: exchangeOf(&testPart{}), Transfers: transfer.New()}
	res, err := run(t, d, "setup.export", nil, context.Background(), &owner{})
	if err != nil {
		t.Fatal(err)
	}
	var e exported
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &e); err != nil || e.Download == "" || e.Passphrase == "" {
		t.Fatalf("%s %v", b, err)
	}
	if !slices.Contains(res.Private, e.Passphrase) || !slices.Contains(res.Private, e.Download) {
		t.Errorf("the passphrase made and the download are not the submitter's alone: %+v", res)
	}
	return base64.StdEncoding.EncodeToString(download(t, d, e)), e.Passphrase
}

func answering(answers ...protocol.Answer) func(int, protocol.Ask) (protocol.Answer, error) {
	return func(n int, _ protocol.Ask) (protocol.Answer, error) {
		if n > len(answers) {
			return protocol.Answer{}, errors.New("asked too often")
		}
		return answers[n-1], nil
	}
}

// An import with two differences lists what comes, asks each difference of the owner, never the
// agent, in the spec's words, and keeps each answer.
func TestAnImportWithTwoDifferencesAsksTwiceAndKeepsEachAnswer(t *testing.T) {
	data, pass := exportFile(t)
	here := &testPart{differences: twoDifferences()}
	var changed int
	d := Deps{Exchange: exchangeOf(here), Changed: func(context.Context) error { changed++; return nil }}
	o := &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerUse},
		protocol.Answer{Text: protocol.AnswerKeep})}
	res, err := run(t, d, "setup.import", map[string]string{"data": data, "passphrase": pass}, context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.asked) != 3 || o.agentAsk != 0 {
		t.Fatalf("asked %+v, the agent %d times", o.asked, o.agentAsk)
	}
	var kinds []string
	for _, q := range o.asked {
		var report struct {
			Kind  string `json:"kind"`
			Title struct{ En, Sv string }
		}
		if q.Kind != protocol.KindSetup || json.Unmarshal(q.Report, &report) != nil || report.Title.Sv == "" || q.Text == "" {
			t.Errorf("question %+v", q)
		}
		kinds = append(kinds, report.Kind)
	}
	if !slices.Equal(kinds, []string{"list", "servers", "signature"}) {
		t.Errorf("kinds %v", kinds)
	}
	if !slices.Equal(o.asked[1].Options, []string{protocol.AnswerUse, protocol.AnswerKeep, protocol.AnswerCancel}) {
		t.Errorf("options %v", o.asked[1].Options)
	}
	imports := here.imports()
	if len(imports) != 1 || !imports[0].Replaces("servers:pat") || imports[0].Replaces("signature:pat") {
		t.Errorf("imported %+v", imports)
	}
	if changed != 1 || res.Answer == "" {
		t.Errorf("changed %d, %+v", changed, res)
	}
}

// The accounts switched off in the list are left off, and their differences not asked.
func TestAnAccountSwitchedOffIsLeftOff(t *testing.T) {
	data, pass := exportFile(t)
	here := &testPart{differences: twoDifferences()}
	o := &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse, LeaveOff: []string{"Pat@example.org"}})}
	if _, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": pass},
		context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if imports := here.imports(); len(o.asked) != 1 || len(imports) != 1 || !imports[0].LeavesOff("pat@example.org") {
		t.Errorf("asked %d, imported %+v", len(o.asked), imports)
	}
}

// A job cancelled while the owner is asked, or the owner stopping, adds nothing.
func TestACancelledOrStoppedImportAddsNothing(t *testing.T) {
	data, pass := exportFile(t)
	params := map[string]string{"data": data, "passphrase": pass}

	here := &testPart{differences: twoDifferences()}
	ctx, cancel := context.WithCancel(context.Background())
	o := &owner{answer: func(n int, q protocol.Ask) (protocol.Answer, error) {
		if n < 3 {
			return protocol.Answer{Text: protocol.AnswerUse}, nil
		}
		cancel()
		return protocol.Answer{}, context.Canceled
	}}
	if _, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", params, ctx, o); err == nil || len(here.imports()) != 0 {
		t.Errorf("cancelled: %v, imported %+v", err, here.imports())
	}

	stopped := &testPart{differences: twoDifferences()}
	o = &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerCancel})}
	_, err := run(t, Deps{Exchange: exchangeOf(stopped)}, "setup.import", params, context.Background(), o)
	var f *commands.Failure
	if !errors.As(err, &f) || f.Code != protocol.CodeDeclined || len(stopped.imports()) != 0 {
		t.Errorf("stopped: %v, imported %+v", err, stopped.imports())
	}
}

// A passphrase given is in no answer, note or error, and the wrong one adds nothing.
func TestAPassphraseIsInNoAnswerNoteOrError(t *testing.T) {
	const typed = "abacus abdomen abdominal abide abiding ability"
	o := &owner{}
	res, err := run(t, Deps{Exchange: exchangeOf(&testPart{})}, "setup.export", map[string]string{"passphrase": typed}, context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "abacus") || slices.ContainsFunc(res.Private, func(v string) bool { return strings.Contains(v, "abacus") }) {
		t.Errorf("the answer carries it: %s", b)
	}
	data, _ := exportFile(t)
	here := &testPart{}
	_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": typed}, context.Background(), o)
	if err == nil || strings.Contains(err.Error(), "abacus") || len(here.imports()) != 0 || len(o.asked) != 0 {
		t.Errorf("%v, imported %+v", err, here.imports())
	}
	for _, n := range append(o.notes, o.told...) {
		if strings.Contains(n, "abacus") {
			t.Errorf("note %q", n)
		}
	}
	// Nothing for a passphrase, or not base64, is resolve_failed; a passphrase of any other text is
	// only the wrong one, and is not in the error either.
	_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": "  "}, context.Background(), o)
	if code(err) != protocol.CodeResolveFailed {
		t.Errorf("not a passphrase: %v", err)
	}
	_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": "hunter2"}, context.Background(), o)
	if err == nil || strings.Contains(err.Error(), "hunter2") || len(here.imports()) != 0 {
		t.Errorf("wrong passphrase: %v", err)
	}
	_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": "%%%", "passphrase": typed}, context.Background(), o)
	if code(err) != protocol.CodeResolveFailed {
		t.Errorf("not base64: %v", err)
	}
}

// Without a way to the owner (an agent alone), an import asks nobody and adds nothing.
func TestAnImportWithNobodyToAskIsOwnerNeeded(t *testing.T) {
	data, pass := exportFile(t)
	here := &testPart{}
	_, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": pass}, context.Background(), agent{})
	if code(err) != protocol.CodeOwnerNeeded || len(here.imports()) != 0 {
		t.Errorf("%v", err)
	}
}

func code(err error) string {
	var f *commands.Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

// The program that asks for a setup file, or for a setup to go to a device, can take every
// password and key: the owner's confirm says so in its report, and no agent is offered either.
// Bringing a setup here says nothing of the kind.
func TestTheConfirmSaysTheRequesterGetsEverySecret(t *testing.T) {
	for _, s := range Commands(Deps{}) {
		if s.Confirm == nil {
			continue
		}
		var report struct {
			RequesterGetsSecrets bool `json:"requester_gets_secrets"`
		}
		ask := s.Confirm(commands.Request{Params: map[string]string{}})
		if len(ask.Report) > 0 {
			if err := json.Unmarshal(ask.Report, &report); err != nil {
				t.Fatalf("%s: %v", s.Name, err)
			}
		}
		hands := s.Name == "setup.export" || s.Name == "setup.send"
		if report.RequesterGetsSecrets != hands || s.NotForAgents != hands {
			t.Errorf("%s: report %s, not for agents %v", s.Name, ask.Report, s.NotForAgents)
		}
	}
	names := []string{}
	for _, s := range Commands(Deps{}) {
		names = append(names, s.Name)
	}
	if !slices.Contains(names, "setup.send") {
		t.Errorf("no setup.send in %v", names)
	}
}

// While a passphrase is typed, setup.words suggests the words of the list that begin with its last
// word, never a hyphenated one (the hyphen separates the words when typed), at most four; with no
// setup at all it still answers, and what was typed is in no answer.
func TestWordsSuggestTheListsWordsForWhatWasTyped(t *testing.T) {
	words := func(prefix string) []string {
		t.Helper()
		res, err := run(t, Deps{}, "setup.words", map[string]string{"prefix": prefix}, context.Background(), agent{})
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Words []string `json:"words"`
		}
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &answer); err != nil || answer.Words == nil {
			t.Fatalf("%s %v", b, err)
		}
		if strings.Contains(res.Answer, prefix) {
			t.Errorf("the answer %q shows what was typed", res.Answer)
		}
		return answer.Words
	}
	if got := words("abac"); !slices.Equal(got, []string{"abacus"}) {
		t.Errorf("abac: %v", got)
	}
	if got := words("ABAC"); !slices.Equal(got, []string{"abacus"}) {
		t.Errorf("case: %v", got)
	}
	if got := words("a"); len(got) != 4 {
		t.Errorf("a: %d words, %v", len(got), got)
	}
	if got := words("yo"); slices.Contains(got, "yo-yo") || len(got) == 0 {
		t.Errorf("yo: %v", got)
	}
	if got := words("zzzz"); len(got) != 0 {
		t.Errorf("zzzz: %v", got)
	}
}

// A code shown by a device going the same way as this one points to the command going the other.
func TestACodeForTheOtherWayPointsToTheOtherCommand(t *testing.T) {
	for command, other := range map[string]string{"setup.pair": "setup.send", "setup.send": "setup.pair"} {
		var fail *commands.Failure
		if err := setupErr(command, setupservice.ErrNotThisWay); !errors.As(err, &fail) || fail.Use != other {
			t.Errorf("%s: %v, want a pointer to %s", command, err, other)
		}
	}
}
