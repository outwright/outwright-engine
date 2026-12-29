// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	Download string `json:"download"`
	Size     int    `json:"size"`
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

// exportFile makes a setup file on the other device, with a passphrase the owner chose there.
func exportFile(t *testing.T) (data, passphrase string) {
	t.Helper()
	const chosen = "my sister bakes bread every sunday in Lund"
	d := Deps{Exchange: exchangeOf(&testPart{}), Transfers: transfer.New()}
	res, err := run(t, d, "setup.export", map[string]string{"passphrase": chosen}, context.Background(), &owner{})
	if err != nil {
		t.Fatal(err)
	}
	var e exported
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &e); err != nil || e.Download == "" || strings.Contains(string(b), "passphrase") {
		t.Fatalf("%s %v", b, err)
	}
	if !slices.Contains(res.Private, e.Download) {
		t.Errorf("the download is not the submitter's alone: %+v", res)
	}
	return base64.StdEncoding.EncodeToString(download(t, d, e)), chosen
}

func answering(answers ...protocol.Answer) func(int, protocol.Ask) (protocol.Answer, error) {
	return func(n int, _ protocol.Ask) (protocol.Answer, error) {
		if n > len(answers) {
			return protocol.Answer{}, errors.New("asked too often")
		}
		return answers[n-1], nil
	}
}

// runOwned is run as the transport runs a command on the owner's own connection (owned) or another.
func runOwned(t *testing.T, d Deps, params map[string]string, owned bool, sink commands.Sink) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	d.Transfers = transfer.New()
	for _, s := range Commands(d) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve("setup.import", params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(context.Background(), commands.Request{Params: resolved, Owner: owned}, sink)
}

// failure is why a setup command failed, as its error's payload says it.
func failure(t *testing.T, err error) (code, why string) {
	t.Helper()
	var f *commands.Failure
	if !errors.As(err, &f) {
		t.Fatalf("not a failure with a code: %v", err)
	}
	var payload struct {
		Failure string `json:"failure"`
	}
	if len(f.Payload) > 0 {
		if err := json.Unmarshal(f.Payload, &payload); err != nil {
			t.Fatal(err)
		}
	}
	return f.Code, payload.Failure
}

// bigPart is a part holding size octets of noise; in a file it takes a third more (base64).
type bigPart struct {
	name    string
	content []byte
	got     []byte
}

func newBigPart(t *testing.T, name string, size int) *bigPart {
	t.Helper()
	noise := make([]byte, size*3/4)
	_, _ = rand.Read(noise)
	content, err := json.Marshal(map[string]string{"noise": base64.StdEncoding.EncodeToString(noise)})
	if err != nil {
		t.Fatal(err)
	}
	return &bigPart{name: name, content: content}
}

func (p *bigPart) Name() string                                                  { return p.name }
func (p *bigPart) Title() string                                                 { return "Noise" }
func (p *bigPart) Version() int                                                  { return 1 }
func (p *bigPart) Export(context.Context) ([]byte, error)                        { return p.content, nil }
func (p *bigPart) Summary([]byte) ([]setupservice.Item, error)                   { return nil, nil }
func (p *bigPart) Items(context.Context) []setupservice.Item                     { return nil }
func (p *bigPart) Differences(context.Context, []byte) []setupservice.Difference { return nil }
func (p *bigPart) Import(_ context.Context, content []byte, _ int, _ setupservice.Choices) setupservice.Report {
	p.got = bytes.Clone(content)
	return setupservice.Report{}
}

func bigExchange(parts ...setupservice.Part) *setupservice.Exchange {
	r := &setupservice.Registry{}
	for _, p := range parts {
		r.Register(p)
	}
	return &setupservice.Exchange{Parts: r, Device: "Test Mac"}
}

// upload sends file to transfer.upload in pieces of at most protocol.TransferChunk, answering the
// upload it is.
func upload(t *testing.T, d Deps, file []byte) string {
	t.Helper()
	token := ""
	for offset := 0; offset < len(file); offset += protocol.TransferChunk {
		params := map[string]string{"size": strconv.Itoa(len(file)), "offset": strconv.Itoa(offset),
			"data": base64.StdEncoding.EncodeToString(file[offset:min(offset+protocol.TransferChunk, len(file))])}
		if token != "" {
			params["upload"] = token
		}
		res, err := run(t, d, "transfer.upload", params, context.Background(), agent{})
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Upload string `json:"upload"`
		}
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &answer); err != nil || (token == "") != (answer.Upload != "") {
			t.Fatalf("%s %v", b, err)
		}
		if token == "" {
			token = answer.Upload
		}
	}
	return token
}

func code(err error) string {
	var f *commands.Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

func isCode(err error, code string) bool {
	var f *commands.Failure
	return errors.As(err, &f) && f.Code == code
}

// A setup moves from one device to another: made on one, brought in on the other, the owner asked
// about what differs, nothing of the passphrase shown, a large file moved in pieces.
func TestMovingASetup(t *testing.T) {
	const typed = "abacus abdomen abdominal abide abiding ability ablaze able abnormal abrasion"
	data, pass := exportFile(t)
	background := context.Background()
	importParams := map[string]string{"data": data, "passphrase": pass}
	if !t.Run("the confirm says the requester gets every secret, for export and send alone, and what a setup carries is listed without one", func(t *testing.T) {
		names := []string{}
		for _, s := range Commands(Deps{}) {
			names = append(names, s.Name)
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
		if !slices.Contains(names, "setup.send") {
			t.Errorf("no setup.send in %v", names)
		}
		res, err := run(t, Deps{Exchange: exchangeOf(&testPart{})}, "setup.items", nil, background, agent{})
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Items []setupservice.Item `json:"items"`
		}
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &answer); err != nil || !slices.Contains(answer.Items,
			setupservice.Item{Kind: setupservice.ItemAccount, Label: "bo@example.org"}) {
			t.Errorf("%s %v", b, err)
		}
	}) {
		return
	}
	if !t.Run("a passphrase being typed is told how far it has got, never shown back", func(t *testing.T) {
		strength := func(text string) (int, bool) {
			t.Helper()
			res, err := run(t, Deps{}, "setup.strength", map[string]string{"passphrase": text}, background, agent{})
			if err != nil {
				t.Fatal(err)
			}
			var answer StrengthAnswer
			b, _ := json.Marshal(res.Payload)
			if err := json.Unmarshal(b, &answer); err != nil {
				t.Fatalf("%s %v", b, err)
			}
			if text != "" && strings.Contains(res.Answer+string(b), text) {
				t.Errorf("the answer shows what was typed")
			}
			return answer.Share, answer.Enough
		}
		short, shortEnough := strength("my sister bakes")
		if shortEnough || short <= 0 || short >= 100 {
			t.Errorf("a few words: %d %v", short, shortEnough)
		}
		if share, enough := strength("my sister bakes bread every sunday in Lund"); !enough || share != 100 {
			t.Errorf("a sentence: %d %v", share, enough)
		}
		if share, enough := strength(""); enough || share != 0 {
			t.Errorf("nothing: %d %v", share, enough)
		}
	}) {
		return
	}
	if !t.Run("words are suggested from the list for what is typed, never a hyphenated one and at most four", func(t *testing.T) {
		words := func(prefix string) []string {
			t.Helper()
			res, err := run(t, Deps{}, "setup.words", map[string]string{"prefix": prefix}, background, agent{})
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
	}) {
		return
	}
	if !t.Run("an import with two differences lists what comes, asks the owner each, never the agent, and keeps each answer", func(t *testing.T) {
		here := &testPart{differences: twoDifferences()}
		var changed int
		d := Deps{Exchange: exchangeOf(here), Changed: func(context.Context) error { changed++; return nil }}
		o := &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerUse},
			protocol.Answer{Text: protocol.AnswerKeep})}
		res, err := run(t, d, "setup.import", importParams, background, o)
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
	}) {
		return
	}
	if !t.Run("an account switched off in the list is left off and its differences are not asked", func(t *testing.T) {
		here := &testPart{differences: twoDifferences()}
		o := &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse, LeaveOff: []string{"Pat@example.org"}})}
		if _, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", importParams, background, o); err != nil {
			t.Fatal(err)
		}
		if imports := here.imports(); len(o.asked) != 1 || len(imports) != 1 || !imports[0].LeavesOff("pat@example.org") {
			t.Errorf("asked %d, imported %+v", len(o.asked), imports)
		}
	}) {
		return
	}
	if !t.Run("a job cancelled while the owner is asked, or the owner stopping, adds nothing", func(t *testing.T) {
		here := &testPart{differences: twoDifferences()}
		ctx, cancel := context.WithCancel(background)
		o := &owner{answer: func(n int, q protocol.Ask) (protocol.Answer, error) {
			if n < 3 {
				return protocol.Answer{Text: protocol.AnswerUse}, nil
			}
			cancel()
			return protocol.Answer{}, context.Canceled
		}}
		if _, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", importParams, ctx, o); err == nil || len(here.imports()) != 0 {
			t.Errorf("cancelled: %v, imported %+v", err, here.imports())
		}
		stopped := &testPart{differences: twoDifferences()}
		o = &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerCancel})}
		_, err := run(t, Deps{Exchange: exchangeOf(stopped)}, "setup.import", importParams, background, o)
		if !isCode(err, protocol.CodeDeclined) || len(stopped.imports()) != 0 {
			t.Errorf("stopped: %v, imported %+v", err, stopped.imports())
		}
	}) {
		return
	}
	if !t.Run("with nobody to ask an import is owner-needed and adds nothing", func(t *testing.T) {
		here := &testPart{}
		_, err := run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", importParams, background, agent{})
		if !isCode(err, protocol.CodeOwnerNeeded) || len(here.imports()) != 0 {
			t.Errorf("%v", err)
		}
	}) {
		return
	}
	if !t.Run("a passphrase given is in no answer, note or error, and a wrong one adds nothing", func(t *testing.T) {
		o := &owner{}
		res, err := run(t, Deps{Exchange: exchangeOf(&testPart{})}, "setup.export", map[string]string{"passphrase": typed}, background, o)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		if strings.Contains(string(b), "abacus") || slices.ContainsFunc(res.Private, func(v string) bool { return strings.Contains(v, "abacus") }) {
			t.Errorf("the answer carries it: %s", b)
		}
		here := &testPart{}
		_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": typed}, background, o)
		if err == nil || strings.Contains(err.Error(), "abacus") || len(here.imports()) != 0 || len(o.asked) != 0 {
			t.Errorf("%v, imported %+v", err, here.imports())
		}
		for _, n := range append(o.notes, o.told...) {
			if strings.Contains(n, "abacus") {
				t.Errorf("note %q", n)
			}
		}
		_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": data, "passphrase": "hunter2"}, background, o)
		if err == nil || strings.Contains(err.Error(), "hunter2") || len(here.imports()) != 0 {
			t.Errorf("wrong passphrase: %v", err)
		}
		_, err = run(t, Deps{Exchange: exchangeOf(here)}, "setup.import", map[string]string{"data": "%%%", "passphrase": typed}, background, o)
		if !isCode(err, protocol.CodeResolveFailed) {
			t.Errorf("not base64: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a setup that fails says why in its payload", func(t *testing.T) {
		d := Deps{Exchange: exchangeOf(&testPart{})}
		o := &owner{answer: answering()}
		for _, c := range []struct {
			name, command string
			params        map[string]string
			code, why     string
		}{
			{"wrong passphrase", "setup.import", map[string]string{"data": data, "passphrase": typed},
				protocol.FailedCode("setup.import"), "wrongPassphrase"},
			{"not a passphrase", "setup.import", map[string]string{"data": data, "passphrase": "  "}, protocol.CodeResolveFailed, "notAPassphrase"},
			{"too weak", "setup.export", map[string]string{"passphrase": "hunter2"}, protocol.CodeResolveFailed, "weakPassphrase"},
			{"an empty passphrase", "setup.export", map[string]string{"passphrase": ""}, protocol.CodeResolveFailed, "notAPassphrase"},
			{"damaged", "setup.import", map[string]string{"data": base64.StdEncoding.EncodeToString([]byte("not a setup")),
				"passphrase": typed}, protocol.FailedCode("setup.import"), "malformed"},
			{"not a code", "setup.send", map[string]string{"code": "OWSETUP:not a code"}, protocol.CodeResolveFailed, "notACode"},
			{"no neighbours", "setup.pair", nil, protocol.FailedCode("setup.pair"), "noNeighbours"},
		} {
			_, err := run(t, d, c.command, c.params, background, o)
			if code, why := failure(t, err); code != c.code || why != c.why {
				t.Errorf("%s: %s, %q", c.name, code, why)
			}
		}
		// Where setups move by pairing alone the failure is still the structured noNeighbours.
		d.PairingOnly = true
		_, err := run(t, d, "setup.pair", nil, background, o)
		if _, why := failure(t, err); why != "noNeighbours" {
			t.Errorf("no neighbours, by pairing alone: %v", err)
		}
		// The sending side's part refusing one more device says Plus is needed, as the vault does.
		var limit *commands.Failure
		if err := setupErr("setup.send", fmt.Errorf("a part: %w", setupservice.ErrDeviceLimit)); !errors.As(err, &limit) || limit.Code != "plus_required" {
			t.Errorf("one device too many: %v", err)
		}
		for command, other := range map[string]string{"setup.pair": "setup.send", "setup.send": "setup.pair"} {
			var fail *commands.Failure
			if err := setupErr(command, setupservice.ErrNotThisWay); !errors.As(err, &fail) || fail.Use != other {
				t.Errorf("%s: %v, want a pointer to %s", command, err, other)
			}
		}
	}) {
		return
	}
	if !t.Run("the phone's handover on the owner's connection asks nothing and keeps what is here, on any other it is an ordinary import", func(t *testing.T) {
		here := &testPart{differences: twoDifferences()}
		o := &owner{answer: answering()}
		_, err := runOwned(t, Deps{Exchange: exchangeOf(here)},
			map[string]string{"data": data, "passphrase": pass, "handover": protocol.BoolYes}, true, o)
		if err != nil {
			t.Fatal(err)
		}
		if len(o.asked) != 0 {
			t.Fatalf("asked %d questions", len(o.asked))
		}
		imports := here.imports()
		if len(imports) != 1 || !imports[0].Handover || imports[0].Replaces("servers:pat") || imports[0].Replaces("signature:pat") ||
			imports[0].LeavesOff("pat@example.org") {
			t.Fatalf("imported %+v", imports)
		}
		other := &testPart{differences: twoDifferences()}
		o = &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerKeep},
			protocol.Answer{Text: protocol.AnswerKeep})}
		if _, err := runOwned(t, Deps{Exchange: exchangeOf(other)},
			map[string]string{"data": data, "passphrase": pass, "handover": protocol.BoolYes}, false, o); err != nil {
			t.Fatal(err)
		}
		if imports := other.imports(); len(o.asked) != 3 || len(imports) != 1 || imports[0].Handover {
			t.Fatalf("asked %d, imported %+v", len(o.asked), imports)
		}
	}) {
		return
	}
	// A setup of more than a piece, with the largest file taken set to a piece and a half.
	if !t.Run("a large setup goes out and comes in in pieces, none a message over a MiB, and arrives whole", func(t *testing.T) {
		const words = "abacus abdomen abdominal abide abiding ability ablaze able abnormal abrasion"
		max := protocol.TransferChunk * 3 / 2
		from := Deps{Exchange: bigExchange(newBigPart(t, "a", 250<<10), newBigPart(t, "b", 250<<10)), Transfers: transfer.New(), MaxFile: max}
		res, err := run(t, from, "setup.export", map[string]string{"passphrase": words}, background, &owner{})
		if err != nil {
			t.Fatal(err)
		}
		var e exported
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &e); err != nil || e.Size <= protocol.TransferChunk || e.Size > max {
			t.Fatalf("%s %v", b, err)
		}
		file := download(t, from, e)
		if len(file) != e.Size {
			t.Fatalf("downloaded %d of %d", len(file), e.Size)
		}
		if _, err := run(t, from, "transfer.download", map[string]string{"download": e.Download, "offset": "0"}, background, agent{}); err == nil {
			t.Error("the download is still there")
		}
		a, bb := newBigPart(t, "a", 0), newBigPart(t, "b", 0)
		to := Deps{Exchange: bigExchange(a, bb), Transfers: transfer.New(), MaxFile: max}
		token := upload(t, to, file)
		if _, err := run(t, to, "setup.import", map[string]string{"upload": token, "passphrase": words}, background, &owner{}); err != nil {
			t.Fatal(err)
		}
		src := from.Exchange.Parts.Parts()
		if !bytes.Equal(a.got, src[0].(*bigPart).content) || !bytes.Equal(bb.got, src[1].(*bigPart).content) {
			t.Error("the parts did not arrive whole")
		}
		// An upload over the largest, out of order or unknown is refused; so is a file given whole over a piece.
		d := Deps{Exchange: bigExchange(), Transfers: transfer.New(), MaxFile: max}
		over := upload(t, d, make([]byte, max+1))
		if _, err := run(t, d, "setup.import", map[string]string{"upload": over, "passphrase": "x"}, background, &owner{}); !isCode(err, protocol.CodeTooLarge) {
			t.Errorf("over the largest: %v", err)
		}
		piece := base64.StdEncoding.EncodeToString([]byte("abc"))
		small := upload(t, d, []byte("ab"))
		if _, err := run(t, d, "transfer.upload", map[string]string{"upload": small, "size": "2", "offset": "0", "data": piece}, background, agent{}); err == nil {
			t.Error("a piece past the size was taken")
		}
		if _, err := run(t, d, "setup.import", map[string]string{"upload": "nonsense", "passphrase": "x"}, background, &owner{}); err == nil {
			t.Error("an unknown upload was taken")
		}
		whole := base64.StdEncoding.EncodeToString(make([]byte, protocol.TransferChunk+1))
		if _, err := run(t, d, "setup.import", map[string]string{"data": whole, "passphrase": "x"}, background, &owner{}); !isCode(err, protocol.CodeTooLarge) {
			t.Errorf("a whole file over a piece: %v", err)
		}
	}) {
		return
	}
}
