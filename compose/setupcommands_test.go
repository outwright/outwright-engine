// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/commands"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// setupDaemon is the open daemon with its setup commands, on a network shared with other daemons
// of the test, the owner answering every confirm in the system alert and every setup question in
// the terminal that started the command.
type setupDaemon struct {
	home   string
	client *client.Client
	log    *lockedBuffer
	asked  *asks
}

// asks is the setup questions the owner answered in the terminal: the list brought here whole, a
// send said yes to, every difference kept as this device has it.
type asks struct {
	mu    sync.Mutex
	kinds []string
	// codes is the confirmation codes the sending daemon showed, typed here when asked.
	codes chan string
}

func (a *asks) answer(_ context.Context, q protocol.Ask) (protocol.Answer, error) {
	var report struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(q.Report, &report)
	a.mu.Lock()
	a.kinds = append(a.kinds, report.Kind)
	a.mu.Unlock()
	if report.Kind == "code" {
		return protocol.Answer{Text: <-a.codes}, nil
	}
	if report.Kind == "list" || report.Kind == "send" {
		return protocol.Answer{Text: protocol.AnswerUse}, nil
	}
	return protocol.Answer{Text: protocol.AnswerKeep}, nil
}

// newSetupDaemon serves a daemon on nb, with the account on the fake IMAP server when one is given
// and none otherwise.
func newSetupDaemon(t *testing.T, nb *fake.Neighbours, imap *imapserver.Server, extra ...setup.Part) *setupDaemon {
	t.Helper()
	return newSetupDaemonOf(t, Options{}, nb, imap, extra...)
}

// newSetupDaemonOf is newSetupDaemon with what a composition sets of its setup commands.
func newSetupDaemonOf(t *testing.T, o Options, nb *fake.Neighbours, imap *imapserver.Server, extra ...setup.Part) *setupDaemon {
	t.Helper()
	env := mailtest.New(t)
	env.NoDAV()
	if imap != nil {
		smtp := smtpserver.Start(t, smtpserver.Options{})
		env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
			mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))
	}
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &setupDaemon{home: dir + "/home", log: &lockedBuffer{}, asked: &asks{codes: make(chan string, 1)}}
	cfg := transport.Config{Home: d.home, Version: Version, Plan: "open",
		Registry: Registry(d.home, "open", env.Accounts, env.Coordinator, env.DAV, nil, nil, o.setups(env.Accounts, env.Coordinator, nb, "Mac", extra...)),
		Platform: platform.Services{Alert: &fake.Alert{Allow: true}},
		Log:      slog.New(slog.NewJSONHandler(d.log, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		_ = transport.Serve(ctx, cfg)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	wait.Until(t, "the daemon to answer", func() bool {
		c, err := client.Dial(context.Background(), d.home, client.NoStart(), client.WithAsk(d.asked.answer))
		if err != nil {
			return false
		}
		d.client = c
		t.Cleanup(func() { _ = c.Close() })
		return true
	})
	return d
}

func (d *setupDaemon) run(t *testing.T, command string, params map[string]string, on func(protocol.Event)) protocol.Event {
	t.Helper()
	end, err := d.client.Run(context.Background(), protocol.CommandRequest{Command: command, Params: params}, on)
	if err != nil {
		t.Fatal(err)
	}
	return end
}

// download reads a file setup.export made, piece by piece.
func (d *setupDaemon) download(t *testing.T, token string, size int) []byte {
	t.Helper()
	var file []byte
	for len(file) < size {
		end := d.run(t, "transfer.download", map[string]string{"download": token, "offset": strconv.Itoa(len(file))}, nil)
		var piece struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(end.Payload, &piece); err != nil {
			t.Fatalf("%+v: %v", end, err)
		}
		data, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil || len(data) == 0 {
			t.Fatalf("%+v: %v", end, err)
		}
		file = append(file, data...)
	}
	return file
}

func (d *setupDaemon) addresses(t *testing.T) []string {
	t.Helper()
	end := d.run(t, "accounts.list", nil, nil)
	var list struct {
		Accounts []struct {
			Address string `json:"address"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(end.Payload, &list); err != nil {
		t.Fatalf("%+v: %v", end, err)
	}
	var out []string
	for _, a := range list.Accounts {
		out = append(out, a.Address)
	}
	return out
}

// stepsOf is the steps of a move a client was shown, from its progress payloads, in order.
func stepsOf(events []protocol.Event) []string {
	var out []string
	for _, e := range events {
		var step struct {
			Step   string `json:"step"`
			Device string `json:"device"`
		}
		if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &step) == nil && step.Step != "" {
			out = append(out, step.Step+":"+step.Device)
		}
	}
	return out
}

// noisePart is a part of noise, octets of it before base64; one made empty takes what comes.
type noisePart struct {
	mu      sync.Mutex
	name    string
	content []byte
	got     []byte
}

func newNoisePart(name string) *noisePart { return &noisePart{name: name, content: []byte(`{}`)} }

// grow makes the part's content octets of noise before base64.
func (p *noisePart) grow(t *testing.T, octets int) {
	t.Helper()
	noise := make([]byte, octets)
	_, _ = rand.Read(noise)
	content, err := json.Marshal(map[string]string{"noise": base64.StdEncoding.EncodeToString(noise)})
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.content = content
	p.mu.Unlock()
}

func (p *noisePart) Name() string  { return p.name }
func (p *noisePart) Title() string { return "Noise" }
func (p *noisePart) Version() int  { return 1 }
func (p *noisePart) Export(context.Context) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.content, nil
}
func (p *noisePart) Summary([]byte) ([]setup.Item, error)                   { return nil, nil }
func (p *noisePart) Items(context.Context) []setup.Item                     { return nil }
func (p *noisePart) Differences(context.Context, []byte) []setup.Difference { return nil }
func (p *noisePart) Import(_ context.Context, content []byte, _ int, _ setup.Choices) setup.Report {
	p.mu.Lock()
	p.got = bytes.Clone(content)
	p.mu.Unlock()
	return setup.Report{}
}

// signingPart is a part that takes part in a pairing and notes, for each of its hooks, what the
// SignFunc its context carries answered.
type signingPart struct {
	*noisePart
	signed map[string]string
}

func newSigningPart() *signingPart {
	return &signingPart{noisePart: newNoisePart("signing"), signed: map[string]string{}}
}

func (p *signingPart) sign(ctx context.Context, hook string) {
	var out []byte
	if f, ok := setup.SignFuncFrom(ctx); ok {
		out, _ = f(ctx, "sign", "add", nil)
	}
	p.mu.Lock()
	p.signed[hook] = string(out)
	p.mu.Unlock()
}

func (p *signingPart) hooks() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.signed)
}

func (p *signingPart) Offer(ctx context.Context, _ []byte) (json.RawMessage, error) {
	p.sign(ctx, "offer")
	return nil, nil
}
func (p *signingPart) Hello(ctx context.Context, _ json.RawMessage, _ []byte) (json.RawMessage, error) {
	p.sign(ctx, "hello")
	return nil, nil
}
func (p *signingPart) Received(ctx context.Context, _ json.RawMessage) error {
	p.sign(ctx, "received")
	return nil
}
func (p *signingPart) Delivered(ctx context.Context, _ bool, _ *bool) { p.sign(ctx, "delivered") }
func (p *signingPart) Fixed([]byte) []string                          { return nil }
func (p *signingPart) Brought(ctx context.Context)                    { p.sign(ctx, "brought") }
func (p *signingPart) SignInHere([]byte) []string                     { return nil }

// move sends from's setup to to, which shows the code, and answers both ends.
func move(t *testing.T, from, to *setupDaemon) (sent, received protocol.Event) {
	t.Helper()
	codes := make(chan string, 1)
	got := make(chan protocol.Event, 1)
	go func() {
		got <- to.run(t, "setup.pair", nil, func(e protocol.Event) {
			var shown struct {
				Code string `json:"pairing_code"`
			}
			if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &shown) == nil && shown.Code != "" {
				codes <- shown.Code
			}
		})
	}()
	code := wait.Recv(t, "a code shown", codes)
	sent = from.run(t, "setup.send", map[string]string{"code": code}, func(e protocol.Event) {
		var step struct {
			Step string `json:"step"`
			Code string `json:"code"`
		}
		if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &step) == nil && step.Step == "confirm" {
			to.asked.codes <- step.Code
		}
	})
	return sent, <-got
}

// A setup moves between two daemons on one network: by a code shown to its owner alone, with its
// passphrase in no broadcast, log or error, telling each owner its steps, and large through the
// command line, in pieces and whole.
func TestASetupMovesBetweenDaemons(t *testing.T) {
	nb := &fake.Neighbours{}
	from := newSetupDaemon(t, nb, imapserver.Start(t, imapserver.Options{}))
	to := newSetupDaemon(t, nb, nil)

	if !t.Run("where setups move by pairing alone there is no setup file to make or read, and elsewhere there is", func(t *testing.T) {
		pairs := newSetupDaemonOf(t, Options{PairingOnly: true}, nb, nil)
		for _, c := range []struct {
			daemon *setupDaemon
			want   string
		}{{from, protocol.CodeResolveFailed}, {pairs, protocol.CodeUnknownCommand}} {
			// Asked without params, a command the daemon has refuses them; one it lacks is unknown.
			for _, command := range []string{"setup.export", "setup.import"} {
				if end := c.daemon.run(t, command, nil, nil); end.Code != c.want {
					t.Errorf("%s: %+v, want %s", command, end, c.want)
				}
			}
		}
		if end := pairs.run(t, "setup.send", map[string]string{"code": "no code"}, nil); end.Code != protocol.CodeResolveFailed {
			t.Errorf("setup.send: %+v", end)
		}
	}) {
		return
	}
	if !t.Run("a part that takes part in a pairing finds what signs for the owner in its context, on both sides", func(t *testing.T) {
		o := Options{OwnerSign: func(commands.Owner) setup.SignFunc {
			return func(context.Context, string, string, []byte) ([]byte, error) { return []byte("signed"), nil }
		}}
		sending, receiving := newSigningPart(), newSigningPart()
		from := newSetupDaemonOf(t, o, nb, nil, sending)
		to := newSetupDaemonOf(t, o, nb, nil, receiving)
		if sent, got := move(t, from, to); sent.Type != protocol.TypeResult || got.Type != protocol.TypeResult {
			t.Fatalf("sent %+v, received %+v", sent, got)
		}
		if got, want := sending.hooks(), map[string]string{"offer": "signed", "received": "signed", "delivered": "signed"}; !maps.Equal(got, want) {
			t.Errorf("the sending side's hooks %v", got)
		}
		if got, want := receiving.hooks(), map[string]string{"hello": "signed", "brought": "signed"}; !maps.Equal(got, want) {
			t.Errorf("the receiving side's hooks %v", got)
		}
	}) {
		return
	}

	if !t.Run("a setup of several pieces goes from one daemon to another through the command line, whole", func(t *testing.T) {
		// Daemons with no account, so the import asks the owner nothing.
		a, b := newNoisePart("noise-a"), newNoisePart("noise-b")
		a.grow(t, 400<<10)
		b.grow(t, 400<<10)
		gotA, gotB := newNoisePart("noise-a"), newNoisePart("noise-b")
		from := newSetupDaemon(t, nb, nil, a, b)
		to := newSetupDaemon(t, nb, nil, gotA, gotB)
		path := filepath.Join(t.TempDir(), "large.outwright-setup")
		cliRun := func(home, input string, args ...string) (int, string) {
			t.Setenv("OUTWRIGHT_HOME", home)
			var out, errOut bytes.Buffer
			code := cli.Main(args, strings.NewReader(input), &out, &errOut)
			return code, out.String() + errOut.String()
		}
		const chosen = "my sister bakes bread every sunday in Lund"
		code, shown := cliRun(from.home, chosen+"\n"+chosen+"\n", "setup", "export", "--out", path)
		if code != 0 {
			t.Fatalf("export: exit %d: %s", code, shown)
		}
		if info, err := os.Stat(path); err != nil || info.Size() < 2*protocol.TransferChunk {
			t.Fatalf("the file: %v %v", info, err)
		}
		if code, shown := cliRun(to.home, chosen+"\n", "setup", "import", path); code != 0 {
			t.Fatalf("import: exit %d: %s", code, shown)
		}
		gotA.mu.Lock()
		gotB.mu.Lock()
		defer gotA.mu.Unlock()
		defer gotB.mu.Unlock()
		if !bytes.Equal(gotA.got, a.content) || !bytes.Equal(gotB.got, b.content) {
			t.Error("the parts did not arrive whole")
		}
	}) {
		return
	}
	if !t.Run("the daemon that brings the setup here shows a code to its owner alone, the other sends, and the account arrives after the owner's answer", func(t *testing.T) {

		codes := make(chan string, 1)
		received := make(chan protocol.Event, 1)
		go func() {
			received <- to.run(t, "setup.pair", nil, func(e protocol.Event) {
				var shown struct {
					Code string `json:"pairing_code"`
				}
				if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &shown) == nil && shown.Code != "" {
					codes <- shown.Code
				}
			})
		}()
		code := wait.Recv(t, "a code shown", codes)
		var confirm string
		sent := from.run(t, "setup.send", map[string]string{"code": code}, func(e protocol.Event) {
			var step struct {
				Step string `json:"step"`
				Code string `json:"code"`
			}
			if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &step) == nil && step.Step == "confirm" {
				confirm = step.Code
				to.asked.codes <- step.Code
			}
		})
		end := <-received
		if sent.Type != protocol.TypeResult || end.Type != protocol.TypeResult {
			t.Fatalf("sent %+v, received %+v", sent, end)
		}
		var sending, receiving struct {
			Sent     bool `json:"sent"`
			Restored bool `json:"restored"`
		}
		_ = json.Unmarshal(sent.Payload, &sending)
		_ = json.Unmarshal(end.Payload, &receiving)
		if !sending.Sent || !sending.Restored || receiving.Sent {
			t.Errorf("sent %s, received %s", sent.Payload, end.Payload)
		}
		if got := to.addresses(t); len(got) != 1 || got[0] != imapserver.User {
			t.Errorf("accounts here %v", got)
		}
		if len(to.asked.kinds) < 2 || to.asked.kinds[0] != "code" || to.asked.kinds[1] != "list" || len(from.asked.kinds) != 1 || from.asked.kinds[0] != "send" {
			t.Errorf("asked here %v, there %v", to.asked.kinds, from.asked.kinds)
		}
		for _, d := range []*setupDaemon{from, to} {
			if strings.Contains(string(d.log.Bytes()), code) || confirm == "" || strings.Contains(string(d.log.Bytes()), confirm) {
				t.Error("a code is in the log, or none was shown")
			}
		}
	}) {
		return
	}

	if !t.Run("a passphrase, given or made, is in no broadcast, log line, error or replay of the job", func(t *testing.T) {
		var mu sync.Mutex
		var heard []byte
		for _, d := range []*setupDaemon{from, to} {
			watcher, err := client.Dial(context.Background(), d.home, client.NoStart(), client.WithBroadcasts())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = watcher.Close() })
			watcher.OnBroadcast(func(e protocol.Event) {
				b, _ := json.Marshal(e)
				mu.Lock()
				heard = append(heard, b...)
				mu.Unlock()
			})
		}

		const chosen = "my sister bakes bread every sunday in Lund"
		made := from.run(t, "setup.export", map[string]string{"passphrase": chosen}, nil)
		var file struct {
			Download   string `json:"download"`
			Size       int    `json:"size"`
			Passphrase string `json:"passphrase"`
			Data       string
		}
		if err := json.Unmarshal(made.Payload, &file); err != nil || file.Download == "" || file.Passphrase != "" {
			t.Fatalf("%+v %v", made, err)
		}
		file.Passphrase = chosen
		file.Data = base64.StdEncoding.EncodeToString(from.download(t, file.Download, file.Size))
		given := "abacus abdomen abdominal abide abiding ability"
		wrong := to.run(t, "setup.import", map[string]string{"data": file.Data, "passphrase": given}, nil)
		if wrong.Type != protocol.TypeError {
			t.Fatalf("the wrong passphrase: %+v", wrong)
		}
		if end := to.run(t, "setup.import", map[string]string{"data": file.Data, "passphrase": file.Passphrase}, nil); end.Type != protocol.TypeResult {
			t.Fatalf("the right one: %+v", end)
		}
		if got := to.addresses(t); len(got) != 1 {
			t.Errorf("accounts here %v", got)
		}

		other, err := client.Dial(context.Background(), from.home, client.NoStart())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = other.Close() })
		var replay []byte
		last, err := other.Attach(context.Background(), made.JobID, func(e protocol.Event) {
			b, _ := json.Marshal(e)
			replay = append(replay, b...)
		})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(last)
		replay = append(replay, b...)
		wrongText, _ := json.Marshal(wrong)

		mu.Lock()
		defer mu.Unlock()
		for _, secret := range []string{file.Passphrase, given, "abdominal", file.Download} {
			for where, text := range map[string][]byte{"broadcast": heard, "replay": replay, "error": wrongText,
				"log there": from.log.Bytes(), "log here": to.log.Bytes()} {
				if strings.Contains(string(text), secret) {
					t.Errorf("the %s carries a passphrase", where)
				}
			}
		}
	}) {
		return
	}

	t.Run("a direct move tells each owner its steps as they happen, and a code given the other way is refused saying so", func(t *testing.T) {

		codes := make(chan string, 1)
		var mu sync.Mutex
		var shown []protocol.Event
		received := make(chan protocol.Event, 1)
		go func() {
			received <- to.run(t, "setup.pair", nil, func(e protocol.Event) {
				mu.Lock()
				shown = append(shown, e)
				mu.Unlock()
				var code struct {
					Code string `json:"pairing_code"`
				}
				if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &code) == nil && code.Code != "" {
					codes <- code.Code
				}
			})
		}()
		code := wait.Recv(t, "a code shown", codes)
		wrong := from.run(t, "setup.pair", map[string]string{"code": code}, nil)
		var why struct {
			Failure string `json:"failure"`
		}
		if _ = json.Unmarshal(wrong.Payload, &why); wrong.Code != protocol.CodeResolveFailed || why.Failure != "notThisWay" {
			t.Errorf("the other way: %+v", wrong)
		}
		var sending []protocol.Event
		sent := from.run(t, "setup.send", map[string]string{"code": code}, func(e protocol.Event) {
			sending = append(sending, e)
			var step struct {
				Step string `json:"step"`
				Code string `json:"code"`
			}
			if e.Type == protocol.TypeProgress && json.Unmarshal(e.Payload, &step) == nil && step.Step == "confirm" {
				to.asked.codes <- step.Code
			}
		})
		if end := <-received; sent.Type != protocol.TypeResult || end.Type != protocol.TypeResult {
			t.Fatalf("sent %+v, received %+v", sent, end)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := stepsOf(shown); !slices.Equal(got, []string{"connected:"}) {
			t.Errorf("the receiving owner was shown %q", got)
		}
		if got := stepsOf(sending); len(got) != 4 || !strings.HasPrefix(got[0], "finding:") || got[1] != "connected:" ||
			got[2] != "confirm:" || got[3] != "sent:" {
			t.Errorf("the sending owner was shown %q", got)
		}
	})
}

// TestTheSetupsSignInApprovedElsewhere is which accounts a move signs in to by a sign-in approved on
// the other device: an account the move did not bring is none of it, an account whose sign-in came is
// not asked again.
func TestTheSetupsSignInApprovedElsewhere(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	accts := &accounts.Service{Store: db, Secrets: &fake.Secrets{}, Providers: accounts.NewRegistry(accounts.Standard{})}
	signIn := deviceSignIn(accts)
	approve := func(setup.Approval) error {
		t.Error("an approval was asked for")
		return nil
	}
	if err := signIn(context.Background(), "missing@example.org", approve); !errors.Is(err, setup.ErrNoDeviceSignIn) {
		t.Errorf("an account not brought: %v", err)
	}
	password := model.NewAccount(model.NewAccountID(), "pat@example.org",
		model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}, model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	if err := db.SaveAccount(context.Background(), password); err != nil {
		t.Fatal(err)
	}
	if err := signIn(context.Background(), "pat@example.org", approve); !errors.Is(err, setup.ErrSignInNotNeeded) {
		t.Errorf("a password account: %v", err)
	}
	// An OAuth account that came without its token, as every one moved does, is signed in to here.
	cloud := password
	cloud.ID, cloud.Email, cloud.Auth, cloud.Provider = model.NewAccountID(), "olle@example.org", model.AuthOAuth, "example-cloud"
	if err := db.SaveAccount(context.Background(), cloud); err != nil {
		t.Fatal(err)
	}
	if err := signIn(context.Background(), "olle@example.org", approve); !errors.Is(err, setup.ErrNoDeviceSignIn) {
		t.Errorf("an OAuth account without its token: %v", err)
	}
}
