// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/protocol"
)

// startWait is how long Dial waits for a daemon it started to answer.
const startWait = 5 * time.Second

// AskFunc answers an ordinary question a command puts to this client.
type AskFunc func(ctx context.Context, q protocol.Ask) (protocol.Answer, error)

// Option configures Dial.
type Option func(*options)

type options struct {
	daemon     string
	version    string
	noStart    bool
	jobControl bool
	broadcasts bool
	ask        AskFunc
	name       string
	wait       time.Duration
}

// WithWait is how long Dial waits for a daemon it started to answer and for a stale one to stop,
// in place of the usual seconds: for a caller that knows its daemon starts slowly.
func WithWait(d time.Duration) Option { return func(o *options) { o.wait = d } }

// within is limit, or def when limit is zero.
func within(limit, def time.Duration) time.Duration {
	if limit > 0 {
		return limit
	}
	return def
}

// WithClientName is the name this client gives in the handshake (protocol.ClientMCP for the MCP
// server), which says who writes and nothing else.
func WithClientName(name string) Option { return func(o *options) { o.name = name } }

// WithDaemon is the outwrightd to start when none answers; by default the one beside this
// executable.
func WithDaemon(path string) Option { return func(o *options) { o.daemon = path } }

// WithVersion is this client's build version. A client shipped with its daemon (the CLI, the
// MCP shim) needs a daemon of the same major and at least its minor: a stale one is stopped and
// this client's own started.
func WithVersion(v string) Option { return func(o *options) { o.version = v } }

// JobControl dials for the daemon's own job control (listing, attaching to and cancelling jobs),
// which skips the version check: work on a daemon an update left behind can still be seen and
// stopped before it is replaced.
func JobControl() Option { return func(o *options) { o.jobControl = true } }

// NoStart dials only a daemon already running.
func NoStart() Option { return func(o *options) { o.noStart = true } }

// WithBroadcasts asks for the daemon's broadcasts; OnBroadcast receives them.
func WithBroadcasts() Option { return func(o *options) { o.broadcasts = true } }

// WithAsk answers ordinary questions; without it every question is refused.
func WithAsk(f AskFunc) Option { return func(o *options) { o.ask = f } }

// ErrNotSent is a call that never reached the daemon: its session could not be opened over a
// connection that is broken, so nothing of it ran, and it is safe to send again over a new one.
var ErrNotSent = errors.New("client: the call did not reach the daemon")

// watchedWriter is the connection's writer, remembering a write that failed: the daemon is gone.
type watchedWriter struct {
	w      net.Conn
	failed atomic.Bool
}

func (w *watchedWriter) Write(b []byte) (int, error) {
	n, err := w.w.Write(b)
	if err != nil {
		w.failed.Store(true)
	}
	return n, err
}

// sessionFailed is the error of a call whose session could not be opened: ErrNotSent when the
// connection is broken (a write failed, or it has ended) and the caller still waits, else the
// error as it is, so a call given up or refused is never taken for a gone daemon.
func (c *Client) sessionFailed(ctx context.Context, err error) error {
	broken := c.out.failed.Load()
	select {
	case <-c.conn.Done():
		broken = true
	default:
	}
	if broken && ctx.Err() == nil {
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	return fmt.Errorf("client: %w", err)
}

// ErrMismatch is a daemon this client cannot use, even after replacing a stale one.
var ErrMismatch = errors.New("client: this client and the daemon do not match")

// ErrDevOnOwnersHome is a development build asked to start its daemon on the owner's own home,
// which it never does: that daemon would open, and migrate, the owner's real store.
var ErrDevOnOwnersHome = errors.New("client: a development build does not start a daemon on the owner's home; " +
	"start Outwright, or set OUTWRIGHT_HOME to another folder")

// Client is one connection to the daemon.
type Client struct {
	nc      net.Conn
	out     *watchedWriter
	conn    *acp.ClientSideConnection
	opts    options
	version string
	plan    string

	mu       sync.Mutex
	sessions map[acp.SessionId]*stream
	onCast   func(protocol.Event)
}

// stream is one command's events as they come: on sees each, and only the last terminal one is
// kept, so a job of any length holds one event. decodeErr is the first event of it that did not
// decode, which fails this command and no other.
type stream struct {
	end       protocol.Event
	ended     bool
	decodeErr error
	on        func(protocol.Event)
}

// Dial connects to the daemon of home, starting it when none answers (unless NoStart), and
// replacing it once when it is stale.
func Dial(ctx context.Context, home string, opts ...Option) (*Client, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	replaced := false
	for {
		nc, err := dialOrStart(ctx, home, o)
		if err != nil {
			return nil, err
		}
		c, err := handshake(ctx, nc, o)
		if err != nil {
			return nil, err
		}
		if o.version == "" || o.jobControl || protocol.Compatible(o.version, c.version, true) {
			return c, nil
		}
		_ = c.Close()
		if replaced || o.noStart || !protocol.Stale(o.version, c.version) {
			return nil, fmt.Errorf("%w: client %s, daemon %s (stop it with outwright daemon stop, or use a matching build)",
				ErrMismatch, o.version, c.version)
		}
		// A stale daemon with work running is left to finish it (ErrJobsRunning).
		if err := stopWithin(home, false, false, o.wait); err != nil {
			return nil, fmt.Errorf("client: stopping the stale daemon: %w", err)
		}
		replaced = true
	}
}

// installedDaemon is the daemon in the helper folder of the installed app on macOS, which a
// copied CLI (the Claude Desktop extension's server/outwright) falls back to.
var installedDaemon = installedDaemonIn("/Applications")

// installedDaemonIn is the app's daemon when applications is the folder it is installed in.
func installedDaemonIn(applications string) string {
	return filepath.Join(applications, "Outwright.app", "Contents", "Helpers", "outwrightd")
}

// ErrNoDaemon is a client with no daemon beside it and none installed.
var ErrNoDaemon = errors.New("client: no outwrightd found; install Outwright.app")

// daemonFor finds the daemon for the client at self: beside the program self links to (a
// Homebrew link onto the PATH, a hand-made ln -s), else, on macOS, the installed app's.
func daemonFor(self, goos, installed string) (string, error) {
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	beside := filepath.Join(filepath.Dir(self), "outwrightd")
	if isFile(beside) {
		return beside, nil
	}
	if goos == "darwin" && isFile(installed) {
		return installed, nil
	}
	return "", fmt.Errorf("%w (looked beside %s)", ErrNoDaemon, self)
}

// onOwnersHome is whether home is the owner's own home.
func onOwnersHome(home string) bool {
	owners, err := protocol.OwnersHome()
	return err == nil && filepath.Clean(home) == filepath.Clean(owners)
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func dialOrStart(ctx context.Context, home string, o options) (net.Conn, error) {
	sock := protocol.SocketPath(home)
	if nc, err := net.Dial("unix", sock); err == nil || o.noStart {
		return nc, err
	}
	if protocol.IsDev(o.version) && onOwnersHome(home) {
		return nil, ErrDevOnOwnersHome
	}
	daemon := o.daemon
	if daemon == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("client: finding outwrightd: %w", err)
		}
		if daemon, err = daemonFor(self, runtime.GOOS, installedDaemon); err != nil {
			return nil, err
		}
	}
	if err := start(daemon, home); err != nil {
		return nil, fmt.Errorf("client: starting %s: %w", daemon, err)
	}
	deadline := time.Now().Add(within(o.wait, startWait))
	for {
		nc, err := net.Dial("unix", sock)
		if err == nil {
			return nc, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("client: the daemon did not answer: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Over speaks the protocol on a connection made elsewhere (an in-process pipe), with no daemon
// to find or start.
func Over(ctx context.Context, nc net.Conn, opts ...Option) (*Client, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	return handshake(ctx, nc, o)
}

func handshake(ctx context.Context, nc net.Conn, o options) (*Client, error) {
	c := &Client{nc: nc, out: &watchedWriter{w: nc}, opts: o, sessions: map[acp.SessionId]*stream{}}
	c.conn = acp.NewClientSideConnection(c, c.out, nc)
	c.conn.SetLogger(slog.New(slog.DiscardHandler))
	req := acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}
	if o.name != "" {
		req.ClientInfo = &acp.Implementation{Name: o.name, Version: o.version}
	}
	if o.broadcasts {
		req.Meta = map[string]any{protocol.MetaBroadcasts: true}
	}
	resp, err := c.conn.Initialize(ctx, req)
	if err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("client: handshake: %w", err)
	}
	if resp.AgentInfo != nil {
		c.version = resp.AgentInfo.Version
	}
	c.plan, _ = resp.Meta[protocol.MetaPlan].(string)
	return c, nil
}

// Done is closed once the connection has ended, from either side: a daemon that stopped or
// restarted closes it.
func (c *Client) Done() <-chan struct{} { return c.conn.Done() }

// Close ends the connection; the daemon cancels the interactive jobs it started.
func (c *Client) Close() error {
	err := c.nc.Close()
	<-c.conn.Done()
	return err
}

// DaemonVersion is the daemon's build version; Plan its installation's plan.
func (c *Client) DaemonVersion() string { return c.version }

// Plan is the plan the daemon runs.
func (c *Client) Plan() string { return c.plan }

// OnBroadcast receives every broadcast, on the connection's read loop: it must not block.
func (c *Client) OnBroadcast(f func(protocol.Event)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onCast = f
}

// Run submits a command and answers its terminal event, a result or an error; on, when set,
// sees every event as it arrives.
func (c *Client) Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	return c.run(ctx, req, on, nil)
}

// RunChosen is Run carrying the owner's answer to an owner_choice (protocol.MetaChosen), which only
// the owner's own connection honours.
func (c *Client) RunChosen(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	return c.run(ctx, req, on, map[string]any{protocol.MetaChosen: true})
}

func (c *Client) run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event), meta map[string]any) (protocol.Event, error) {
	if c.opts.ask != nil {
		req.ExpectOwner = true
	}
	b, err := json.Marshal(req)
	if err != nil {
		return protocol.Event{}, err
	}
	sess, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		return protocol.Event{}, c.sessionFailed(ctx, err)
	}
	s := &stream{on: on}
	c.mu.Lock()
	c.sessions[sess.SessionId] = s
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.sessions, sess.SessionId)
		c.mu.Unlock()
	}()
	if _, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}, Meta: meta}); err != nil {
		return protocol.Event{}, fmt.Errorf("client: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.decodeErr != nil {
		return protocol.Event{}, fmt.Errorf("%w: %v", ErrMismatch, s.decodeErr)
	}
	if s.ended {
		return s.end, nil
	}
	return protocol.Event{}, errors.New("client: the command ended without a result")
}

// EventError is an error event a helper turns into a Go error.
// EventError is an error event: its code and message, and the command to use instead and the
// param at fault when it names them.
type EventError struct{ Code, Msg, Use, Param string }

func (e *EventError) Error() string { return e.Code + ": " + e.Msg }

func (c *Client) runFor(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event), out any) error {
	end, err := c.Run(ctx, req, on)
	if err != nil {
		return err
	}
	if end.Type == protocol.TypeError {
		return &EventError{Code: end.Code, Msg: end.Msg, Use: end.Use, Param: end.Param}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(end.Payload, out)
}

// Catalog is what this daemon can do.
func (c *Client) Catalog(ctx context.Context) (protocol.Catalog, error) {
	var cat protocol.Catalog
	return cat, c.runFor(ctx, protocol.CommandRequest{Command: protocol.CommandCatalog}, nil, &cat)
}

// Jobs lists the daemon's jobs.
func (c *Client) Jobs(ctx context.Context) ([]protocol.JobSnapshot, error) {
	var p struct {
		Jobs []protocol.JobSnapshot `json:"jobs"`
	}
	return p.Jobs, c.runFor(ctx, protocol.CommandRequest{Command: protocol.ControlJobs}, nil, &p)
}

// Attach streams a job until it ends and answers its terminal event.
func (c *Client) Attach(ctx context.Context, id string, on func(protocol.Event)) (protocol.Event, error) {
	return c.Run(ctx, protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}}, on)
}

// Cancel cancels a job and answers its snapshot.
func (c *Client) Cancel(ctx context.Context, id string) (protocol.JobSnapshot, error) {
	var s protocol.JobSnapshot
	return s, c.runFor(ctx, protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}}, nil, &s)
}

func (c *Client) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	chunk := n.Update.AgentMessageChunk
	if chunk == nil || chunk.Content.Text == nil {
		return nil
	}
	e, err := protocol.Decode([]byte(chunk.Content.Text.Text))
	c.mu.Lock()
	if err != nil {
		// Only the command it came on fails; one on no command's session is dropped.
		if s := c.sessions[n.SessionId]; s != nil && s.decodeErr == nil {
			s.decodeErr = err
		}
		c.mu.Unlock()
		return nil
	}
	if !protocol.Known(e) {
		c.mu.Unlock()
		return nil
	}
	if protocol.IsBroadcast(e) {
		cast := c.onCast
		c.mu.Unlock()
		if cast != nil {
			cast(e)
		}
		return nil
	}
	s := c.sessions[n.SessionId]
	if s != nil && protocol.Terminal(e) {
		s.end, s.ended = e, true
	}
	c.mu.Unlock()
	if s != nil && s.on != nil {
		s.on(e)
	}
	return nil
}

// RequestPermission answers an ordinary question through the AskFunc. A confirm is the gate
// asking the owner, which only Outwright's own apps answer; this client refuses it.
func (c *Client) RequestPermission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	refuse := acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	var q protocol.Ask
	b, err := json.Marshal(r.Meta[protocol.MetaAsk])
	if err != nil || json.Unmarshal(b, &q) != nil || q.Kind == protocol.KindConfirm || c.opts.ask == nil {
		return refuse, nil
	}
	a, err := c.opts.ask(ctx, q)
	if err != nil {
		return refuse, nil
	}
	return acp.RequestPermissionResponse{
		Outcome: acp.NewRequestPermissionOutcomeSelected(protocol.AskOptionID),
		Meta:    map[string]any{protocol.MetaAnswer: a},
	}, nil
}

func (c *Client) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound("fs/read_text_file")
}

func (c *Client) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound("fs/write_text_file")
}

func (c *Client) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound("terminal/create")
}

func (c *Client) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound("terminal/kill")
}

func (c *Client) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound("terminal/output")
}

func (c *Client) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound("terminal/release")
}

func (c *Client) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound("terminal/wait_for_exit")
}

// ControlError is the daemon refusing a settings control with one of the protocol's codes
// (JSON-RPC -32000, data.code).
type ControlError struct{ Code, Msg string }

func (e *ControlError) Error() string { return e.Code + ": " + e.Msg }

// Settings sends one settings control (get, set or reset) and answers what the daemon put in the
// response's _meta. A refusal with a code is a *ControlError; any other is an error with the
// daemon's words.
func (c *Client) Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	b, err := json.Marshal(protocol.ControlRequest{Control: protocol.ControlSettings, Settings: &req})
	if err != nil {
		return protocol.SettingsResponse{}, err
	}
	sess, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		return protocol.SettingsResponse{}, c.sessionFailed(ctx, err)
	}
	resp, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}})
	if err != nil {
		return protocol.SettingsResponse{}, controlError(err)
	}
	var out protocol.SettingsResponse
	raw, err := json.Marshal(resp.Meta[protocol.MetaSettings])
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return protocol.SettingsResponse{}, fmt.Errorf("%w: the settings answer does not read", ErrMismatch)
	}
	return out, nil
}

// controlError is a settings control's ACP error as a Go error: a *ControlError when the daemon
// gave a code, else its message and the detail it gave.
func controlError(err error) error {
	var re *acp.RequestError
	if !errors.As(err, &re) {
		return fmt.Errorf("client: %w", err)
	}
	data, _ := re.Data.(map[string]any)
	if code, ok := data["code"].(string); ok && code != "" {
		return &ControlError{Code: code, Msg: re.Message}
	}
	if detail, ok := data["error"].(string); ok && detail != "" {
		return errors.New(detail)
	}
	return errors.New(re.Message)
}
