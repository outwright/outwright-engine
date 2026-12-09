// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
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

func TestAReplacedExecutableTakesTheSessionOver(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read", "mail.search")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	initID := c.id
	if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_read"}) {
		t.Fatalf("the old build offers %v", got)
	}
	exe.set(newBuild, nil)
	r := g.moved()
	if !bytes.Equal(r.Init, c.init) || !bytes.Equal(r.Initialized, c.done) {
		t.Fatalf("handed over %q and %q, want the client's initialize and initialized", r.Init, r.Initialized)
	}
	c.await("the tools' change", isToolsChange)
	if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_read", "mail_search"}) {
		t.Fatalf("after the move the tools are %v, want the new build's", got)
	}
	id, line := c.callLine("mail_search")
	c.write(line)
	c.await("the call", answerTo(id))
	if !ran(newD, "mail.search") {
		t.Fatal("the new build did not run the call")
	}
	if n := c.answers(initID); n != 1 {
		t.Fatalf("the client was answered initialize %d times, want once", n)
	}
}

func TestACallInFlightHoldsTheMove(t *testing.T) {
	release := make(chan struct{})
	oldD := &fakeDaemon{catalog: catalogOf("about", "mail.read"), answer: func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "mail.read" {
			<-release
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done."}
	}}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	id := c.request("tools/call", map[string]any{"name": "mail_read", "arguments": map[string]any{"id": "m1"}})
	wait.Until(t, "the call to reach the old server", func() bool { return ran(oldD, "mail.read") })
	exe.set(newBuild, nil)
	// The new file is tried and ready; a look with the call in flight still does not move.
	g.look()
	wait.Recv(t, "the try of the new executable", g.ready)
	g.looked()
	if len(g.committed) > 0 {
		t.Fatal("moved with a call in flight")
	}
	close(release)
	m := c.await("the call in flight", answerTo(id))
	if _, ok := m["result"]; !ok {
		t.Fatalf("the call in flight was answered %v", m)
	}
	g.moved()
	c.await("the tools' change", isToolsChange)
}

func TestAPartlyReadLineIsCarriedToTheNewServer(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	newD := &fakeDaemon{catalog: catalogOf("about")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	id, line := c.callLine("about")
	half := len(line) / 2
	c.write(line[:half])
	c.taken()
	exe.set(newBuild, nil)
	r := g.moved()
	if !bytes.Equal(r.Carry, line[:half]) {
		t.Fatalf("carried %q, want the line read so far %q", r.Carry, line[:half])
	}
	c.await("the tools' change", isToolsChange)
	c.write(line[half:])
	c.await("the call", answerTo(id))
	if ran(oldD, "about") || !ran(newD, "about") {
		t.Fatal("the call was not run by the new build")
	}
}

func TestACallDuringTheMoveIsAnsweredByTheNewServer(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	// No look while idle: only a call makes the session look at its executable.
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	exe.set(newBuild, nil)
	// The first call starts a try of the new file and is answered by the old server meanwhile.
	first, line := c.callLine("about")
	c.write(line)
	c.await("the first call", answerTo(first))
	tried(t, g)
	wait.Recv(t, "the try of the new executable", g.ready)
	id, line := c.callLine("mail_read")
	c.write(line)
	r := received(t, g)
	if !bytes.HasPrefix(r.Carry, line) {
		t.Fatalf("carried %q, want the call", r.Carry)
	}
	c.await("the call", answerTo(id))
	if ran(oldD, "mail.read") || !ran(newD, "mail.read") {
		t.Fatal("the call was not run by the new build")
	}
	c.await("the tools' change", isToolsChange)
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

// #241: a call the client sends as soon as it has the answer to the one before finds nothing in
// flight, and moves the session, however late the session is in counting that answer out.
func TestACallSentAsTheAnswerArrivesMovesTheSession(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	release := make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	c := startSessionOut(t, oldD, g.switcher(exe), func(w io.Writer) io.Writer {
		return &heldOut{w: w, id: 2, release: release}
	})
	c.handshake()
	exe.set(newBuild, nil)
	first, line := c.callLine("about")
	if first != 2 {
		t.Fatalf("the first call is %d, the held answer is to 2", first)
	}
	c.write(line)
	c.await("the first call", answerTo(first))
	tried(t, g)
	wait.Recv(t, "the try of the new executable", g.ready)
	id, line := c.callLine("mail_read")
	c.write(line)
	// The session waits for the answer still being written before it moves.
	wait.Recv(t, "the session to find the answer still being written", g.heldByAnswer)
	letGo()
	received(t, g)
	c.await("the call", answerTo(id))
	if ran(oldD, "mail.read") || !ran(newD, "mail.read") {
		t.Fatal("the call was not run by the new build")
	}
}

func TestAnUnchangedOrMissingExecutableStaysPut(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, &fakeDaemon{catalog: catalogOf("about")})
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	stayed(t, g)
	exe.set(stamp{}, fs.ErrNotExist)
	stayed(t, g)
	id, line := c.callLine("about")
	c.write(line)
	c.await("the call", answerTo(id))
	exe.set(oldBuild, nil)
	stayed(t, g)
	if !ran(oldD, "about") {
		t.Fatal("the old server did not answer")
	}
}

func tried(t *testing.T, g *rig) {
	t.Helper()
	wait.Recv(t, "a try of the new executable", g.tried)
}

func TestAFailedStartKeepsTheOldServer(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	newD := &fakeDaemon{catalog: catalogOf("about", "mail.read")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, newD)
	g.failing(true)
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	exe.set(newBuild, nil)
	g.lookUntil("a try of the new executable", func() bool { return g.starts.Load() >= 1 })
	id, line := c.callLine("about")
	c.write(line)
	c.await("the call", answerTo(id))
	if !ran(oldD, "about") {
		t.Fatal("the old server did not go on serving")
	}
	g.lookUntil("a try again later", func() bool { return g.starts.Load() >= 2 })
	g.failing(false)
	g.lookUntil("the tools' change", func() bool { return c.saw(isToolsChange) })
	if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_read"}) {
		t.Fatalf("after the retry the tools are %v", got)
	}
}

func TestANewExecutableThatHangsDoesNotHoldTheClient(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, &fakeDaemon{catalog: catalogOf("about")})
	g.hang = make(chan struct{})
	defer close(g.hang)
	c := startSession(t, oldD, g.switcher(exe))
	c.handshake()
	exe.set(newBuild, nil)
	g.look()
	tried(t, g)
	// The try hangs until the test ends: a call held by it is never answered.
	id, line := c.callLine("about")
	c.write(line)
	c.await("the call while the new executable hangs", answerTo(id))
	if !ran(oldD, "about") {
		t.Fatal("the old server did not answer")
	}
}

func TestANewExecutableIsGivenUpAfterSoManyTries(t *testing.T) {
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, &fakeDaemon{catalog: catalogOf("about")})
	g.failing(true)
	sw := g.switcher(exe)
	sw.tries = 3
	c := startSession(t, &fakeDaemon{catalog: catalogOf("about")}, sw)
	c.handshake()
	exe.set(newBuild, nil)
	g.lookUntil("three failed tries", func() bool { return g.outcomes.Load() >= 3 })
	// The look after the third outcome counts it; the one after that would start a fourth try.
	g.looked()
	g.looked()
	if n := g.starts.Load(); n != 3 {
		t.Fatalf("the new executable was tried %d times, want 3", n)
	}
	// Another new file is tried afresh.
	exe.set(stamp{{ok: true, ino: 3, size: 130, mod: 3}}, nil)
	g.lookUntil("a try of another new file", func() bool { return g.starts.Load() == 4 })
}

func TestNoMoveWhileALineTooLongIsPassedOn(t *testing.T) {
	oldD := &fakeDaemon{catalog: catalogOf("about")}
	exe := &fakeExe{st: oldBuild}
	g := newRig(t, &fakeDaemon{catalog: catalogOf("about")})
	sw := g.switcher(exe)
	sw.maxLine = 1 << 10
	c := startSession(t, oldD, sw)
	c.handshake()
	c.id++
	id := c.id
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": "about", "arguments": map[string]any{}, "_meta": map[string]any{"pad": strings.Repeat("a", 4<<10)}}})
	c.write(b[:3<<10])
	c.taken()
	exe.set(newBuild, nil)
	stayed(t, g)
	c.write(append(b[3<<10:], '\n'))
	c.await("the long call", answerTo(id))
	if !ran(oldD, "about") {
		t.Fatal("the long call did not reach the old server whole")
	}
	g.moved()
}

func TestAHandshakeTheNewServerRefusesEndsIt(t *testing.T) {
	d := &fakeDaemon{catalog: catalogOf("about")}
	ctx := wait.Context(t)
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	var out bytes.Buffer
	res := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":"not an object"}` + "\n"),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")}
	err := run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, d, passThrough(*d.catalog)) },
		inR, &out, &res, nil)
	if err == nil {
		t.Fatal("a refused handshake was taken")
	}
	if out.Len() != 0 {
		t.Fatalf("the client was sent %q", out.String())
	}
}

func TestTheServerSaysItsToolsMayChange(t *testing.T) {
	s := serveStdio(t, &fakeDaemon{catalog: &protocol.Catalog{}})
	m := s.send("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "1"}})
	res, _ := m["result"].(map[string]any)
	caps, _ := res["capabilities"].(map[string]any)
	tools, _ := caps["tools"].(map[string]any)
	if tools["listChanged"] != true {
		t.Fatalf("capabilities %v do not offer the tools' change", caps)
	}
}

func TestASessionIsHandedOverWhole(t *testing.T) {
	r := resume{Init: []byte(`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{}}` + "\n"),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"), Carry: []byte(`{"jsonrpc":"2.0","id":7,"me`),
		Children: []int{42}}
	line, err := r.line()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(line, '\n') != len(line)-1 {
		t.Fatal("a handover is not one line")
	}
	got, ok := decodeResume(line)
	if !ok || !bytes.Equal(got.Init, r.Init) || !bytes.Equal(got.Initialized, r.Initialized) || !bytes.Equal(got.Carry, r.Carry) ||
		!slices.Equal(got.Children, r.Children) {
		t.Fatalf("handed over %+v, want %+v", got, r)
	}
	env := withHandover([]string{"HOME=/x", handoverEnv + "=fd:9"}, "stdin")
	if !slices.Equal(env, []string{"HOME=/x", handoverEnv + "=stdin"}) {
		t.Fatalf("the environment is %v", env)
	}
}

// classifySeeds are FuzzClassify's seeds, run as unit cases by TestClassifySeeds.
func classifySeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	add([]byte(`[{"id":"x"},{"method":"m"},1]`))
	add([]byte(`{"id":{"a":1},"error":null}`))
}

func TestClassifySeeds(t *testing.T) {
	classifySeeds(t, func(b []byte) { checkClassify(t, b) })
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

func TestDecodeResumeSeeds(t *testing.T) {
	decodeResumeSeeds(t, func(v []byte) { checkDecodeResume(t, v) })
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
