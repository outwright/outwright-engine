// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// testClient is a protocol client for these tests, written from protocol.md: transport may not
// import the real one.
type testClient struct {
	t    *testing.T
	nc   net.Conn
	conn *acp.ClientSideConnection
	init acp.InitializeResponse

	mu         sync.Mutex
	events     map[acp.SessionId][]protocol.Event
	broadcasts []protocol.Event
	asks       []protocol.Ask
	answer     func(protocol.Ask) (protocol.Answer, bool)
	asked      chan protocol.Ask
	// stall, when set, holds every event until it is closed: a client that stopped reading.
	stall chan struct{}
}

func stalled(ch chan struct{}) clientOpt {
	return func(c *testClient, _ *acp.InitializeRequest) { c.stall = ch }
}

type clientOpt func(*testClient, *acp.InitializeRequest)

func withBroadcasts() clientOpt {
	return func(_ *testClient, r *acp.InitializeRequest) { r.Meta = map[string]any{protocol.MetaBroadcasts: true} }
}

func answering(f func(protocol.Ask) (protocol.Answer, bool)) clientOpt {
	return func(c *testClient, _ *acp.InitializeRequest) { c.answer = f }
}

func dialConn(t *testing.T, nc net.Conn, opts ...clientOpt) *testClient {
	t.Helper()
	c := &testClient{t: t, nc: nc, events: map[acp.SessionId][]protocol.Event{}, asked: make(chan protocol.Ask, 16)}
	req := acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}
	for _, o := range opts {
		o(c, &req)
	}
	c.conn = acp.NewClientSideConnection(c, nc, nc)
	c.conn.SetLogger(slog.New(slog.DiscardHandler))
	resp, err := c.conn.Initialize(wait.Context(t), req)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	c.init = resp
	t.Cleanup(func() { _ = nc.Close() })
	return c
}

func dial(t *testing.T, s *Server, opts ...clientOpt) *testClient {
	t.Helper()
	return dialConn(t, s.Pipe(t.Context()), opts...)
}

func dialSocket(t *testing.T, home string, opts ...clientOpt) *testClient {
	t.Helper()
	nc, err := net.Dial("unix", SocketPath(home))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return dialConn(t, nc, opts...)
}

// send submits one prompt on a fresh session and answers the session and the prompt's error.
func (c *testClient) send(ctx context.Context, text string) (acp.SessionId, acp.PromptResponse, error) {
	sess, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		c.t.Fatalf("new session: %v", err)
	}
	resp, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
	return sess.SessionId, resp, err
}

// run submits a command and answers its events and its terminal event.
func (c *testClient) run(req protocol.CommandRequest) ([]protocol.Event, protocol.Event) {
	c.t.Helper()
	b, _ := json.Marshal(req)
	sess, _, err := c.send(wait.Context(c.t), string(b))
	if err != nil {
		c.t.Fatalf("prompt %s: %v", req.Command, err)
	}
	evs := c.sessionEvents(sess)
	if len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
		c.t.Fatalf("%s: no terminal event in %+v", req.Command, evs)
	}
	return evs, evs[len(evs)-1]
}

func (c *testClient) sessionEvents(s acp.SessionId) []protocol.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.Event(nil), c.events[s]...)
}

func (c *testClient) gotBroadcasts() []protocol.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.Event(nil), c.broadcasts...)
}

func (c *testClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	if c.stall != nil {
		<-c.stall
	}
	chunk := n.Update.AgentMessageChunk
	if chunk == nil || chunk.Content.Text == nil {
		return nil
	}
	e, err := protocol.Decode([]byte(chunk.Content.Text.Text))
	if err != nil {
		c.t.Errorf("undecodable event: %v", err)
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if protocol.IsBroadcast(e) {
		c.broadcasts = append(c.broadcasts, e)
	} else {
		c.events[n.SessionId] = append(c.events[n.SessionId], e)
	}
	return nil
}

func (c *testClient) RequestPermission(_ context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	var q protocol.Ask
	b, _ := json.Marshal(r.Meta[protocol.MetaAsk])
	_ = json.Unmarshal(b, &q)
	c.mu.Lock()
	c.asks = append(c.asks, q)
	answer := c.answer
	c.mu.Unlock()
	select {
	case c.asked <- q:
	default:
	}
	if answer == nil {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	a, ok := answer(q)
	if !ok {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return acp.RequestPermissionResponse{
		Outcome: acp.NewRequestPermissionOutcomeSelected(protocol.AskOptionID),
		Meta:    map[string]any{protocol.MetaAnswer: a},
	}, nil
}

func (c *testClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, nil
}
func (c *testClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, nil
}
func (c *testClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, nil
}
func (c *testClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, nil
}
func (c *testClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, nil
}
func (c *testClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, nil
}
func (c *testClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, nil
}

// shortHome is a home whose socket path fits the Mac's 104 bytes, which t.TempDir often does not.
func shortHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir + "/home"
}

// pending is a command submitted without waiting for it.
type pending struct {
	c       *testClient
	session acp.SessionId
	done    chan error
}

// start submits a command and returns at once.
func (c *testClient) start(req protocol.CommandRequest) *pending {
	c.t.Helper()
	b, _ := json.Marshal(req)
	sess, err := c.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		c.t.Fatalf("new session: %v", err)
	}
	p := &pending{c: c, session: sess.SessionId, done: make(chan error, 1)}
	go func() {
		_, err := c.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}})
		p.done <- err
	}()
	return p
}

// jobID waits for the job's first event and answers its id.
func (p *pending) jobID() string {
	p.c.t.Helper()
	var id string
	wait.Until(p.c.t, "the job's first event", func() bool {
		if evs := p.c.sessionEvents(p.session); len(evs) > 0 {
			id = evs[0].JobID
		}
		return id != ""
	})
	return id
}

// end waits for the command's prompt to return and answers its terminal event.
func (p *pending) end() protocol.Event {
	p.c.t.Helper()
	if err := wait.Recv(p.c.t, "the command's end", p.done); err != nil {
		p.c.t.Fatalf("prompt: %v", err)
	}
	evs := p.c.sessionEvents(p.session)
	if len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
		p.c.t.Fatalf("no terminal event: %+v", evs)
	}
	return evs[len(evs)-1]
}

// closing is a func that closes ch once, however many times it is called: a test calls it to
// release what holds work, and registers it with t.Cleanup so a failed step never leaves the work
// held when the server closes.
func closing(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}
