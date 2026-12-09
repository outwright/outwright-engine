// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/services/setup"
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
}

func (a *asks) answer(_ context.Context, q protocol.Ask) (protocol.Answer, error) {
	var report struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(q.Report, &report)
	a.mu.Lock()
	a.kinds = append(a.kinds, report.Kind)
	a.mu.Unlock()
	if report.Kind == "list" || report.Kind == "send" {
		return protocol.Answer{Text: protocol.AnswerUse}, nil
	}
	return protocol.Answer{Text: protocol.AnswerKeep}, nil
}

// newSetupDaemon serves a daemon on nb, with the account on the fake IMAP server when one is given
// and none otherwise.
func newSetupDaemon(t *testing.T, nb *fake.Neighbours, imap *imapserver.Server, extra ...setup.Part) *setupDaemon {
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
	d := &setupDaemon{home: dir + "/home", log: &lockedBuffer{}, asked: &asks{}}
	cfg := transport.Config{Home: d.home, Version: Version, Plan: "open",
		Registry: Registry(d.home, "open", env.Accounts, env.Coordinator, env.DAV, nil, nil, Setups(env.Accounts, env.Coordinator, nb, "Mac", extra...)),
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

// A move between two daemons: the one that brings the setup here shows a code to its owner alone,
// the other is given it and sends, and the account arrives after the owner's answer.
func TestASetupMovesBetweenTwoDaemons(t *testing.T) {
	nb := &fake.Neighbours{}
	from := newSetupDaemon(t, nb, imapserver.Start(t, imapserver.Options{}))
	to := newSetupDaemon(t, nb, nil)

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
	sent := from.run(t, "setup.send", map[string]string{"code": code}, nil)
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
	if to.asked.kinds[0] != "list" || len(from.asked.kinds) != 1 || from.asked.kinds[0] != "send" {
		t.Errorf("asked here %v, there %v", to.asked.kinds, from.asked.kinds)
	}
	for _, d := range []*setupDaemon{from, to} {
		if strings.Contains(string(d.log.Bytes()), code) {
			t.Error("the code is in the log")
		}
	}
}

// A passphrase, given or made, is in no broadcast, log line, error or replay of the job; the one
// made reaches the client that asked for the file.
func TestASetupPassphraseIsInNoBroadcastLogOrError(t *testing.T) {
	nb := &fake.Neighbours{}
	from := newSetupDaemon(t, nb, imapserver.Start(t, imapserver.Options{}))
	to := newSetupDaemon(t, nb, nil)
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

	made := from.run(t, "setup.export", nil, nil)
	var file struct {
		Download   string `json:"download"`
		Size       int    `json:"size"`
		Passphrase string `json:"passphrase"`
		Data       string
	}
	if err := json.Unmarshal(made.Payload, &file); err != nil || file.Download == "" || file.Passphrase == "" {
		t.Fatalf("%+v %v", made, err)
	}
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

// A direct move tells each owner its steps as they happen: the device looked for by the name in
// the code, connected, and on the sending side the setup gone. A code given the other way is
// refused, saying so.
func TestADirectMoveTellsTheOwnerItsSteps(t *testing.T) {
	nb := &fake.Neighbours{}
	from := newSetupDaemon(t, nb, imapserver.Start(t, imapserver.Options{}))
	to := newSetupDaemon(t, nb, nil)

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
	sent := from.run(t, "setup.send", map[string]string{"code": code}, func(e protocol.Event) { sending = append(sending, e) })
	if end := <-received; sent.Type != protocol.TypeResult || end.Type != protocol.TypeResult {
		t.Fatalf("sent %+v, received %+v", sent, end)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := stepsOf(shown); !slices.Equal(got, []string{"connected:"}) {
		t.Errorf("the receiving owner was shown %q", got)
	}
	if got := stepsOf(sending); len(got) != 3 || !strings.HasPrefix(got[0], "finding:") || got[1] != "connected:" || got[2] != "sent:" {
		t.Errorf("the sending owner was shown %q", got)
	}
}
