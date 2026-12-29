// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/protocol"
)

// conn is one client connection: the ACP agent side of it.
type conn struct {
	s     *Server
	id    string
	nc    net.Conn
	acp   *acp.AgentSideConnection
	ready chan struct{}
	// ours is whether the operating system says the peer is one of Outwright's own apps,
	// decided once at accept and never from what the client says.
	ours bool
	// owner is whether this is the owner's own connection, made by the composition that links
	// the engine in process (OwnerPipe), and never from what a client says. Nothing on it is gated.
	owner bool
	// clientName is the name the client gave at the handshake, cleaned and capped: it says who
	// writes (protocol.ClientMCP is an agent) and grants nothing.
	clientName string
	// listening is whether the client opted in to broadcasts at the handshake.
	listening atomic.Bool
	// life is the connection's own context: it ends with the connection's serving, and carries
	// what an event no command answers (a broadcast, a command's progress) is sent under.
	life context.Context
	// broadcastSession is the session a broadcast is addressed on, which the receiver ignores.
	broadcastSession acp.SessionId
	// withoutJob and withoutLogs are the broadcasts the client said at the handshake it does not
	// want (protocol.MetaWithout).
	withoutJob, withoutLogs atomic.Bool

	// now is the clock early cancels age by; nil is the system's.
	now func() time.Time

	// sessionsMu guards sessions, cancelled and answered: the command running on each session, by
	// its cancel; the sessions cancelled before their command started, each with when (at most
	// maxEarlyCancels, each for earlyCancelLife); and the sessions whose command has answered (at
	// most maxEarlyCancels), whose cancel ends nothing.
	sessionsMu sync.Mutex
	sessions   map[acp.SessionId]context.CancelFunc
	cancelled  []earlyCancel
	answered   []acp.SessionId
}

// earlyCancel is a cancel of a session whose command has not started, and when it came.
type earlyCancel struct {
	session acp.SessionId
	at      time.Time
}

// maxEarlyCancels is the most sessions remembered as cancelled before their command started, and
// as answered: a client mints a session per command and cancels it once, so a handful is plenty.
const maxEarlyCancels = 64

// earlyCancelLife is how long a cancel that came before its command is remembered: it overtakes
// its prompt by moments, never by this.
const earlyCancelLife = 10 * time.Second

func (c *conn) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// running is ctx for the command on session, ended by a cancel of that session (cancelSession),
// one that came before it (within earlyCancelLife) too; done forgets it once the command has
// answered, and a cancel of the session after that ends nothing.
func (c *conn) running(session acp.SessionId, ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()
	if i := slices.Index(c.answered, session); i >= 0 {
		c.answered = slices.Delete(c.answered, i, i+1)
	}
	if i := slices.IndexFunc(c.cancelled, func(e earlyCancel) bool { return e.session == session }); i >= 0 {
		early := c.cancelled[i]
		c.cancelled = slices.Delete(c.cancelled, i, i+1)
		if c.clock().Sub(early.at) < earlyCancelLife {
			cancel()
			return ctx, cancel
		}
	}
	if c.sessions == nil {
		c.sessions = map[acp.SessionId]context.CancelFunc{}
	}
	c.sessions[session] = cancel
	return ctx, func() {
		c.sessionsMu.Lock()
		delete(c.sessions, session)
		if len(c.answered) == maxEarlyCancels {
			c.answered = slices.Delete(c.answered, 0, 1)
		}
		c.answered = append(c.answered, session)
		c.sessionsMu.Unlock()
		cancel()
	}
}

// cancelSession ends the command running on session, read or job; one not started yet ends as it
// starts, if it starts within earlyCancelLife. A session whose command has answered is let be: the
// cancel crossed its answer, and ends no later command on it.
func (c *conn) cancelSession(session acp.SessionId) {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()
	if cancel, ok := c.sessions[session]; ok {
		cancel()
		return
	}
	if slices.Contains(c.answered, session) ||
		slices.ContainsFunc(c.cancelled, func(e earlyCancel) bool { return e.session == session }) {
		return
	}
	if len(c.cancelled) == maxEarlyCancels {
		c.cancelled = slices.Delete(c.cancelled, 0, 1)
	}
	c.cancelled = append(c.cancelled, earlyCancel{session: session, at: c.clock()})
}

// wants is whether the client wants broadcasts of type t: every type but those it said it does
// not want at the handshake (job and logs, the ones honoured).
func (c *conn) wants(t string) bool {
	switch t {
	case protocol.TypeJob:
		return !c.withoutJob.Load()
	case protocol.TypeLogs:
		return !c.withoutLogs.Load()
	}
	return true
}

// ownersApp is whether the connection is the owner's for the gate: the owner's own in-process
// connection, or one the operating system verified as one of Outwright's own apps (its peer's
// code signature, never what the client says). The CLI, the MCP shim and the daemon itself are
// never verified, so they stay gated.
func (c *conn) ownersApp() bool { return c.owner || c.ours }

// gatedReader holds the SDK's read loop until the connection is wired up, so no request is
// handled before c.acp is set.
type gatedReader struct {
	r     io.Reader
	ready <-chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.ready
	return g.r.Read(p)
}

func (s *Server) serveConn(ctx context.Context, nc net.Conn, owner bool) {
	c := &conn{s: s, id: newID(), nc: nc, owner: owner, ready: make(chan struct{}), broadcastSession: acp.SessionId(newID()), life: ctx}
	if p := s.cfg.Platform.Peers; p != nil {
		c.ours = p.IsOurApp(nc)
	}
	out := newOutbox(nc, s.writeTimeout, s.maxQueued, s.log)
	defer out.close()
	c.acp = acp.NewAgentSideConnection(c, out, &gatedReader{r: nc, ready: c.ready})
	c.acp.SetLogger(sdkLogger(s.log))
	s.addConn(c)
	close(c.ready)
	defer s.removeConn(c)
	defer nc.Close()
	select {
	case <-ctx.Done():
		_ = nc.Close()
		<-c.acp.Done()
	case <-c.acp.Done():
	}
}

// keepAlive says on the session every AliveEvery that the command on it is still at work
// (protocol.TypeAlive), until its terminal event (emit with the context it answers, or a watcher
// it carries), or the command's end, whichever is first; nothing of it is sent once it answered.
// Each prompt has its own: the stop travels in the context it answers, so overlapping prompts on
// one session never stop each other's.
func (c *conn) keepAlive(ctx context.Context, session acp.SessionId) (context.Context, func()) {
	every := c.s.cfg.AliveEvery
	if every <= 0 {
		every = protocol.AliveEvery
	}
	ticks := c.s.aliveTicks
	if ticks == nil {
		ticks = func(d time.Duration) (<-chan time.Time, func()) {
			tick := time.NewTicker(d)
			return tick.C, tick.Stop
		}
	}
	quit, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		tick, stopTick := ticks(every)
		defer stopTick()
		for {
			select {
			case <-quit:
				return
			case <-tick:
				c.send(ctx, session, protocol.Event{Type: protocol.TypeAlive})
			}
		}
	}()
	var once sync.Once
	stop := func() { once.Do(func() { close(quit); <-gone }) }
	return context.WithValue(ctx, aliveKey{}, stop), stop
}

// aliveKey keys a prompt's alive stop in the context it answers.
type aliveKey struct{}

// aliveStop is the alive stop of the prompt ctx answers, or nil.
func aliveStop(ctx context.Context) func() {
	stop, _ := ctx.Value(aliveKey{}).(func())
	return stop
}

// emit sends one event on a session. A client that has gone is not an error of the command.
func (c *conn) emit(ctx context.Context, session acp.SessionId, e protocol.Event) {
	if stop := aliveStop(ctx); stop != nil && protocol.Terminal(e) {
		stop()
	}
	c.send(ctx, session, e)
}

// send writes one event on a session as an ACP agent message chunk.
func (c *conn) send(ctx context.Context, session acp.SessionId, e protocol.Event) {
	e.Protocol = protocol.ProtocolVersion
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	// The event goes as the text of a JSON-RPC message, escaped once more: one that could outgrow a
	// line fails its command, and anything else that would is not sent, so the connection goes on.
	if escapedLen(b)+lineEnvelope > cmp.Or(c.s.maxLine, protocol.MaxLine) {
		c.s.log.Warn("event too large for a line", "job", e.JobID, "type", e.Type)
		if e.Type != protocol.TypeResult {
			return
		}
		e = errorEvent(e.JobID, protocol.CodeTooLarge, "the answer is larger than a connection carries")
		e.Protocol = protocol.ProtocolVersion
		if b, err = json.Marshal(e); err != nil {
			return
		}
	}
	_ = c.acp.SessionUpdate(context.WithoutCancel(ctx), acp.SessionNotification{
		SessionId: session,
		Update: acp.SessionUpdate{AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
			Content: acp.TextBlock(string(b)),
		}},
	})
}

// errAskRefused is a client that would not or could not answer a question.
var errAskRefused = errors.New("transport: the client did not answer")

// ask puts a question to this client on a session and waits for its answer.
func (c *conn) ask(ctx context.Context, session acp.SessionId, q protocol.Ask) (protocol.Answer, error) {
	resp, err := c.acp.RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: session,
		Options: []acp.PermissionOption{{
			OptionId: protocol.AskOptionID, Name: protocol.AskOptionID, Kind: acp.PermissionOptionKindAllowOnce,
		}},
		ToolCall: acp.ToolCallUpdate{ToolCallId: acp.ToolCallId(q.ID)},
		Meta:     map[string]any{protocol.MetaAsk: q},
	})
	if err != nil {
		return protocol.Answer{}, fmt.Errorf("transport: ask: %w", err)
	}
	if resp.Outcome.Selected == nil {
		return protocol.Answer{}, errAskRefused
	}
	raw, ok := resp.Meta[protocol.MetaAnswer]
	if !ok {
		return protocol.Answer{}, errAskRefused
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return protocol.Answer{}, errAskRefused
	}
	var a protocol.Answer
	if err := json.Unmarshal(b, &a); err != nil {
		return protocol.Answer{}, errAskRefused
	}
	return a, nil
}

// lineEnvelope is what a session update adds around an event's text, with room to spare.
const lineEnvelope = 4 << 10

// escapedLen is the most b takes as a JSON string (the escaping encoding/json does): a quote or
// a backslash doubles, a control character, <, > or & is six, U+2028 and U+2029 six for three.
func escapedLen(b []byte) int {
	n := 0
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"' || c == '\\':
			n += 2
		case c < 0x20 || c == '<' || c == '>' || c == '&':
			n += 6
		case c == 0xE2 && i+2 < len(b) && b[i+1] == 0x80 && (b[i+2] == 0xA8 || b[i+2] == 0xA9):
			n += 6
			i += 2
		default:
			n++
		}
	}
	return n
}
