// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// heldByThisProcess is whether this process has the file at path open, by device and inode.
func heldByThisProcess(t *testing.T, path string) bool {
	t.Helper()
	var want syscall.Stat_t
	if err := syscall.Stat(path, &want); err != nil {
		return false
	}
	for fd := range 4096 {
		var got syscall.Stat_t
		if syscall.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			return true
		}
	}
	return false
}

// sending is a send-class command for an account, which the gate asks the owner about by
// default; it does nothing more.
var sending = commands.Spec{
	Command: protocol.Command{Name: "test.send", Title: "Send", Group: "Test", Class: protocol.ClassSend,
		Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
	Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
		return commands.Result{Answer: "Sent."}, nil
	},
}

// stall is a command that runs until its context ends, and closes ended then: a read (no job)
// or a change (a job).
func stall(name string, read bool, started, ended chan struct{}) commands.Spec {
	class := protocol.ClassChange
	if read {
		class = protocol.ClassRead
	}
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Stall", Group: "Test", Class: class, Read: read},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			close(started)
			<-ctx.Done()
			close(ended)
			return commands.Result{}, ctx.Err()
		},
	}
}

type rig struct {
	home    string
	engine  *compose.Engine
	client  *client.Client
	imap    *imapserver.Server
	smtp    *smtpserver.Server
	alert   *fake.Alert
	account model.Account
}

// startEngine starts an engine on the fake servers, one account kept, served on its socket.
func startEngine(t *testing.T, alert *fake.Alert, extra ...commands.Spec) *rig {
	t.Helper()
	return startEngineWith(t, alert, nil, extra...)
}

// startEngineWith is startEngine with shape changing the composition's options.
func startEngineWith(t *testing.T, alert *fake.Alert, shape func(*compose.Options), extra ...commands.Spec) *rig {
	t.Helper()
	return startRig(t, alert, shape, compose.Start, extra...)
}

// startRig is startEngineWith opening the engine with open (compose.Start or compose.OpenOnce).
func startRig(t *testing.T, alert *fake.Alert, shape func(*compose.Options),
	open func(context.Context, compose.Options, string) (*compose.Engine, error), extra ...commands.Spec) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &rig{home: dir + "/home", imap: imapserver.Start(t, imapserver.Options{}), alert: alert}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	r.smtp = smtp
	if err := os.MkdirAll(r.home, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(r.home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), "jk@example.org",
		model.Endpoint{Host: r.imap.Host(), Port: r.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	a.User = imapserver.User
	r.account = a
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	secrets := &fake.Secrets{}
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	services := fake.Services()
	services.Alert, services.Secrets = alert, secrets
	ctx, cancel := context.WithCancel(context.Background())
	o := compose.Options{Plan: "open", Platform: services}
	if len(extra) > 0 {
		o.Extra = func(reg *commands.Registry, _ compose.Pieces) {
			for _, s := range extra {
				reg.Add(s)
			}
		}
	}
	if shape != nil {
		shape(&o)
	}
	r.engine, err = open(ctx, o, r.home)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { _ = r.engine.Listen(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		<-stopped
		r.engine.Close()
	})
	wait.Until(t, "the engine to answer", func() bool {
		c, err := client.Dial(context.Background(), r.home, client.NoStart())
		if err != nil {
			return false
		}
		r.client = c
		t.Cleanup(func() { _ = c.Close() })
		return true
	})
	return r
}

func (r *rig) suspend(t *testing.T) {
	t.Helper()
	if err := r.engine.Suspend(wait.Context(t)); err != nil {
		t.Fatal(err)
	}
}

// filesHeld is the engine's files this process still holds: the store and the home's lock.
func (r *rig) filesHeld(t *testing.T) []string {
	t.Helper()
	var held []string
	for _, name := range []string{"outwright.db", "outwright.db-wal", "outwright.db-shm", "daemon.lock"} {
		if heldByThisProcess(t, filepath.Join(r.home, name)) {
			held = append(held, name)
		}
	}
	return held
}

func TestASuspendedEngineHoldsNoFile(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	if len(r.filesHeld(t)) == 0 {
		t.Fatal("the running engine holds no file: the test can't see what it looks for")
	}
	r.suspend(t)
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("suspended, still held: %v", held)
	}
	lock, err := transport.LockHome(r.home)
	if err != nil {
		t.Fatalf("suspended, the home's lock is still taken: %v", err)
	}
	lock.Release()
}

// A suspension ends by its deadline, whatever still runs: iOS ends the app's background task then,
// and an app suspended with the store open is killed (0xdead10cc, #247). The work is cancelled
// before the deadline, and what outlives its cancel costs no wait past it.
func TestSuspendEndsByItsDeadline(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	stubborn := commands.Spec{
		Command: protocol.Command{Name: "test.stubborn", Title: "Stubborn", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			close(started)
			<-release
			return commands.Result{Answer: "done"}, nil
		},
	}
	r := startEngine(t, &fake.Alert{Allow: true}, stubborn)
	t.Cleanup(func() { close(release) })
	go func() {
		_, _ = r.client.Run(context.Background(), protocol.CommandRequest{Command: "test.stubborn"}, nil)
	}()
	wait.Recv(t, "the stubborn command to start", started)
	// Its deadline reached already: what outlives its cancel costs no wait past the least a
	// suspension keeps (how the deadline is split is TestSuspendTimesSplitTheDeadline's).
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	var err error
	wait.Returns(t, "the suspension, past its deadline", func() { err = r.engine.Suspend(ctx) })
	if !errors.Is(err, compose.ErrStillBusy) {
		t.Fatalf("suspend: %v, want ErrStillBusy", err)
	}
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("suspended, still held: %v", held)
	}
}

// With no grace at all (iOS gave no background task, or what came before the suspension spent it),
// work that ends at its cancel still gets a moment to: the suspension lets every file go and says
// nothing is busy.
func TestNoGraceStillLetsCancelledWorkEnd(t *testing.T) {
	started, ended := make(chan struct{}), make(chan struct{})
	r := startEngine(t, &fake.Alert{Allow: true}, stall("test.stall", true, started, ended))
	go func() {
		_, _ = r.client.Run(context.Background(), protocol.CommandRequest{Command: "test.stall"}, nil)
	}()
	wait.Recv(t, "the stalling command to start", started)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	if err := r.engine.Suspend(ctx); err != nil {
		t.Fatalf("suspend with no grace: %v", err)
	}
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("suspended, still held: %v", held)
	}
}

func TestACommandDuringSuspendWaitsForResume(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	r.suspend(t)
	answered := make(chan protocol.Event, 1)
	go func() {
		ev, _ := r.client.Run(context.Background(), protocol.CommandRequest{Command: "mail.folders"}, nil)
		answered <- ev
	}()
	wait.Until(t, "the command to wait for the resume", func() bool { return r.engine.WaitingRelease() == 1 })
	select {
	case ev := <-answered:
		t.Fatalf("answered while suspended: %+v", ev)
	default:
	}
	if err := r.engine.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev := wait.Recv(t, "the answer after resume", answered); ev.Type != protocol.TypeResult {
		t.Fatalf("after resume: %+v", ev)
	}
}

func TestAJobWaitingOnTheOwnerSurvivesSuspend(t *testing.T) {
	r := startEngine(t, &fake.Alert{Block: true}, sending)
	go func() {
		_, _ = r.client.Run(context.Background(), protocol.CommandRequest{Command: "test.send",
			Params: map[string]string{"account": string(r.account.ID)}}, nil)
	}()
	waiting := func() bool {
		jobs, err := r.client.Jobs(context.Background())
		return err == nil && len(jobs) == 1 && jobs[0].State == protocol.JobWaiting
	}
	wait.Until(t, "the job to wait on the owner", waiting)
	r.suspend(t)
	if err := r.engine.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !waiting() {
		jobs, _ := r.client.Jobs(context.Background())
		t.Fatalf("after suspend and resume: %+v", jobs)
	}
}

// What runs when the engine is suspended (a read, which is no job, and a job) is waited for until
// the deadline and cancelled then, before any file closes under it.
func TestWhatRunsEndsAtTheDeadline(t *testing.T) {
	for _, read := range []bool{true, false} {
		started, ended := make(chan struct{}), make(chan struct{})
		r := startEngine(t, &fake.Alert{Allow: true}, stall("test.stall", read, started, ended))
		go func() { _, _ = r.client.Run(context.Background(), protocol.CommandRequest{Command: "test.stall"}, nil) }()
		wait.Recv(t, "the stalling command to start", started)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now())
		wait.Returns(t, "the suspension, past its deadline", func() { _ = r.engine.Suspend(ctx) })
		cancel()
		select {
		case <-ended:
		default:
			t.Fatalf("read %v: still running when suspended", read)
		}
		if held := r.filesHeld(t); len(held) > 0 {
			t.Fatalf("read %v: suspended, still held: %v", read, held)
		}
	}
}

func TestRefreshOnceWhileSuspended(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	r.suspend(t)
	r.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Hi\r\nMessage-ID: <hi@example.org>\r\n"+
		"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n"), "INBOX")
	got, err := r.engine.RefreshOnce(context.Background(), time.Now().Add(2*wait.Limit))
	if err != nil {
		t.Fatal(err)
	}
	var total int
	for _, a := range got.Accounts {
		total += a.NewMail
	}
	if total != 1 {
		t.Fatalf("refresh %+v", got)
	}
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("after the refresh, still held: %v", held)
	}
}

func TestRefreshOnceWhileRunningIsRefused(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	if _, err := r.engine.RefreshOnce(context.Background(), time.Now().Add(2*wait.Limit)); !errors.Is(err, mail.ErrRunning) {
		t.Fatalf("err %v, want mail.ErrRunning", err)
	}
}

// A resume that fails part-way (a store that won't open) leaves no file held: the engine is as
// suspended as before, so the next try starts clean.
func TestAResumeThatFailsHoldsNoFile(t *testing.T) {
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Protections = func(string, platform.Secrets) ([]mail.Protection, compose.Stores, error) {
			return nil, compose.Stores{Close: func() {}, Suspend: func(context.Context) error { return nil },
				Resume: func() error { return errors.New("the closed store won't open") }}, nil
		}
	})
	r.suspend(t)
	if err := r.engine.Resume(context.Background()); err == nil {
		t.Fatal("the resume did not fail")
	}
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("after a failed resume, still held: %v", held)
	}
	lock, err := transport.LockHome(r.home)
	if err != nil {
		t.Fatalf("after a failed resume, the home's lock is taken: %v", err)
	}
	lock.Release()
}

// A command sent while the engine resumes is answered without waiting for the queues' replay.
func TestResumeServesBeforeTheReplayEnds(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	// A change queued for a server that no longer answers: the replay waits on it.
	r.imap.StopAnswering()
	if ev, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "mail.folder_create",
		Params: map[string]string{"account": string(r.account.ID), "name": "Queued"}}, nil); err != nil || ev.Type != protocol.TypeResult {
		t.Fatalf("queueing a change: %+v %v", ev, err)
	}
	r.suspend(t)
	resumed := make(chan error, 1)
	go func() { resumed <- r.engine.Resume(context.Background()) }()
	// The replay waits on the server for good: a command that waited for it would never answer.
	ev, err := r.client.Run(wait.Context(t), protocol.CommandRequest{Command: "mail.folders"}, nil)
	if err != nil || ev.Type != protocol.TypeResult {
		t.Fatalf("a command while resuming: %+v %v", ev, err)
	}
	// Answered: the server goes, so the resume waiting on it ends now rather than at its deadline.
	r.imap.Stop()
	wait.Recv(t, "the resume", resumed)
}

// The engine's work reaches the diagnostics report: an export, asked for as the first sync's work
// ends, sums it for the account, named by its number (#236).
func TestTheEnginesWorkReachesTheReport(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	var text string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the last report:\n%s", text)
		}
	})
	wait.Until(t, "the work in the report", func() bool {
		end, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "diagnostics.export"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Archive []byte `json:"archive"`
		}
		if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &answer) != nil {
			t.Fatalf("export: %+v", end)
		}
		text = string(answer.Archive)
		work, journal := strings.Index(text, "Work:"), strings.Index(text, "Journal:")
		return work >= 0 && journal > work && strings.Contains(text[work:journal], " account 1 sync")
	})
}

// syncRuns is how many sync runs the store's work sums hold for the account.
func syncRuns(t *testing.T, home string, account model.AccountID) int {
	t.Helper()
	st, err := store.Open(filepath.Join(home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	sums, err := diagnostics.New(diagnostics.Config{Store: st}).Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	for _, s := range sums {
		if s.Account == account && strings.HasPrefix(s.Kind, "sync") {
			runs += s.Runs
		}
	}
	return runs
}

// A background refresh on a suspended engine writes the work it summed before its files close: a
// suspended app may never run again (#236).
func TestABackgroundRefreshWritesItsWork(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	r.suspend(t)
	before := syncRuns(t, r.home, r.account.ID)
	if _, err := r.engine.RefreshOnce(context.Background(), time.Now().Add(2*wait.Limit)); err != nil {
		t.Fatal(err)
	}
	if after := syncRuns(t, r.home, r.account.ID); after <= before {
		t.Fatalf("sync runs %d after the refresh, %d before", after, before)
	}
}
