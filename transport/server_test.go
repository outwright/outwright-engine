// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

func testConfig(t *testing.T, extra ...commands.Spec) Config {
	t.Helper()
	home := shortHome(t)
	reg := commands.NewRegistry()
	reg.Add(commands.About("0.1.0", "open", home))
	for _, s := range extra {
		reg.Add(s)
	}
	return Config{Home: home, Version: "0.1.0", Plan: "open", Registry: reg}
}

func newTestServer(t *testing.T, extra ...commands.Spec) *Server {
	t.Helper()
	s, err := New(testConfig(t, extra...))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestHandshakeAnswersVersionAndPlan(t *testing.T) {
	c := dial(t, newTestServer(t))
	if c.init.AgentInfo == nil || c.init.AgentInfo.Version != "0.1.0" || c.init.AgentInfo.Name != protocol.DaemonName {
		t.Fatalf("agentInfo %+v", c.init.AgentInfo)
	}
	if c.init.Meta[protocol.MetaPlan] != "open" {
		t.Fatalf("_meta %+v", c.init.Meta)
	}
}

func TestCatalogLists(t *testing.T) {
	c := dial(t, newTestServer(t))
	_, end := c.run(protocol.CommandRequest{Command: protocol.CommandCatalog})
	if end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	var cat protocol.Catalog
	if err := json.Unmarshal(end.Payload, &cat); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cat.Names, "about") || !slices.Contains(cat.Names, "commands") || !slices.IsSorted(cat.Names) {
		t.Fatalf("names %v", cat.Names)
	}
}

func TestAboutAnswers(t *testing.T) {
	c := dial(t, newTestServer(t))
	_, end := c.run(protocol.CommandRequest{Command: "about"})
	var about commands.AboutPayload
	if err := json.Unmarshal(end.Payload, &about); err != nil || about.Version != "0.1.0" || end.JobID == "" {
		t.Fatalf("got %+v (%v)", end, err)
	}
}

func TestInvalidRequestIsInvalidInput(t *testing.T) {
	c := dial(t, newTestServer(t))
	sess, _, err := c.send(wait.Context(t), `{"params":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	evs := c.sessionEvents(sess)
	if len(evs) != 1 || evs[0].Code != protocol.CodeInvalidInput {
		t.Fatalf("got %+v", evs)
	}
}

func TestUndeclaredParamIsResolveFailed(t *testing.T) {
	c := dial(t, newTestServer(t))
	_, end := c.run(protocol.CommandRequest{Command: "about", Params: map[string]string{"x": "1"}})
	if end.Code != protocol.CodeResolveFailed {
		t.Fatalf("got %+v", end)
	}
}

func TestUnknownCommandIsUnknownCommand(t *testing.T) {
	c := dial(t, newTestServer(t))
	_, end := c.run(protocol.CommandRequest{Command: "mail.teleport"})
	if end.Code != protocol.CodeUnknownCommand {
		t.Fatalf("got %+v", end)
	}
}

func TestUnknownMethodIs32601(t *testing.T) {
	c := dial(t, newTestServer(t))
	_, err := c.conn.CallExtension(wait.Context(t), "_ow/teleport", map[string]any{})
	var re *acp.RequestError
	if !errors.As(err, &re) || re.Code != -32601 {
		t.Fatalf("got %v", err)
	}
}

func TestPanicFailsOnlyTheCommand(t *testing.T) {
	boom := commands.Spec{
		Command: protocol.Command{Name: "test.boom", Title: "Boom", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			var m map[string]int
			m["x"]++ // a nil map write: a panic, as hostile input could cause
			return commands.Result{}, nil
		},
	}
	c := dial(t, newTestServer(t, boom))
	_, end := c.run(protocol.CommandRequest{Command: "test.boom"})
	if end.Code != protocol.FailedCode("test.boom") {
		t.Fatalf("got %+v", end)
	}
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("the daemon stopped answering: %+v", end)
	}
}

func TestHandlerFailureCarriesItsCode(t *testing.T) {
	signIn := commands.Spec{
		Command: protocol.Command{Name: "test.signin", Title: "S", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{}, commands.Fail(protocol.CodeSignInNeeded, "account a1")
		},
	}
	c := dial(t, newTestServer(t, signIn))
	if _, end := c.run(protocol.CommandRequest{Command: "test.signin"}); end.Code != protocol.CodeSignInNeeded {
		t.Fatalf("got %+v", end)
	}
}

// listen runs Serve on cfg until the test ends, and answers its result channel.
func listen(t *testing.T, cfg Config) <-chan error {
	t.Helper()
	_, done := serving(t, cfg)
	return done
}

// serving is listen with the server it serves, as Serve makes it.
func serving(t *testing.T, cfg Config) (*Server, <-chan error) {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- s.Listen(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-wait.Timeout():
			t.Error("Serve did not stop")
		}
	})
	return s, done
}

func waitForSocket(t *testing.T, home string) {
	t.Helper()
	wait.Until(t, "the socket", func() bool {
		nc, err := net.Dial("unix", SocketPath(home))
		if err == nil {
			_ = nc.Close()
		}
		return err == nil
	})
}

func TestSecondDaemonLeavesTheFirst(t *testing.T) {
	cfg := testConfig(t)
	listen(t, cfg)
	waitForSocket(t, cfg.Home)
	if err := wait.Recv(t, "the second daemon's return", listen(t, cfg)); !errors.Is(err, ErrRunning) {
		t.Fatalf("second daemon: %v", err)
	}
	c := dialSocket(t, cfg.Home)
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("the first daemon stopped answering: %+v", end)
	}
}

func TestStaleSocketIsRemoved(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	// A socket a crashed daemon left behind: bound, then its listener gone without unlinking.
	l, err := net.Listen("unix", SocketPath(cfg.Home))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	listen(t, cfg)
	waitForSocket(t, cfg.Home)
	c := dialSocket(t, cfg.Home)
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
}

func TestSocketIsOwnerOnly(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	listen(t, cfg)
	waitForSocket(t, cfg.Home)
	fi, err := os.Stat(SocketPath(cfg.Home))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v (%v)", fi.Mode().Perm(), err)
	}
	di, err := os.Stat(cfg.Home)
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("home mode %v (%v)", di.Mode().Perm(), err)
	}
}

func TestDefaultHomeHonoursTheEnvironment(t *testing.T) {
	t.Setenv("OUTWRIGHT_HOME", "/somewhere/else")
	if h, err := DefaultHome(); err != nil || h != "/somewhere/else" {
		t.Fatalf("got %q %v", h, err)
	}
}

func TestAHeldLockServesAndKeepsOthersOut(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := LockHome(cfg.Home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockHome(cfg.Home); !errors.Is(err, ErrRunning) {
		t.Fatalf("a second lock: %v", err)
	}
	cfg.Lock = lock
	listen(t, cfg)
	waitForSocket(t, cfg.Home)
	if _, end := dialSocket(t, cfg.Home).run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
}

// The daemon re-enters its queue before it serves anyone: a client that connects meanwhile gets
// no answer until BeforeAccept has returned, then its answer.
func TestNoConnectionIsAcceptedUntilBeforeAcceptReturns(t *testing.T) {
	cfg := testConfig(t)
	reached := make(chan struct{})
	release := make(chan struct{})
	var returned atomic.Bool
	cfg.BeforeAccept = func(ctx context.Context) error {
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
		}
		returned.Store(true)
		return nil
	}
	s, _ := serving(t, cfg)
	wait.Recv(t, "BeforeAccept to run", reached)
	nc, err := net.Dial("unix", SocketPath(cfg.Home))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	hello := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n"
	if _, err := nc.Write([]byte(hello)); err != nil {
		t.Fatal(err)
	}
	// While BeforeAccept runs, nothing on the socket is accepted, so the client is not served.
	s.mu.Lock()
	served := len(s.conns)
	s.mu.Unlock()
	if s.accepting.Load() || served != 0 {
		t.Fatalf("accepting while BeforeAccept ran (%d served)", served)
	}
	if returned.Load() {
		t.Fatal("BeforeAccept returned on its own")
	}
	close(release)
	_ = nc.SetReadDeadline(time.Now().Add(wait.Limit))
	buf := make([]byte, 4096)
	n, err := nc.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), `"id":1`) {
		t.Fatalf("no answer after BeforeAccept: %q %v", buf[:n], err)
	}
	if !s.accepting.Load() {
		t.Fatal("served, and not accepting")
	}
}

// A BeforeAccept that fails stops the daemon with its error, and nothing is served.
func TestAFailingBeforeAcceptStopsTheDaemon(t *testing.T) {
	cfg := testConfig(t)
	boom := errors.New("boom")
	cfg.BeforeAccept = func(context.Context) error { return boom }
	if err := wait.Recv(t, "Serve's return", listen(t, cfg)); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}
