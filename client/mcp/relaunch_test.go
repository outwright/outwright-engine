// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeExe is the executable on disk as a stat sees it.
type fakeExe struct {
	mu  sync.Mutex
	st  stamp
	err error
}

func (f *fakeExe) stat() (stamp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st, f.err
}

func (f *fakeExe) set(st stamp, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st, f.err = st, err
}

var (
	oldBuild = stamp{{ok: true, ino: 1, size: 100, mod: 1}}
	newBuild = stamp{{ok: true, ino: 2, size: 120, mod: 2}}
)

// rig stands in for the new executable: a try starts a session of its own in this test, over
// pipes, taking over the handshake as a new process does, and a move hands it the session.
type rig struct {
	t         *testing.T
	d         *fakeDaemon
	tried     chan resume
	committed chan resume
	ready     chan struct{} // a try took the handshake and the session keeps it
	mu        sync.Mutex
	fail      bool
	hang      chan struct{} // a try waits on it when set
	// looks is the session's wait for input running out: each value sent is one look at the
	// executable.
	looks chan time.Time
	// starts and outcomes count the tries begun and the tries whose outcome is in.
	starts, outcomes atomic.Int32
	// heldByAnswer has a value once the session, about to move, found an answer still being
	// written to the client.
	heldByAnswer chan struct{}
}

func newRig(t *testing.T, d *fakeDaemon) *rig {
	return &rig{t: t, d: d, tried: make(chan resume, 64), committed: make(chan resume, 16), ready: make(chan struct{}, 64),
		looks: make(chan time.Time), heldByAnswer: make(chan struct{}, 1)}
}

// look has the session look at its executable once, as its wait for input runs out.
func (g *rig) look() {
	g.t.Helper()
	select {
	case g.looks <- time.Time{}:
	case <-wait.Timeout():
		g.t.Fatal("the session never waited for input again")
	}
}

// looked has the session look once and finish what that look started: the next look is taken
// only once the session is back waiting for input.
func (g *rig) looked() {
	g.t.Helper()
	g.look()
	g.look()
}

// lookUntil has the session look at its executable until cond holds.
func (g *rig) lookUntil(what string, cond func() bool) {
	g.t.Helper()
	wait.Until(g.t, what, func() bool {
		if cond() {
			return true
		}
		select {
		case g.looks <- time.Time{}:
		default: // the session is not waiting for input just now
		}
		return cond()
	})
}

// moved has the session look until it moved, and answers what it handed over.
func (g *rig) moved() resume {
	g.t.Helper()
	g.lookUntil("the move to the new executable", func() bool { return len(g.committed) > 0 })
	return received(g.t, g)
}

func (g *rig) failing(fail bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = fail
}

func (g *rig) prepare(ctx context.Context, hs resume) (any, error) {
	select {
	case g.tried <- hs:
	default:
	}
	g.mu.Lock()
	fail, hang := g.fail, g.hang
	g.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return nil, errors.New("the new executable did not start")
	}
	sctx, cancel := context.WithCancel(context.Background())
	g.t.Cleanup(cancel)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	handshake := resume{Init: hs.Init, Initialized: hs.Initialized}
	cat, _ := g.d.Catalog(sctx)
	go func() {
		_ = run(sctx, func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, g.d, passThrough(cat)) },
			inR, outW, &handshake, nil)
		_ = outW.Close()
	}()
	took, err := confirm(sctx, outR, wait.Limit)
	if err != nil {
		return nil, err
	}
	return &successor{in: inW, out: took, wait: func() {}, kill: func() {}}, nil
}

func (g *rig) commit(_ context.Context, ready any, r resume) (*successor, error) {
	g.committed <- r
	next, ok := ready.(*successor)
	if !ok {
		return nil, errors.New("nothing prepared")
	}
	return next, nil
}

// switcher watches exe with no settle and no wait between tries: the session looks at it only
// when the test has it look (look), or as a call comes.
func (g *rig) switcher(exe *fakeExe) *switcher {
	return &switcher{interval: time.Hour, settle: 0, tries: 1000,
		now: time.Now, stat: exe.stat, prepare: g.prepare, commit: g.commit,
		onPrepared: func() { g.ready <- struct{}{} },
		after:      func(time.Duration) <-chan time.Time { return g.looks },
		onTry:      func() { g.starts.Add(1) },
		onTryDone:  func() { g.outcomes.Add(1) },
		onHeldByAnswer: func() {
			select {
			case g.heldByAnswer <- struct{}{}:
			default:
			}
		},
		abort: func(ready any) {
			if next, ok := ready.(*successor); ok {
				_ = next.in.Close()
			}
		}}
}

// watchedInput is the session's input, telling when what was written has been taken: read, and
// handed on, so the reader is back waiting for more.
type watchedInput struct {
	r       io.Reader
	mu      sync.Mutex
	read    int
	waiting bool
}

func (w *watchedInput) Read(p []byte) (int, error) {
	w.mu.Lock()
	w.waiting = true
	w.mu.Unlock()
	n, err := w.r.Read(p)
	w.mu.Lock()
	w.read += n
	if n > 0 {
		w.waiting = false
	}
	w.mu.Unlock()
	return n, err
}

// taken is whether the first n bytes were read and handed on.
func (w *watchedInput) taken(n int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.read >= n && w.waiting
}

// lineClient speaks to a session line by line, as an agent's client does over stdio.
type lineClient struct {
	t       *testing.T
	in      io.Writer
	input   *watchedInput
	written int
	got     chan map[string]any
	seen    []map[string]any
	id      int
	init    []byte
	done    []byte
	pad     string // padding the initialize carries, when set
}

func startSession(t *testing.T, d *fakeDaemon, sw *switcher) *lineClient {
	t.Helper()
	return startSessionOut(t, d, sw, func(w io.Writer) io.Writer { return w })
}

// startSessionOut is startSession with the session's output to the client through wrap.
func startSessionOut(t *testing.T, d *fakeDaemon, sw *switcher, wrap func(io.Writer) io.Writer) *lineClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cat, _ := d.Catalog(ctx)
	input := &watchedInput{r: inR}
	go func() {
		_ = run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, d, passThrough(cat)) },
			input, wrap(outW), nil, sw)
		_ = outW.Close()
	}()
	t.Cleanup(func() { _ = inW.Close(); cancel(); _ = outR.Close() })
	c := &lineClient{t: t, in: inW, input: input, got: make(chan map[string]any, 64)}
	go func() {
		dec := json.NewDecoder(outR)
		for {
			var m map[string]any
			if dec.Decode(&m) != nil {
				close(c.got)
				return
			}
			c.got <- m
		}
	}()
	return c
}

func (c *lineClient) write(b []byte) {
	c.t.Helper()
	if _, err := c.in.Write(b); err != nil {
		c.t.Fatal(err)
	}
	c.written += len(b)
}

// taken waits until the session has taken all that was written.
func (c *lineClient) taken() {
	c.t.Helper()
	wait.Until(c.t, "the session to take the input", func() bool { return c.input.taken(c.written) })
}

// saw is whether a message ok takes has come, without waiting for one.
func (c *lineClient) saw(ok func(map[string]any) bool) bool {
	for {
		select {
		case m, open := <-c.got:
			if !open {
				return slices.ContainsFunc(c.seen, ok)
			}
			c.seen = append(c.seen, m)
		default:
			return slices.ContainsFunc(c.seen, ok)
		}
	}
}

func (c *lineClient) line(id int, method string, params any) []byte {
	m := map[string]any{"jsonrpc": "2.0", "method": method}
	if id > 0 {
		m["id"] = id
	}
	if params != nil {
		m["params"] = params
	}
	b, _ := json.Marshal(m)
	return append(b, '\n')
}

// request sends a request and answers its id, not waiting for the answer.
func (c *lineClient) request(method string, params any) int {
	c.id++
	c.write(c.line(c.id, method, params))
	return c.id
}

func (c *lineClient) callLine(tool string) (int, []byte) {
	c.id++
	return c.id, c.line(c.id, "tools/call", map[string]any{"name": tool, "arguments": map[string]any{}})
}

// await is the first message from the server that ok takes.
// awaitLooking is await that calls look whenever no message is waiting: the server moves on only
// as the test moves it.
func (c *lineClient) awaitLooking(what string, ok func(map[string]any) bool, look func()) map[string]any {
	c.t.Helper()
	var found map[string]any
	wait.Until(c.t, what, func() bool {
		for _, m := range c.seen {
			if ok(m) {
				found = m
				return true
			}
		}
		select {
		case m, open := <-c.got:
			if !open {
				c.t.Fatalf("%s: the server ended", what)
			}
			c.seen = append(c.seen, m)
		default:
			look()
		}
		return false
	})
	return found
}

func (c *lineClient) await(what string, ok func(map[string]any) bool) map[string]any {
	c.t.Helper()
	// Messages come in their own order (a notification may come before an answer awaited
	// first): one seen already counts.
	for _, m := range c.seen {
		if ok(m) {
			return m
		}
	}
	limit := wait.Timeout()
	for {
		select {
		case m, open := <-c.got:
			if !open {
				c.t.Fatalf("%s: the server ended", what)
			}
			c.seen = append(c.seen, m)
			if ok(m) {
				return m
			}
		case <-limit:
			c.t.Fatalf("%s: the wait ran out after %v", what, wait.Limit)
		}
	}
}

func answerTo(id int) func(map[string]any) bool {
	return func(m map[string]any) bool {
		v, ok := m["id"].(float64)
		_, isRequest := m["method"]
		return ok && !isRequest && int(v) == id
	}
}

func isToolsChange(m map[string]any) bool { return m["method"] == methodToolsChange }

func (c *lineClient) handshake() {
	c.t.Helper()
	c.id++
	params := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "1"}}
	if c.pad != "" {
		params["_meta"] = map[string]any{"pad": c.pad}
	}
	c.init = c.line(c.id, "initialize", params)
	c.write(c.init)
	c.await("initialize", answerTo(c.id))
	c.done = c.line(0, methodInitialized, nil)
	c.write(c.done)
}

func (c *lineClient) toolNames() []string {
	c.t.Helper()
	m := c.await("tools/list", answerTo(c.request("tools/list", map[string]any{})))
	var names []string
	res, _ := m["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	for _, t := range list {
		if tm, ok := t.(map[string]any); ok {
			name, _ := tm["name"].(string)
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (c *lineClient) answers(id int) int {
	n := 0
	for _, m := range c.seen {
		if answerTo(id)(m) {
			n++
		}
	}
	return n
}

func catalogOf(commands ...string) *protocol.Catalog {
	var cat protocol.Catalog
	for _, c := range testCatalog.Commands {
		if slices.Contains(commands, c.Name) {
			cat.Commands = append(cat.Commands, c)
		}
	}
	return &cat
}

func ran(d *fakeDaemon, command string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.sent, func(r protocol.CommandRequest) bool { return r.Command == command })
}

// stayed has the session look once, and fails when that look moved it or started a try.
func stayed(t *testing.T, g *rig) {
	t.Helper()
	g.looked()
	if len(g.committed) > 0 {
		t.Fatal("moved to a new executable")
	}
	if n := g.starts.Load(); n > 0 {
		t.Fatalf("tried a new executable %d times", n)
	}
}

func received(t *testing.T, g *rig) resume {
	t.Helper()
	return wait.Recv(t, "the move to the new executable", g.committed)
}

// heldOut passes the session's output on, and holds the write of the answer to call id after the
// client has it, until release closes: the session is still in toClient, as a busy machine leaves
// it.
type heldOut struct {
	w       io.Writer
	id      float64
	release chan struct{}
}

func (h *heldOut) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	var m map[string]any
	if json.Unmarshal(p, &m) == nil && m["id"] == h.id && m["method"] == nil {
		<-h.release
	}
	return n, err
}

func tried(t *testing.T, g *rig) {
	t.Helper()
	wait.Recv(t, "a try of the new executable", g.tried)
}

// classifySeeds are FuzzClassify's seeds, run as unit cases by TestClassifySeeds.
func classifySeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	add([]byte(`[{"id":"x"},{"method":"m"},1]`))
	add([]byte(`{"id":{"a":1},"error":null}`))
}

func checkClassify(t *testing.T, b []byte) {
	for _, m := range classify(b) {
		if m.hasID && m.id == "" {
			t.Fatal("an id read as empty")
		}
	}
}

// decodeResumeSeeds are FuzzDecodeResume's seeds, run as unit cases by TestDecodeResumeSeeds.
func decodeResumeSeeds(_ testing.TB, add func(v []byte)) {
	good, _ := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), Carry: []byte("{")}.line()
	add(good)
	add([]byte(""))
	add([]byte("{}"))
}

func checkDecodeResume(t *testing.T, v []byte) {
	r, ok := decodeResume(v)
	if !ok {
		return
	}
	again, err := r.line()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodeResume(again); !ok {
		t.Fatal("a session read once does not read again")
	}
}

// fakeConn is one connection to a fake daemon: it ends (Done) when the daemon goes, and a call
// over an ended one fails as a broken pipe does.
type fakeConn struct {
	*fakeDaemon
	done   chan struct{}
	once   sync.Once
	closed bool
	// breakOn ends the connection while a call of this command runs, after the daemon saw it.
	breakOn string
	// gone is a daemon gone before its connection's end was seen: a call fails before it is sent.
	gone bool
}

var errGone = fmt.Errorf("%w: write unix ->daemon.sock: write: broken pipe", client.ErrNotSent)

func (c *fakeConn) Catalog(ctx context.Context) (protocol.Catalog, error) {
	if c.gone {
		return protocol.Catalog{}, errGone
	}
	return c.fakeDaemon.Catalog(ctx)
}

func (c *fakeConn) Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	if c.gone {
		return protocol.SettingsResponse{}, errGone
	}
	return c.fakeDaemon.Settings(ctx, req)
}

func newFakeConn(d *fakeDaemon) *fakeConn { return &fakeConn{fakeDaemon: d, done: make(chan struct{})} }

func (c *fakeConn) Done() <-chan struct{} { return c.done }

func (c *fakeConn) end() { c.once.Do(func() { close(c.done) }) }

func (c *fakeConn) Close() error { c.closed = true; c.end(); return nil }

func (c *fakeConn) Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	select {
	case <-c.done:
		return protocol.Event{}, errors.New("write unix ->daemon.sock: write: broken pipe")
	default:
	}
	if c.gone {
		return protocol.Event{}, errGone
	}
	if req.Command == c.breakOn {
		_, _ = c.fakeDaemon.Run(ctx, req, on)
		c.end()
		return protocol.Event{}, errors.New("peer disconnected before response")
	}
	return c.fakeDaemon.Run(ctx, req, on)
}

// dialer hands out connections to one fake daemon, counting the dials.
type dialer struct {
	d     *fakeDaemon
	mu    sync.Mutex
	conns []*fakeConn
	fail  error
	// breakOn is set on every connection it makes.
	breakOn string
}

func (x *dialer) dial(context.Context) (conn, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.fail != nil {
		return nil, x.fail
	}
	c := newFakeConn(x.d)
	c.breakOn = x.breakOn
	x.conns = append(x.conns, c)
	return c, nil
}

func (x *dialer) count() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.conns)
}

func found() *fakeDaemon {
	return &fakeDaemon{answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Found.", Payload: json.RawMessage(`{"messages":[]}`)}
	}}
}

func logLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// endsPromptly runs a session on in, ends its context once it waits for input, and fails when
// the session does not end then: its wait for input runs an hour, and nothing comes on in.
func endsPromptly(t *testing.T, in io.Reader) {
	t.Helper()
	d := &fakeDaemon{catalog: catalogOf("about")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	sw := &switcher{interval: time.Hour, stat: func() (stamp, error) { return stamp{}, fs.ErrNotExist },
		onWait: func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}}
	outR, outW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	defer func() { _ = outR.Close() }()
	cat, _ := d.Catalog(ctx)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, d, passThrough(cat)) },
			in, outW, nil, sw)
	}()
	wait.Recv(t, "the session to wait for input", waiting)
	cancel()
	wait.Recv(t, "the session to end once stopped", done)
}

// A session on a replaced executable: the old build keeps serving while the new one is tried and
// only the session itself decides when to move, never in the middle of a call or of a line; then
// the new build has the client's handshake, what was read so far and every later call, and the
// client is told once that the tools may have changed.
func TestTheSessionFollowsTheExecutable(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	oldD := &fakeDaemon{catalog: catalogOf("about", "mail.read"), answer: func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "mail.read" {
			select {
			case <-release:
			case <-wait.Timeout():
			}
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done."}
	}}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read", "mail.search")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	hang := make(chan struct{})
	hangOpen := sync.OnceFunc(func() { close(hang) })
	t.Cleanup(hangOpen)
	logPath := filepath.Join(t.TempDir(), "mcp.log")
	sw := g.switcher(exe)
	sw.maxLine, sw.tries = 1<<10, 3
	sw.say = moveLog(logPath, 1<<20)
	c := startSession(t, oldD, sw)
	callAbout := func(what string) {
		t.Helper()
		id, line := c.callLine("about")
		c.write(line)
		c.await(what, answerTo(id))
	}

	if !t.Run("the session starts on the old build and says what it watches", func(t *testing.T) {
		c.handshake()
		if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_read"}) {
			t.Fatalf("the old build offers %v", got)
		}
		if lines := logLines(t, logPath); len(lines) == 0 {
			t.Error("the session said nothing of the executable it watches")
		}
	}) {
		return
	}

	if !t.Run("an executable that is unchanged or missing is not tried", func(t *testing.T) {
		stayed(t, g)
		exe.set(stamp{}, fs.ErrNotExist)
		stayed(t, g)
		exe.set(oldBuild, nil)
		stayed(t, g)
		callAbout("a call on the old build")
	}) {
		return
	}

	if !t.Run("a start that fails keeps the old build, and is given up after three tries", func(t *testing.T) {
		g.failing(true)
		exe.set(newBuild, nil)
		g.lookUntil("a try of the new executable", func() bool { return g.starts.Load() >= 1 })
		callAbout("a call while the new executable fails")
		g.lookUntil("three failed tries", func() bool { return g.outcomes.Load() >= 3 })
		g.looked()
		g.looked()
		if n := g.starts.Load(); n != 3 {
			t.Fatalf("the new executable was tried %d times, want 3", n)
		}
		if len(g.committed) > 0 {
			t.Fatal("moved to an executable that never started")
		}
	}) {
		return
	}

	if !t.Run("another new file is tried afresh, and a start that hangs holds no call", func(t *testing.T) {
		g.failing(false)
		g.mu.Lock()
		g.hang = hang
		g.mu.Unlock()
		exe.set(stamp{{ok: true, ino: 3, size: 130, mod: 3}}, nil)
		g.lookUntil("a try of another new file", func() bool { return g.starts.Load() == 4 })
		callAbout("a call while the new executable hangs")
		if len(g.committed) > 0 {
			t.Fatal("moved to an executable that has not started")
		}
	}) {
		return
	}

	if !t.Run("a call in flight and a line half read each hold the move", func(t *testing.T) {
		id := c.request("tools/call", map[string]any{"name": "mail_read", "arguments": map[string]any{"id": "m1"}})
		wait.Until(t, "the call to reach the old build", func() bool { return ran(oldD, "mail.read") })
		hangOpen()
		wait.Recv(t, "the try of the new executable", g.ready)
		g.looked()
		if len(g.committed) > 0 {
			t.Fatal("moved with a call in flight")
		}
		c.id++
		long := c.id
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": long, "method": "tools/call",
			"params": map[string]any{"name": "about", "arguments": map[string]any{}, "_meta": map[string]any{"pad": strings.Repeat("a", 4<<10)}}})
		c.write(b[:3<<10])
		c.taken()
		letGo()
		if m := c.await("the call in flight", answerTo(id)); m["result"] == nil {
			t.Fatalf("the call in flight was answered %v", m)
		}
		g.looked()
		if len(g.committed) > 0 {
			t.Fatal("moved with a line longer than the session holds half passed on")
		}
		c.write(append(b[3<<10:], '\n'))
		c.await("the long call", answerTo(long))
	}) {
		return
	}

	if !t.Run("the move carries the handshake and the line read so far, and the new build answers it", func(t *testing.T) {
		const initID = 1 // the handshake's initialize, the first request
		id, line := c.callLine("mail_search")
		half := len(line) / 2
		c.write(line[:half])
		c.taken()
		r := g.moved()
		if !bytes.Equal(r.Init, c.init) || !bytes.Equal(r.Initialized, c.done) || !bytes.Equal(r.Carry, line[:half]) {
			t.Fatalf("handed over %q, %q and %q", r.Init, r.Initialized, r.Carry)
		}
		c.await("the tools' change", isToolsChange)
		c.write(line[half:])
		c.await("the call", answerTo(id))
		if ran(oldD, "mail.search") || !ran(newD, "mail.search") {
			t.Fatal("the call was not run by the new build")
		}
		if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_read", "mail_search"}) {
			t.Fatalf("after the move the tools are %v", got)
		}
		changes := 0
		for _, m := range c.seen {
			if isToolsChange(m) {
				changes++
			}
		}
		if n := c.answers(initID); n != 1 || changes != 1 {
			t.Fatalf("initialize answered %d times and the tools' change told %d times, want once each", n, changes)
		}
	}) {
		return
	}

	if !t.Run("every step of the move was written to the log, in order, by the owner alone", func(t *testing.T) {
		lines := logLines(t, logPath)
		if len(lines) < 3 {
			t.Fatalf("the log holds %q", lines)
		}
		for _, l := range lines {
			if _, err := time.Parse(time.RFC3339Nano, strings.Fields(l)[0]); err != nil {
				t.Errorf("a step without when it happened: %q", l)
			}
		}
		if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("the log is %v (%v), want the owner's alone", info, err)
		}
	}) {
		return
	}
}

// A call is what moves a session that is waiting for nothing: the call that comes while a new
// executable is ready, and the answer of the call before it still being written, wait for the
// answer and then go to the new build.
func TestACallMovesTheSession(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	release := make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	c := startSessionOut(t, oldD, g.switcher(exe), func(w io.Writer) io.Writer { return &heldOut{w: w, id: 2, release: release} })
	c.handshake()
	var second int
	var line2 []byte

	if !t.Run("the first call after a new file is answered by the old build while it is tried", func(t *testing.T) {
		exe.set(newBuild, nil)
		first, line := c.callLine("about")
		if first != 2 {
			t.Fatalf("the first call is %d, the held answer is to 2", first)
		}
		c.write(line)
		c.await("the first call", answerTo(first))
		tried(t, g)
		wait.Recv(t, "the try of the new executable", g.ready)
		if !ran(oldD, "about") || len(g.committed) > 0 {
			t.Fatal("the old build did not answer, or the session moved")
		}
	}) {
		return
	}

	if !t.Run("the next call waits for the answer still being written, then goes to the new build", func(t *testing.T) {
		second, line2 = c.callLine("mail_read")
		c.write(line2)
		wait.Recv(t, "the session to find the answer still being written", g.heldByAnswer)
		letGo()
		r := received(t, g)
		if !bytes.HasPrefix(r.Carry, line2) {
			t.Fatalf("carried %q, want the call", r.Carry)
		}
		c.await("the call", answerTo(second))
		if ran(oldD, "mail.read") || !ran(newD, "mail.read") {
			t.Fatal("the call was not run by the new build")
		}
		c.await("the tools' change", isToolsChange)
	}) {
		return
	}
}

// A session handed over, and one that is not: a handshake the new build refuses ends it before
// the client hears anything, the handover is one line that reads back whole, the server says its
// tools may change, and a session on any input ends when stopped.
func TestASessionIsHandedOverAndEnds(t *testing.T) {
	if !t.Run("a handshake the new build refuses ends the session, and the client is sent nothing", func(t *testing.T) {
		d := &fakeDaemon{catalog: catalogOf("about")}
		inR, inW := io.Pipe()
		t.Cleanup(func() { _ = inW.Close() })
		var out bytes.Buffer
		res := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":"not an object"}` + "\n"),
			Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")}
		err := run(wait.Context(t), func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, d, passThrough(*d.catalog)) }, inR, &out, &res, nil)
		if err == nil || out.Len() != 0 {
			t.Fatalf("a refused handshake: error %v, the client was sent %q", err, out.String())
		}
	}) {
		return
	}

	if !t.Run("a handover is one line that reads back whole, and names where the next process reads it", func(t *testing.T) {
		r := resume{Init: []byte(`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{}}` + "\n"),
			Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"), Carry: []byte(`{"jsonrpc":"2.0","id":7,"me`), Children: []int{42}}
		line, err := r.line()
		if err != nil || bytes.IndexByte(line, '\n') != len(line)-1 {
			t.Fatalf("a handover is not one line (%v)", err)
		}
		got, ok := decodeResume(line)
		if !ok || !bytes.Equal(got.Init, r.Init) || !bytes.Equal(got.Initialized, r.Initialized) || !bytes.Equal(got.Carry, r.Carry) || !slices.Equal(got.Children, r.Children) {
			t.Fatalf("handed over %+v, want %+v", got, r)
		}
		if env := withHandover([]string{"HOME=/x", handoverEnv + "=fd:9"}, "stdin"); !slices.Equal(env, []string{"HOME=/x", handoverEnv + "=stdin"}) {
			t.Fatalf("the environment is %v", env)
		}
	}) {
		return
	}

	if !t.Run("the server says its tools may change, so a client asks again after a move", func(t *testing.T) {
		s := serveStdio(t, &fakeDaemon{catalog: &protocol.Catalog{}})
		m := s.send("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}})
		res, _ := m["result"].(map[string]any)
		caps, _ := res["capabilities"].(map[string]any)
		if tools, _ := caps["tools"].(map[string]any); tools["listChanged"] != true {
			t.Fatalf("capabilities %v do not offer the tools' change", caps)
		}
	}) {
		return
	}

	if !t.Run("a session ends promptly when stopped, whatever its input", func(t *testing.T) {
		inR, inW := io.Pipe()
		t.Cleanup(func() { _ = inW.Close() })
		endsPromptly(t, io.MultiReader(bytes.NewReader(nil), inR))
	}) {
		return
	}
}

// The session follows a daemon that restarts: a call is dialled again on a new connection, what
// was only read is asked again and what was sent is never repeated once the daemon may have had
// it, a daemon that stays down or cannot be used says so, and the catalog of the daemon reached
// is the one answers are framed by.
func TestTheSessionFollowsTheDaemon(t *testing.T) {
	d := found()
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	last := func() *fakeConn { x.mu.Lock(); defer x.mu.Unlock(); return x.conns[len(x.conns)-1] }
	set := func(f func()) { x.mu.Lock(); defer x.mu.Unlock(); f() }
	search := func() *sdk.CallToolResult { return call(t, cs, "mail_search", map[string]any{"query": "x"}) }
	send := func() *sdk.CallToolResult {
		return call(t, cs, "mail_write", map[string]any{"to": "anna@example.org", "send": true})
	}
	// freshConnection ends the daemon's connection and has the next call that dials do so now,
	// so that connection is the one made with the dialer's present settings.
	freshConnection := func() {
		last().end()
		if _, err := r.Catalog(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	writes := func() int { return len(d.sentTo("mail.write")) }

	if !t.Run("a daemon restarted between two calls is dialled again, and the old connection let go", func(t *testing.T) {
		if res := search(); res.IsError {
			t.Fatalf("first call: %s", text(res))
		}
		first := last()
		first.end()
		if res := search(); res.IsError {
			t.Fatalf("after the restart: %s", text(res))
		}
		if x.count() != 2 || !first.closed {
			t.Errorf("dials %d, old closed %v", x.count(), first.closed)
		}
	}) {
		return
	}

	if !t.Run("a daemon gone before its end was seen is dialled again by a send, the catalog and the settings, the send run once", func(t *testing.T) {
		old, dials := last(), x.count()
		old.gone = true
		if res := send(); res.IsError || writes() != 1 || x.count() != dials+1 || !old.closed {
			t.Fatalf("answer %q, mail.write ran %d times, dials %d, old closed %v", text(res), writes(), x.count()-dials, old.closed)
		}
		last().gone = true
		if _, err := r.Catalog(context.Background()); err != nil || x.count() != dials+2 {
			t.Errorf("catalog: %v, dials %d", err, x.count()-dials)
		}
		last().gone = true
		if _, err := r.Settings(context.Background(), protocol.SettingsRequest{Operation: protocol.SettingsGet}); err != nil || x.count() != dials+3 {
			t.Errorf("settings: %v, dials %d", err, x.count()-dials)
		}
	}) {
		return
	}

	if !t.Run("a read that broke half way is asked again on a new connection", func(t *testing.T) {
		set(func() { x.breakOn = "mail.search" })
		freshConnection()
		set(func() { x.breakOn = "" })
		dials := x.count()
		if res := search(); res.IsError || x.count() != dials+1 {
			t.Errorf("answer %q, dials %d", text(res), x.count()-dials)
		}
	}) {
		return
	}

	if !t.Run("a send that broke after the daemon had it is not known, and not sent again", func(t *testing.T) {
		set(func() { x.breakOn = "mail.write" })
		freshConnection()
		set(func() { x.breakOn = "" })
		before := writes()
		res := send()
		if !res.IsError || !strings.Contains(text(res), "not known") || writes() != before+1 {
			t.Errorf("answer %q, mail.write ran %d times", text(res), writes()-before)
		}
		if res := search(); res.IsError {
			t.Errorf("the next call: %s", text(res))
		}
	}) {
		return
	}

	if !t.Run("a send sent again over a connection known gone and broken after it was sent is not known either", func(t *testing.T) {
		last().gone = true
		set(func() { x.breakOn = "mail.write" })
		before := writes()
		if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.write"}, nil); !errors.Is(err, errUnknownOutcome) {
			t.Errorf("run: %v", err)
		}
		set(func() { x.breakOn = "" })
		if writes() != before+1 {
			t.Errorf("mail.write ran %d times", writes()-before)
		}
	}) {
		return
	}

	if !t.Run("a daemon that is not up yet says so, and one this server cannot use says that", func(t *testing.T) {
		last().end()
		set(func() { x.fail = errors.New("no daemon") })
		if res := search(); !res.IsError || !strings.Contains(text(res), "no daemon") {
			t.Errorf("answer %s", text(res))
		}
		set(func() { x.fail = fmt.Errorf("%w: client 0.3.0, daemon 0.2.3", client.ErrMismatch) })
		if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); !errors.Is(err, client.ErrMismatch) {
			t.Errorf("run: %v", err)
		}
		set(func() { x.fail = nil })
		if res := search(); res.IsError {
			t.Errorf("after it came up: %s", text(res))
		}
	}) {
		return
	}

	if !t.Run("a restarted daemon may be a newer one: its catalog is read anew, and answers are framed by it", func(t *testing.T) {
		newer := testCatalog
		newer.Commands = slices.Clone(newer.Commands)
		for i := range newer.Commands {
			if newer.Commands[i].Name == "mail.search" {
				newer.Commands[i].Class = protocol.ClassChange
				newer.Commands[i].Trusted = []string{"id", "subject"}
			}
		}
		d.mu.Lock()
		d.catalog = &newer
		d.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(`{"messages":[{"id":"m1","subject":"Hi"}]}`)}
		}
		d.mu.Unlock()
		last().end()
		if res := search(); !strings.Contains(text(res), `"subject": "Hi"`) {
			t.Errorf("answer %s", text(res))
		}
		// A search is a change now, so one that breaks on the new connection is not asked again.
		set(func() { x.breakOn = "mail.search" })
		freshConnection()
		if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); !errors.Is(err, errUnknownOutcome) {
			t.Errorf("a change asked again after a restart: %v", err)
		}
		if r.redialled() == nil {
			t.Error("the server is not given the new catalog")
		}
	}) {
		return
	}
}

// The move log: each step of a move is written with when and by which process, a log is turned
// over at its limit with the earlier steps kept beside it, and a missing home is never made.
func TestTheMoveLogKeepsTheSteps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.log")
	if !t.Run("a log turns over at its limit and keeps the earlier steps beside it", func(t *testing.T) {
		say := moveLog(path, 2<<10)
		for i := range 60 {
			say(fmt.Sprintf("step %02d %s", i, strings.Repeat("x", 40)))
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() > 2<<10 {
			t.Fatalf("the log is %v (%v), past its limit of 2 KiB", info, err)
		}
		if _, err := os.Stat(path + ".1"); err != nil {
			t.Fatalf("the earlier steps were not kept beside it: %v", err)
		}
		lines := logLines(t, path)
		if last := lines[len(lines)-1]; !strings.Contains(last, "step 59") {
			t.Errorf("the last step is %q", last)
		}
	}) {
		return
	}
	if !t.Run("no log is made where there is no home", func(t *testing.T) {
		missing := filepath.Join(dir, "absent")
		moveLog(filepath.Join(missing, "mcp.log"), 1<<20)("one")
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("the missing home was made: %v", err)
		}
	}) {
		return
	}
}
