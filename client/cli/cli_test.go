// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// fakeConn is a daemon that answers from a script.
type fakeConn struct {
	catalog protocol.Catalog
	answer  func(protocol.CommandRequest) protocol.Event
	sent    []protocol.CommandRequest
	// settings answers a settings control; nil answers an empty snapshot.
	settings     func(protocol.SettingsRequest) (protocol.SettingsResponse, error)
	settingsSent []protocol.SettingsRequest
	// jobs answers daemon jobs; nil answers one running job.
	jobs []protocol.JobSnapshot
}

func (f *fakeConn) Settings(_ context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	f.settingsSent = append(f.settingsSent, req)
	if f.settings == nil {
		return protocol.SettingsResponse{Snapshot: json.RawMessage(`{"fields":[]}`)}, nil
	}
	return f.settings(req)
}

func (f *fakeConn) Catalog(context.Context) (protocol.Catalog, error) { return f.catalog, nil }
func (f *fakeConn) Run(_ context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	f.sent = append(f.sent, req)
	e := f.answer(req)
	if on != nil {
		on(protocol.Event{Type: protocol.TypeProgress, JobID: "j1", Note: "working"})
		on(e)
	}
	return e, nil
}
func (f *fakeConn) Jobs(context.Context) ([]protocol.JobSnapshot, error) {
	if f.jobs != nil {
		return f.jobs, nil
	}
	return []protocol.JobSnapshot{{ID: "j9", Command: "mail.sync", State: protocol.JobRunning}}, nil
}
func (f *fakeConn) Attach(ctx context.Context, id string, on func(protocol.Event)) (protocol.Event, error) {
	return f.Run(ctx, protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}}, on)
}
func (f *fakeConn) Cancel(context.Context, string) (protocol.JobSnapshot, error) {
	return protocol.JobSnapshot{}, errors.New("unknown_job")
}
func (f *fakeConn) DaemonVersion() string { return "0.3.0" }
func (f *fakeConn) Plan() string          { return "open" }
func (f *fakeConn) Close() error          { return nil }

func newFake() *fakeConn {
	return &fakeConn{
		catalog: protocol.Catalog{Commands: []protocol.Command{
			{Name: "about", CLIPath: "about", Title: "About", Group: "Daemon", Class: protocol.ClassRead, Read: true, Available: true},
			{Name: "mail.write", CLIPath: "mail write", Title: "Write", Group: "Mail", Class: protocol.ClassSend, Available: true,
				Params: []protocol.Param{{Name: "to", Kind: protocol.KindString, Required: true}, {Name: "send", Kind: protocol.KindBool}}},
		}},
		answer: func(req protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done.", Payload: json.RawMessage(`{"version":"0.3.0"}`)}
		},
	}
}

func runCLI(t *testing.T, f *fakeConn, args ...string) (int, string, string) {
	t.Helper()
	code, out, errOut, _ := runCLIModes(t, f, args...)
	return code, out, errOut
}

func runCLIModes(t *testing.T, f *fakeConn, args ...string) (int, string, string, []dialMode) {
	t.Helper()
	var out, errOut bytes.Buffer
	var modes []dialMode
	env := env{dial: func(_ context.Context, m dialMode) (Conn, error) { modes = append(modes, m); return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String(), modes
}

func TestJobControlNeverReplacesTheDaemon(t *testing.T) {
	for _, args := range [][]string{{"daemon", "jobs"}, {"daemon", "attach", "j1"}, {"daemon", "cancel", "j1"}} {
		_, _, _, modes := runCLIModes(t, newFake(), args...)
		if len(modes) != 1 || modes[0] != dialJobControl {
			t.Errorf("%v dialed %v", args, modes)
		}
	}
	if _, _, _, modes := runCLIModes(t, newFake(), "about"); len(modes) != 1 || modes[0] != dialCommand {
		t.Errorf("about dialed %v", modes)
	}
}

// --version is the CLI's own build version, answered without a daemon.
func TestVersionIsTheCLIsOwnWithoutADaemon(t *testing.T) {
	was := Version
	Version = "9.8.7"
	defer func() { Version = was }()
	code, out, _, modes := runCLIModes(t, newFake(), "--version")
	if code != 0 || strings.TrimSpace(out) != "outwright 9.8.7" || len(modes) != 0 {
		t.Fatalf("exit %d, stdout %q, dialed %v", code, out, modes)
	}
}

func TestUsageFromCatalog(t *testing.T) {
	code, _, errOut := runCLI(t, newFake(), "about", "--nope")
	if code != 2 || !strings.Contains(errOut, "nope") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestUnknownCommandIsUsage(t *testing.T) {
	if code, _, _ := runCLI(t, newFake(), "teleport"); code != 2 {
		t.Fatalf("exit %d", code)
	}
}

func TestMissingRequiredParamIsUsage(t *testing.T) {
	f := newFake()
	if code, _, _ := runCLI(t, f, "mail", "write"); code != 2 || len(f.sent) != 0 {
		t.Fatalf("exit %d, sent %v", code, f.sent)
	}
}

func TestParamsReachTheDaemon(t *testing.T) {
	f := newFake()
	code, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org", "--send")
	if code != 0 || len(f.sent) != 1 {
		t.Fatalf("exit %d, sent %v", code, f.sent)
	}
	got := f.sent[0]
	if got.Command != "mail.write" || got.Params["to"] != "a@example.org" || got.Params["send"] != "yes" {
		t.Fatalf("sent %+v", got)
	}
	runCLI(t, f, "mail", "write", "--to=b@example.org", "--send=no")
	if p := f.sent[1].Params; p["to"] != "b@example.org" || p["send"] != "no" {
		t.Fatalf("sent %+v", p)
	}
}

func TestDeclinedExitsThree(t *testing.T) {
	f := newFake()
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: protocol.CodeDeclined, Msg: "the owner said no"}
	}
	if code, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org"); code != 3 {
		t.Fatalf("exit %d", code)
	}
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: protocol.CodeRefused, Msg: "never"}
	}
	if code, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org"); code != 3 {
		t.Fatalf("refused: exit %d", code)
	}
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: "mail.write_failed", Msg: "boom"}
	}
	if code, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org"); code != 1 {
		t.Fatalf("failed: exit %d", code)
	}
}

func TestJSONPrintsPayload(t *testing.T) {
	code, out, _ := runCLI(t, newFake(), "--json", "about")
	var p map[string]string
	if code != 0 || json.Unmarshal([]byte(out), &p) != nil || p["version"] != "0.3.0" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
}

func TestJobsLists(t *testing.T) {
	code, out, _ := runCLI(t, newFake(), "--json", "daemon", "jobs")
	var jobs []protocol.JobSnapshot
	if code != 0 || json.Unmarshal([]byte(out), &jobs) != nil || len(jobs) != 1 || jobs[0].ID != "j9" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
}

func TestCancelOfUnknownJobFails(t *testing.T) {
	if code, _, _ := runCLI(t, newFake(), "daemon", "cancel", "nope"); code != 1 {
		t.Fatalf("exit %d", code)
	}
}

// withAdd is the fake's catalog with accounts.add, whose password is a secret.
func withAdd(f *fakeConn) *fakeConn {
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{
		Name: "accounts.add", CLIPath: "accounts add", Title: "Add an account", Group: "Accounts",
		Class: protocol.ClassAccounts, Available: true,
		Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true},
			{Name: "password", Kind: protocol.KindString, Required: true, Secret: true},
			{Name: "name", Kind: protocol.KindString}},
	})
	return f
}

func runWithInput(t *testing.T, f *fakeConn, input string, args ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	env := env{dial: func(context.Context, dialMode) (Conn, error) { return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(input), &out, &errOut)
	return code, errOut.String()
}

// accounts add <email> reads the password from its input, and takes the address as a word.
func TestAddReadsThePasswordFromItsInput(t *testing.T) {
	f := withAdd(newFake())
	code, errOut := runWithInput(t, f, "hunter2 with spaces\r\nnext line\n", "accounts", "add", "a@example.org", "--name", "Anna")
	if code != 0 || len(f.sent) != 1 {
		t.Fatalf("exit %d, %q, sent %v", code, errOut, f.sent)
	}
	if p := f.sent[0].Params; f.sent[0].Command != "accounts.add" || p["email"] != "a@example.org" ||
		p["password"] != "hunter2 with spaces" || p["name"] != "Anna" {
		t.Errorf("sent %+v", f.sent[0])
	}
}

// A secret is never taken from the arguments: given there, nothing is sent at all.
func TestAPasswordAmongTheArgumentsIsRefused(t *testing.T) {
	for _, args := range [][]string{
		{"accounts", "add", "a@example.org", "--password", "hunter2"},
		{"accounts", "add", "a@example.org", "--password=hunter2"},
	} {
		f := withAdd(newFake())
		code, errOut := runWithInput(t, f, "typed\n", args...)
		if code != 2 || len(f.sent) != 0 || strings.Contains(errOut, "hunter2") {
			t.Errorf("%v: exit %d, %q, sent %v", args, code, errOut, f.sent)
		}
	}
	// No input to read it from is no add either.
	f := withAdd(newFake())
	if code, _ := runWithInput(t, f, "", "accounts", "add", "a@example.org"); code == 0 || len(f.sent) != 0 {
		t.Errorf("exit %d, sent %v", code, f.sent)
	}
}

// A word beyond the command's path is its first required option not given; one too many is usage.
func TestAWordIsTheFirstRequiredOption(t *testing.T) {
	f := newFake()
	if code, _, _ := runCLI(t, f, "mail", "write", "a@example.org"); code != 0 || len(f.sent) != 1 || f.sent[0].Params["to"] != "a@example.org" {
		t.Fatalf("exit %d, sent %v", code, f.sent)
	}
	if code, _, _ := runCLI(t, f, "mail", "write", "a@example.org", "b@example.org"); code != 2 || len(f.sent) != 1 {
		t.Fatalf("exit %d, sent %v", code, f.sent)
	}
}

// withSignIn is the fake's catalog with accounts.add, accounts.provider and accounts.signin, the
// provider claiming the addresses of example.org for the browser.
func withSignIn(f *fakeConn) *fakeConn {
	withAdd(f)
	add := &f.catalog.Commands[len(f.catalog.Commands)-1]
	add.Params = append(add.Params, protocol.Param{Name: "imap", Kind: protocol.KindString})
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "accounts.provider", CLIPath: "accounts provider", Title: "Provider", Group: "Accounts",
			Class: protocol.ClassRead, Read: true, Available: true,
			Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true}}},
		protocol.Command{Name: "accounts.signin", CLIPath: "accounts signin", Title: "Sign in", Group: "Accounts",
			Class: protocol.ClassAccounts, Available: true,
			Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true}, {Name: "provider", Kind: protocol.KindString}}},
	)
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "accounts.provider" {
			if strings.HasSuffix(req.Params["email"], "@example.org") {
				return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"provider":"browser-test","oauth":true}`)}
			}
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"provider":"standard","oauth":false}`)}
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done."}
	}
	return f
}

// accounts add for an address a provider signs in in the browser signs in there, and reads no
// password; for any other address it reads the password as before.
func TestAddSignsInInTheBrowserWhenTheProviderDoes(t *testing.T) {
	f := withSignIn(newFake())
	code, errOut := runWithInput(t, f, "", "accounts", "add", "a@example.org")
	if code != 0 || len(f.sent) != 2 {
		t.Fatalf("exit %d, %q, sent %v", code, errOut, f.sent)
	}
	if got := f.sent[1]; got.Command != "accounts.signin" || got.Params["email"] != "a@example.org" ||
		got.Params["provider"] != "browser-test" || got.Params["password"] != "" {
		t.Errorf("sent %+v", got)
	}
	if strings.Contains(errOut, "password:") {
		t.Errorf("asked for a password: %q", errOut)
	}

	g := withSignIn(newFake())
	code, errOut = runWithInput(t, g, "hunter2\n", "accounts", "add", "a@example.net")
	if code != 0 || len(g.sent) != 2 || g.sent[1].Command != "accounts.add" || g.sent[1].Params["password"] != "hunter2" {
		t.Fatalf("exit %d, %q, sent %v", code, errOut, g.sent)
	}
}

// Servers given by hand are the owner's own: no provider is asked, the password is read.
func TestAddWithServersReadsThePassword(t *testing.T) {
	f := withSignIn(newFake())
	code, errOut := runWithInput(t, f, "hunter2\n", "accounts", "add", "a@example.org", "--imap", "imap.example.org")
	if code != 0 || len(f.sent) != 1 || f.sent[0].Command != "accounts.add" {
		t.Fatalf("exit %d, %q, sent %v", code, errOut, f.sent)
	}
}

func setupAsk(t *testing.T, report string, options ...string) protocol.Ask {
	t.Helper()
	return protocol.Ask{ID: "q1", Kind: protocol.KindSetup, Text: "Use it here?", Options: options, Report: json.RawMessage(report)}
}

const listReport = `{"kind":"list","source":"file","items":[{"kind":"account","label":"pat@example.org"},
	{"kind":"calendar","label":"Holidays"},{"kind":"account","label":"bo@example.org"}],"leftOff":["bo@example.org"],
	"title":{"en":"Import","sv":"Läs in"},"text":{"en":"What you already have stays.","sv":"Det du redan har förblir."},
	"use":{"en":"Import","sv":"Läs in"},"keep":{"en":"","sv":""}}`

const differenceReport = `{"kind":"servers","source":"device","part":"accounts","id":"servers:pat","account":"pat@example.org",
	"here":"imap.here.example.org","there":"imap.there.example.org‮",
	"title":{"en":"Different on this device","sv":"Annorlunda på den här enheten"},
	"text":{"en":"The server details differ. Use them here?","sv":"Serveruppgifterna skiljer sig."},
	"use":{"en":"Use them","sv":"Använd"},"keep":{"en":"Keep this one","sv":"Behåll den här enhetens"}}`

// The terminal answers the setup questions one at a time from its input: the list with a switch
// per account (an account left off before stays off unless switched on), then each difference.
func TestTheTerminalAnswersSetupQuestionsFromItsInput(t *testing.T) {
	var shown bytes.Buffer
	ask := terminalAsk(strings.NewReader("y\n\ny\nk\nu\nc\n"), &shown)
	ctx := context.Background()

	list, err := ask(ctx, setupAsk(t, listReport, protocol.AnswerUse, protocol.AnswerCancel))
	if err != nil || list.Text != protocol.AnswerUse || len(list.LeaveOff) != 1 || list.LeaveOff[0] != "bo@example.org" {
		t.Fatalf("list %+v %v", list, err)
	}
	options := []string{protocol.AnswerUse, protocol.AnswerKeep, protocol.AnswerCancel}
	for _, want := range []string{protocol.AnswerKeep, protocol.AnswerUse, protocol.AnswerCancel} {
		a, err := ask(ctx, setupAsk(t, differenceReport, options...))
		if err != nil || a.Text != want {
			t.Fatalf("got %+v %v, want %s", a, err, want)
		}
	}
	if strings.ContainsRune(shown.String(), '‮') {
		t.Error("a direction override from the setup reached the terminal")
	}
	// No more input stops the move.
	if a, err := ask(ctx, setupAsk(t, differenceReport, options...)); err == nil && a.Text != protocol.AnswerCancel {
		t.Errorf("at the end of the input: %+v", a)
	}
}

const sendReport = `{"kind":"send","source":"device","device":"New Mac","items":[{"kind":"account","label":"pat@example.org"}],
	"title":{"en":"Send","sv":"Skicka"},"text":{"en":"Send your accounts and keys to New Mac?","sv":"Skicka?"},
	"use":{"en":"Send","sv":"Skicka"},"keep":{"en":"","sv":""}}`

// The sending side's question is a yes or a no on the terminal: yes sends, no stops.
func TestTheTerminalAnswersTheSendQuestion(t *testing.T) {
	var shown bytes.Buffer
	ask := terminalAsk(strings.NewReader("y\nn\n"), &shown)
	ctx := context.Background()
	for _, want := range []string{protocol.AnswerUse, protocol.AnswerCancel} {
		a, err := ask(ctx, setupAsk(t, sendReport, protocol.AnswerUse, protocol.AnswerCancel))
		if err != nil || a.Text != want {
			t.Fatalf("got %+v %v, want %s", a, err, want)
		}
	}
	if !strings.Contains(shown.String(), "pat@example.org") {
		t.Errorf("what would be sent was not shown: %q", shown.String())
	}
}

// setupDaemon is a fake daemon's setup commands: setup.export makes file, read back through
// transfer.download; transfer.upload holds what comes until setup.import takes it.
type setupDaemon struct {
	file     []byte
	uploaded []byte
}

func (d *setupDaemon) fake() *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "setup.export", CLIPath: "setup export", Title: "Make a setup file", Group: "Setup",
			Class: protocol.ClassAccounts, Available: true, NotForAgents: true,
			Params: []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Secret: true}}},
		protocol.Command{Name: "setup.import", CLIPath: "setup import", Title: "Import", Group: "Setup",
			Class: protocol.ClassAccounts, Available: true,
			Params: []protocol.Param{{Name: "data", Kind: protocol.KindData}, {Name: "upload", Kind: protocol.KindString, Secret: true},
				{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true}}},
		protocol.Command{Name: "transfer.download", Title: "Download", Group: "Setup", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true},
		protocol.Command{Name: "transfer.upload", Title: "Upload", Group: "Setup", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		var payload any
		switch req.Command {
		case "setup.export":
			payload = map[string]any{"download": "dl-token", "size": len(d.file),
				"passphrase": "abacus abdomen abdominal abide abiding ability", "items": []any{}}
		case "transfer.download":
			offset, _ := strconv.Atoi(req.Params["offset"])
			end := min(offset+protocol.TransferChunk, len(d.file))
			payload = map[string]any{"data": base64.StdEncoding.EncodeToString(d.file[offset:end]), "offset": offset, "size": len(d.file)}
		case "transfer.upload":
			piece, _ := base64.StdEncoding.DecodeString(req.Params["data"])
			d.uploaded = append(d.uploaded, piece...)
			payload = map[string]any{"upload": "up-token", "received": len(d.uploaded)}
		default:
			payload = map[string]any{"added": []any{}}
		}
		b, _ := json.Marshal(payload)
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1",
			Answer: "Made a setup file. Its passphrase, shown only now: abacus abdomen abdominal abide abiding ability", Payload: b}
	}
	return f
}

// setup import <file> reads the file itself and sends it in pieces, never its path, then imports
// the upload with the passphrase read from its input.
func TestSetupImportReadsTheFileAndThePassphrase(t *testing.T) {
	path := t.TempDir() + "/setup.owsetup"
	file := bytes.Repeat([]byte("sealed setup "), protocol.TransferChunk/6)
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	d := &setupDaemon{}
	f := d.fake()
	code, errOut := runWithInput(t, f, "abacus abdomen abdominal abide abiding ability\n", "setup", "import", path)
	if code != 0 || len(f.sent) < 3 {
		t.Fatalf("exit %d, %q, sent %d", code, errOut, len(f.sent))
	}
	last := f.sent[len(f.sent)-1]
	if last.Command != "setup.import" || last.Params["upload"] != "up-token" || last.Params["data"] != "" ||
		last.Params["passphrase"] != "abacus abdomen abdominal abide abiding ability" {
		t.Errorf("sent %+v", last)
	}
	if !bytes.Equal(d.uploaded, file) {
		t.Errorf("uploaded %d octets of %d", len(d.uploaded), len(file))
	}
	for _, req := range f.sent {
		if len(req.Params["data"]) >= 1<<20 {
			t.Errorf("%s carried %d octets in one message", req.Command, len(req.Params["data"]))
		}
	}
	if code, _ := runWithInput(t, d.fake(), "x\n", "setup", "import", path+".missing"); code != exitUsage {
		t.Errorf("a missing file: exit %d", code)
	}
}

// A file larger than a setup can be is refused before anything is sent.
func TestSetupImportRefusesAFileOverTheLargest(t *testing.T) {
	path := t.TempDir() + "/huge.owsetup"
	if err := os.WriteFile(path, make([]byte, protocol.SetupMaxFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	f := (&setupDaemon{}).fake()
	if code, _ := runWithInput(t, f, "x\n", "setup", "import", path); code != exitUsage || len(f.sent) != 0 {
		t.Errorf("exit %d, sent %d", code, len(f.sent))
	}
}

func newFakeWith(cat protocol.Catalog) *fakeConn {
	f := newFake()
	f.catalog = cat
	return f
}

// withExport is a daemon whose setup export makes file, read back in pieces.
func withExport(file []byte) *fakeConn { return (&setupDaemon{file: file}).fake() }

func runCapturing(f *fakeConn, input string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	env := env{dial: func(context.Context, dialMode) (Conn, error) { return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(input), &out, &errOut)
	return code, out.String(), errOut.String()
}

// setup export --out writes the file, readable by the owner alone, and never over one that is
// there unless --force says so; the terminal shows the passphrase made, once, and never the
// file's bytes.
func TestSetupExportWritesTheFile(t *testing.T) {
	file := bytes.Repeat([]byte("sealed setup bytes "), protocol.TransferChunk/8)
	path := filepath.Join(t.TempDir(), "mac.outwright-setup")
	f := withExport(file)
	code, out, errOut := runCapturing(f, "\n", "setup", "export", "--out", path)
	if code != exitDone {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, file) {
		t.Fatalf("the file holds %q: %v", got, err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode: %v %v", info.Mode(), err)
	}
	shown := out + errOut
	if strings.Count(shown, "abacus abdomen abdominal abide abiding ability") != 1 {
		t.Errorf("the passphrase is not shown once: %q", shown)
	}
	if strings.Contains(shown, base64.StdEncoding.EncodeToString(file)) {
		t.Error("the file's bytes reached the terminal")
	}
	if p := f.sent[0].Params; p["out"] != "" || p["force"] != "" {
		t.Errorf("the CLI's own options reached the daemon: %v", p)
	}
	if n := len(f.sent); n < 3 || f.sent[n-1].Command != "transfer.download" {
		t.Errorf("the file was not read in pieces: %d sent", n)
	}

	again := withExport([]byte("another"))
	if code, _, _ := runCapturing(again, "\n", "setup", "export", "--out", path); code != exitUsage || len(again.sent) != 0 {
		t.Fatalf("over a file that is there: exit %d, sent %d", code, len(again.sent))
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, file) {
		t.Fatal("the file was overwritten")
	}
	if code, _, errOut := runCapturing(again, "\n", "setup", "export", "--out", path, "--force"); code != exitDone {
		t.Fatalf("--force: exit %d: %s", code, errOut)
	}
	if got, _ := os.ReadFile(path); string(got) != "another" {
		t.Errorf("--force left %q", got)
	}
}

// fakeSettings answers settings.get with two fields and settings.set with the value it was given,
// refusing a gate rule as the owner would.
func fakeSettings(f *fakeConn) *fakeConn {
	f.settings = func(req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
		switch {
		case req.Operation == protocol.SettingsGet:
			return protocol.SettingsResponse{Snapshot: json.RawMessage(`{"fields":[
				{"key":"focused","title":"Focused Inbox","group":"Mail","control":"toggle","value":true},
				{"key":"sync_window_days","title":"Mail kept in step","group":"Mail","control":"select","value":"90",
				 "choices":[{"value":"30","title":"30 days"},{"value":"90","title":"90 days"}]},
				{"key":"do_not_disturb","title":"Do Not Disturb until","group":"Mail","control":"text","value":""},
				{"key":"default_signature","title":"Default signature","group":"Mail","control":"text","value":""},
				{"key":"signature.a1","title":"Signature","group":"Accounts","account":"a1","control":"text","value":"Hi"},
				{"key":"gate.a1.send","title":"Send","group":"Agents","account":"a1","control":"select","value":"ask",
				 "choices":[{"value":"ask","title":"Ask"},{"value":"always","title":"Always"}]}]}`)}, nil
		case strings.HasPrefix(req.Key, "gate."):
			return protocol.SettingsResponse{}, &client.ControlError{Code: protocol.CodeDeclined, Msg: "the owner said no"}
		}
		return protocol.SettingsResponse{Value: req.Value}, nil
	}
	return f
}

// settings get lists the general settings with their values in words, or answers one setting's
// value; settings set sends the setting and its value: on and off as true and false, a choice by
// its value or its words, text as a string. An account's setting is not among them.
func TestSettingsGetAndSet(t *testing.T) {
	f := fakeSettings(newFake())
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"accounts":[{"id":"a1","address":"me@example.org"}]}`)}
	}
	code, out, _ := runCLI(t, f, "settings", "get")
	if code != 0 || !lineWith(out, "focused", "on") || !lineWith(out, "sync_window_days", "90 days") || strings.Contains(out, "gate") ||
		strings.Contains(out, "Signature") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	code, out, _ = runCLI(t, f, "settings", "get", "focused")
	if code != 0 || strings.TrimSpace(out) != "on" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if _, out, _ = runCLI(t, f, "--json", "settings", "get", "focused"); strings.TrimSpace(out) != "true" {
		t.Errorf("--json: %q", out)
	}
	if code, _, _ := runCLI(t, f, "settings", "get", "nope"); code != exitFailed {
		t.Errorf("an unknown key: exit %d", code)
	}
	for _, word := range []string{"false", "off", "no"} {
		code, _, _ = runCLI(t, f, "settings", "set", "focused", word)
		last := f.settingsSent[len(f.settingsSent)-1]
		if code != 0 || last.Operation != protocol.SettingsSet || last.Key != "focused" || string(last.Value) != "false" {
			t.Fatalf("%s: exit %d, sent %+v", word, code, last)
		}
	}
	for _, word := range []string{"30", "30 days", "30 Days"} {
		runCLI(t, f, "settings", "set", "sync_window_days", word)
		if last := f.settingsSent[len(f.settingsSent)-1]; string(last.Value) != `"30"` {
			t.Errorf("%q went as %s", word, last.Value)
		}
	}
	sent := len(f.settingsSent)
	if code, _, errOut := runCLI(t, f, "settings", "set", "sync_window_days", "11"); code != exitUsage || len(f.settingsSent) != sent+1 ||
		!strings.Contains(errOut, "90 days") {
		t.Errorf("a value outside the choices: exit %d, %q", code, errOut)
	}
	runCLI(t, f, "settings", "set", "do_not_disturb", "2026-12-04 17:00")
	if last := f.settingsSent[len(f.settingsSent)-1]; !strings.Contains(string(last.Value), "2026-12-04T17:00:00") {
		t.Errorf("a day and time went as %s", last.Value)
	}
	if code, _, errOut := runCLI(t, f, "settings", "set", "gate.me@example.org.send", "always"); code != exitUsage ||
		!strings.Contains(errOut, "accounts set") {
		t.Errorf("an account's setting: exit %d, %q", code, errOut)
	}
	for _, args := range [][]string{{"settings"}, {"settings", "set", "focused"}, {"settings", "get", "a", "b"}, {"settings", "nope"}} {
		if code, _, _ := runCLI(t, f, args...); code != exitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// An account's settings are the account's: accounts get shows them, accounts set changes one by
// its name without the account, a gate rule the owner declines too.
func TestAnAccountsSettingIsSetWithTheAccount(t *testing.T) {
	f := fakeSettings(composed(t))
	code, _, errOut := runCLI(t, f, "accounts", "set", "work", "signature", "Best, J")
	if last := f.settingsSent[len(f.settingsSent)-1]; code != exitDone || last.Key != "signature.a1" || string(last.Value) != `"Best, J"` {
		t.Errorf("exit %d, %s, sent %+v", code, errOut, last)
	}
	if code, _, _ := runCLI(t, f, "accounts", "set", "work", "gate.send", "always"); code != exitDeclined ||
		f.settingsSent[len(f.settingsSent)-1].Key != "gate.a1.send" {
		t.Errorf("a gate rule: exit %d, sent %+v", code, f.settingsSent[len(f.settingsSent)-1])
	}
	_, out, _ := runCLI(t, f, "accounts", "get", "work")
	if !lineWith(out, "Signature", "Hi", "signature") || !lineWith(out, "gate.send", "Ask") {
		t.Errorf("accounts get:\n%s", out)
	}
	f = fakeSettings(composed(t))
	runCLI(t, f, "accounts", "set", "work", "name", "Ann")
	if len(f.settingsSent) != 0 || last(t, f).Command != "accounts.set" {
		t.Errorf("an account's own setting went to the settings: %v", f.settingsSent)
	}
}

// A setting whose value is an account (the default account) shows the account by its address, its
// choices too, and takes it by its address.
func TestASettingOfAnAccountIsByItsAddress(t *testing.T) {
	f := newFake()
	f.settings = func(req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
		if req.Operation == protocol.SettingsGet {
			return protocol.SettingsResponse{Snapshot: json.RawMessage(`{"fields":[{"key":"default_account","title":"Default account",
				"group":"Mail","control":"select","value":"acct-7f3e","choices":[{"value":""},{"value":"acct-7f3e"}]}]}`)}, nil
		}
		return protocol.SettingsResponse{Value: req.Value}, nil
	}
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"accounts":[{"id":"acct-7f3e","address":"me@example.org"}]}`)}
	}
	code, out, _ := runCLI(t, f, "settings", "get")
	if code != 0 || !lineWith(out, "Default account", "me@example.org") || strings.Contains(out, "acct-7f3e") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if _, out, _ = runCLI(t, f, "settings", "get", "default_account"); strings.TrimSpace(out) != "me@example.org" {
		t.Errorf("one setting: %q", out)
	}
	code, out, _ = runCLI(t, f, "settings", "set", "default_account", "me@example.org")
	if last := f.settingsSent[len(f.settingsSent)-1]; code != 0 || string(last.Value) != `"acct-7f3e"` || strings.Contains(out, "acct-7f3e") {
		t.Errorf("set: exit %d, sent %s, said %q", code, last.Value, out)
	}
}

// An address given to a setting that does not choose an account (a signature) is the text it is.
func TestAnAddressForASettingOfTextIsText(t *testing.T) {
	f := fakeSettings(newFake())
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"accounts":[{"id":"a1","address":"me@example.org"}]}`)}
	}
	runCLI(t, f, "settings", "set", "default_signature", "me@example.org")
	if last := f.settingsSent[len(f.settingsSent)-1]; string(last.Value) != `"me@example.org"` {
		t.Errorf("sent %s", last.Value)
	}
}
