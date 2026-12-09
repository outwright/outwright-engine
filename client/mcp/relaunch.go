// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client"
)

// The MCP server is a long-lived process its client (an agent) started. When Outwright is
// updated, the executable it was started from is replaced on disk while the process keeps the
// old code. The session watches its executable and, once it was replaced, first tries the new
// one beside itself (off the input, which goes on to the old server meanwhile); once that took
// the handshake and nothing is in flight, it moves to it keeping the client's session: the new
// process is handed the client's handshake, which it replays to its own server (the duplicate
// answer to initialize swallowed), and tells the client its tools changed, so the client reads
// the new build's tools.

// handoverEnv says where a process of the new executable finds the session handed to it: "stdin"
// (the first line of its input) or "fd:<n>" (a socket it inherited). It never holds the session
// itself, which can hold what the client sent (a password, a message), and it is the server's
// own, between two of its processes, never the owner's to set.
const handoverEnv = "OUTWRIGHT_MCP_RESUME"

const (
	// maxLine is the longest line the session holds before passing it on, the SDK's own cap: a
	// line passed on untracked is one the server refuses, so no move is made while one is.
	maxLine = sdk.DefaultMaxLineLength
	// maxCarry is the most input a move carries to the new process; with more read and not yet
	// passed on, the move is held back until it has been.
	maxCarry = 32 << 10
	// maxHandshake is the longest initialize (and initialized) the session keeps to hand over;
	// a client's longer one leaves the session where it is.
	maxHandshake = 64 << 10
	// maxHandover is the longest handover a new process reads.
	maxHandover = 1 << 20
	// handshakeWait is how long a new process may take to answer the replayed initialize.
	handshakeWait = 30 * time.Second
)

const (
	methodInitialize  = "initialize"
	methodInitialized = "notifications/initialized"
	methodToolsChange = "notifications/tools/list_changed"
)

var toolsChanged = []byte(`{"jsonrpc":"2.0","method":"` + methodToolsChange + `"}` + "\n")

// resume is what a new process takes the session over with: the client's initialize request and
// initialized notification, the input read and not yet passed on (a line in part, or a call that
// came during the move), and the children this process started that the new one must reap.
type resume struct {
	Init        []byte `json:"init"`
	Initialized []byte `json:"initialized"`
	Carry       []byte `json:"carry,omitempty"`
	Children    []int  `json:"children,omitempty"`
}

// line is the resume as one line of a handover: JSON, which holds no newline, its bytes in
// base64 once.
func (r resume) line() ([]byte, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// decodeResume reads a resume from its handover line, false when it is not one.
func decodeResume(v []byte) (resume, bool) {
	var r resume
	if json.Unmarshal(bytes.TrimRight(v, "\r\n"), &r) != nil {
		return resume{}, false
	}
	init := classify(r.Init)
	if len(init) != 1 || init[0].method != methodInitialize || !init[0].hasID {
		return resume{}, false
	}
	done := classify(r.Initialized)
	if len(done) != 1 || done[0].method != methodInitialized || done[0].hasID {
		return resume{}, false
	}
	r.Init, r.Initialized = asLine(r.Init), asLine(r.Initialized)
	return r, true
}

// asLine is b ending in exactly one newline, inside it none.
func asLine(b []byte) []byte {
	b = bytes.TrimRight(b, "\r\n")
	return append(bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\n"), nil), []byte("\r"), nil), '\n')
}

// takeResume is the session this process was handed, if any, read from where handoverEnv says
// (in, for "stdin"; a socket it inherited, for "fd:<n>"); the variable is cleared, so no process
// this one starts inherits it. What it read of in that is no session is given back as input to
// serve (a resume with only a carry), so no line of the client's is lost.
func takeResume(in io.Reader) *resume {
	v, ok := os.LookupEnv(handoverEnv)
	if !ok {
		return nil
	}
	_ = os.Unsetenv(handoverEnv)
	var blob []byte
	fromInput := false
	switch {
	case v == "stdin":
		blob, fromInput = readLine(in, maxHandover), true
	case strings.HasPrefix(v, "fd:"):
		if n, err := strconv.Atoi(strings.TrimPrefix(v, "fd:")); err == nil && n > 2 && n < 1<<16 {
			blob = readHandover(n)
		}
	}
	r, ok := decodeResume(blob)
	if !ok {
		if fromInput && len(blob) > 0 {
			return &resume{Carry: blob}
		}
		return nil
	}
	client.Adopt(r.Children)
	return &r
}

// readLine reads one line of r (with its newline) a byte at a time, so nothing after it is
// taken from r.
func readLine(r io.Reader, limit int) []byte {
	var out []byte
	b := make([]byte, 1)
	for len(out) < limit {
		n, err := r.Read(b)
		if n == 1 {
			out = append(out, b[0])
			if b[0] == '\n' {
				return out
			}
		}
		if err != nil {
			return out
		}
	}
	return out
}

// withHandover is env saying where the session is handed over (and no other such value).
func withHandover(env []string, where string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, handoverEnv+"=") {
			out = append(out, e)
		}
	}
	return append(out, handoverEnv+"="+where)
}

// message is what the session needs of one JSON-RPC message.
type message struct {
	method string
	id     string
	hasID  bool
	isErr  bool
}

func (m message) request() bool  { return m.method != "" && m.hasID }
func (m message) response() bool { return m.method == "" && m.hasID }

// classify reads the messages of one line (one, or a batch); what is not JSON-RPC is none.
func classify(line []byte) []message {
	t := bytes.TrimSpace(line)
	if len(t) == 0 {
		return nil
	}
	if t[0] == '[' {
		var batch []json.RawMessage
		if json.Unmarshal(t, &batch) != nil {
			return nil
		}
		var out []message
		for _, raw := range batch {
			if m, ok := one(raw); ok {
				out = append(out, m)
			}
		}
		return out
	}
	if m, ok := one(t); ok {
		return []message{m}
	}
	return nil
}

func one(raw []byte) (message, bool) {
	var m struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return message{}, false
	}
	msg := message{method: m.Method, isErr: len(m.Error) > 0 && string(m.Error) != "null"}
	if len(m.ID) == 0 || string(m.ID) == "null" {
		return msg, true
	}
	var v any
	if json.Unmarshal(m.ID, &v) != nil {
		return message{}, false
	}
	switch v := v.(type) {
	case string:
		msg.id, msg.hasID = "s:"+v, true
	case float64:
		msg.id, msg.hasID = "n:"+strconv.FormatFloat(v, 'g', -1, 64), true
	}
	return msg, true
}

// fileStamp tells one file at a path from another put there; ok is whether the path could be
// read at all.
type fileStamp struct {
	ok   bool
	ino  uint64
	size int64
	mod  int64
}

func fileStampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{ok: true, ino: inode(fi), size: fi.Size(), mod: fi.ModTime().UnixNano()}
}

// stamp is the executable as the paths it is known by see it: the path it was started by (a
// symlink an upgrade may point elsewhere), and the file the system says it runs.
type stamp [2]fileStamp

// differs is whether a path that can be read now holds another file than at base.
func (s stamp) differs(base stamp) bool {
	for i := range s {
		if s[i].ok && base[i].ok && s[i] != base[i] {
			return true
		}
	}
	return false
}

// successor is the new process a session moved to while this one stays, passing the client's
// input to it and its output to the client.
type successor struct {
	in   io.WriteCloser
	out  io.Reader
	wait func()
	kill func()
}

// switcher is how a session watches its executable and moves to a new one.
type switcher struct {
	// interval is how long the session waits for input before it looks again.
	interval time.Duration
	// settle is how long a new file must stay the same before the session tries it.
	settle time.Duration
	// retry is the wait after a first failed try, doubled after each one up to retryCap; a new
	// file is given up after tries failed tries, until another file is put there.
	retry, retryCap time.Duration
	tries           int
	now             func() time.Time
	stat            func() (stamp, error)
	// prepare starts the new executable with the handshake, off the input, and answers once it
	// took it (ready, to commit) or an error, when it could not start, took too long or refused.
	prepare func(ctx context.Context, handshake resume) (any, error)
	// commit moves to the prepared executable with the whole session: it does not return when
	// this process became the new one (exec), answers a successor when the new one runs beside
	// it, and an error when it failed (an exec refused, a handover that does not fit), this
	// process serving on and the failure counted as a failed try.
	commit func(ctx context.Context, ready any, r resume) (*successor, error)
	// abort lets a prepared executable go unused.
	abort func(ready any)
	// children are the processes this one started that a new one must reap.
	children func() []int
	// maxLine, when set, takes the place of the SDK's cap (for a test).
	maxLine int
	// onPrepared, when set, runs once a try that took the handshake is kept for the move (for a
	// test, which must not send its call before then).
	onPrepared func()
	// after, when set, takes the place of the timer of the session's wait for input on a reader
	// (for a test, which fires each look at the executable by hand).
	after func(time.Duration) <-chan time.Time
	// onWait, onTry, onTryDone and onHeldByAnswer, when set, run as the session begins a wait for
	// input, starts a try of a new file, has a try's outcome, and finds an answer still being
	// written to the client when it would move (for a test, which takes its order from them).
	onWait, onTry, onTryDone, onHeldByAnswer func()
	// exe is the path the session watches, named when it starts watching.
	exe string
	// say, when set, is told each step of a move in a line for the owner (the error output, which
	// the agent's client keeps in its log); nil says nothing.
	say func(line string)
}

// tell says one step of a move, when the switcher says anything.
func (s *session) tell(format string, args ...any) {
	if s.sw != nil && s.sw.say != nil {
		s.sw.say(fmt.Sprintf("outwright mcp: "+format, args...))
	}
}

// ownSwitcher watches this process's own executable: the path it was started by, which it
// becomes, and the file the system runs (no other path, nothing else).
func ownSwitcher() *switcher {
	exe, err := os.Executable()
	if err != nil {
		exe = ""
	}
	started := sameFileOr(startedAs(), exe)
	if started == "" {
		return nil
	}
	sw := newSwitcher(started)
	sw.exe = started
	sw.stat = func() (stamp, error) {
		st := stamp{fileStampOf(started), fileStampOf(exe)}
		if !st[0].ok && !st[1].ok {
			return st, os.ErrNotExist
		}
		return st, nil
	}
	return sw
}

// sameFileOr is started when it names the file the system runs (exe), else exe: a path that
// named another file at the start is never the one the process becomes.
func sameFileOr(started, exe string) string {
	if started == "" || exe == "" {
		return cmp.Or(exe, started)
	}
	a, errA := os.Stat(started)
	b, errB := os.Stat(exe)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return exe
	}
	return started
}

// startedAs is the path this process was started by, a symlink left as it is.
func startedAs() string {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return ""
	}
	p := os.Args[0]
	if !strings.ContainsRune(p, '/') && !strings.ContainsRune(p, os.PathSeparator) {
		found, err := exec.LookPath(p)
		if err != nil {
			return ""
		}
		p = found
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	return abs
}

// confirm waits for a new process's first line, which is the tools' change once it took the
// session; the reader given back still holds that line, for the client.
func confirm(ctx context.Context, out io.Reader, wait time.Duration) (io.Reader, error) {
	br := bufio.NewReader(out)
	type read struct {
		line []byte
		err  error
	}
	got := make(chan read, 1)
	go func() {
		line, err := br.ReadBytes('\n')
		got <- read{line, err}
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case r := <-got:
		m := classify(r.line)
		if r.err != nil || len(m) != 1 || m[0].method != methodToolsChange {
			return nil, errors.New("mcp: the new server did not take the session")
		}
		return io.MultiReader(bytes.NewReader(r.line), br), nil
	case <-t.C:
		return nil, errors.New("mcp: the new server did not answer in time")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// prepared is a try of a new file: under way, or done with what commit takes or its failure.
type prepared struct {
	st    stamp
	done  bool
	ready any
	err   error
}

// session sits between the client and the server, passing lines both ways and keeping what a
// move to a new process needs: the handshake, and what is in flight.
type session struct {
	ctx     context.Context
	sw      *switcher
	maxLine int
	out     io.Writer
	cancel  context.CancelFunc
	outMu   sync.Mutex

	mu          sync.Mutex
	toServer    io.WriteCloser
	pending     map[string]bool // the client's requests the server has not answered
	asked       map[string]bool // the server's requests the client has not answered
	init        []byte
	initialized []byte
	swallow     string // the replayed initialize, whose answer the client already had
	swallowing  bool
	initDone    chan struct{}
	failed      error
	proxied     bool
	next        *successor
	childDone   chan struct{}
	prep        *prepared

	// Only the input loop reads these: the executable as the session started, the new file seen
	// and since when, and the failed tries of that file.
	base     *stamp
	seen     *stamp
	seenAt   time.Time
	failures int
	// gaveUp is whether the session said it gave up on the file it tried.
	gaveUp  bool
	retryAt time.Time
}

// run is the session over in and out with the server mk makes, taking over res when given,
// moving to a new executable as sw says (nil: never).
func run(ctx context.Context, mk func(context.Context) (*sdk.Server, error), in io.Reader, out io.Writer, res *resume, sw *switcher) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv, err := mk(ctx)
	if err != nil {
		return err
	}
	sIn, toSrv := io.Pipe()
	fromSrv, sOut := io.Pipe()
	srvDone := make(chan error, 1)
	go func() {
		err := srv.Run(ctx, &sdk.IOTransport{Reader: sIn, Writer: sOut})
		_ = sOut.Close()
		_ = sIn.Close()
		srvDone <- err
	}()
	s := &session{ctx: ctx, sw: sw, maxLine: maxLine, out: out, cancel: cancel, toServer: toSrv, pending: map[string]bool{}, asked: map[string]bool{},
		initDone: make(chan struct{}), childDone: make(chan struct{})}
	if sw != nil && sw.maxLine > 0 {
		s.maxLine = sw.maxLine
	}
	s.watchFrom()
	pumped := make(chan struct{})
	go func() { s.pump(fromSrv, true); close(pumped) }()
	finish := func(err error) error {
		s.dropPrepared()
		s.mu.Lock()
		w, proxied, next := s.toServer, s.proxied, s.next
		s.mu.Unlock()
		_ = w.Close()
		if proxied {
			_ = toSrv.Close()
			<-s.childDone
			next.wait()
		}
		cancel()
		<-srvDone
		<-pumped
		return err
	}
	var buf []byte
	if res != nil {
		if len(res.Init) > 0 {
			if err := s.replay(ctx, *res); err != nil {
				return finish(err)
			}
		}
		buf = append(buf, res.Carry...)
	}
	src := sourceFor(ctx, in)
	if rs, ok := src.(*readerSource); ok && sw != nil {
		rs.after = sw.after
	}
	passing := false // in a line too long to hold, passed on as it comes
	for {
		if err := s.failure(); err != nil {
			return finish(err)
		}
		if ctx.Err() != nil {
			return finish(ctx.Err())
		}
		if sw != nil && sw.onWait != nil {
			sw.onWait()
		}
		b, rerr := src.next(s.interval())
		buf = append(buf, b...)
		for len(buf) > 0 {
			i := bytes.IndexByte(buf, '\n')
			if passing {
				end := len(buf)
				if i >= 0 {
					end, passing = i+1, false
				}
				if err := s.pass(buf[:end]); err != nil {
					return finish(err)
				}
				buf = buf[end:]
				continue
			}
			if i < 0 {
				break
			}
			line := buf[:i+1]
			msgs := classify(line)
			if s.anyRequest(msgs) && s.trySwitch(buf) {
				buf = nil
				break
			}
			if err := s.fromClient(line, msgs); err != nil {
				return finish(err)
			}
			buf = buf[i+1:]
		}
		if len(buf) > s.maxLine {
			if err := s.pass(buf); err != nil {
				return finish(err)
			}
			buf, passing = nil, true
		}
		buf = append([]byte(nil), buf...)
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				rerr = nil
			}
			return finish(rerr)
		}
		// A line split between two servers would reach neither whole: no move while passing.
		if len(b) == 0 && !passing && s.trySwitch(buf) {
			buf = nil
		}
	}
}

func (s *session) interval() time.Duration {
	if s.sw == nil || s.sw.interval <= 0 {
		return 2 * time.Second
	}
	return s.sw.interval
}

func (s *session) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *session) anyRequest(msgs []message) bool {
	for _, m := range msgs {
		if m.request() {
			return true
		}
	}
	return false
}

// replay hands the server the client's handshake again: initialize, its answer swallowed, then
// initialized.
func (s *session) replay(ctx context.Context, r resume) error {
	init := classify(r.Init)
	if len(init) != 1 || !init[0].request() || init[0].method != methodInitialize {
		return errors.New("mcp: the session handed over has no initialize")
	}
	s.mu.Lock()
	s.swallow, s.swallowing = init[0].id, true
	s.mu.Unlock()
	if err := s.fromClient(r.Init, init); err != nil {
		return err
	}
	t := time.NewTimer(handshakeWait)
	defer t.Stop()
	select {
	case <-s.initDone:
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return errors.New("mcp: the server did not answer the handshake")
	}
	if err := s.failure(); err != nil {
		return err
	}
	return s.fromClient(r.Initialized, classify(r.Initialized))
}

// fromClient passes one line of the client's to the server, keeping track of it.
func (s *session) fromClient(line []byte, msgs []message) error {
	s.mu.Lock()
	if !s.proxied {
		for _, m := range msgs {
			switch {
			case m.request():
				s.pending[m.id] = true
				if m.method == methodInitialize && len(msgs) == 1 && len(line) <= maxHandshake {
					s.init = bytes.Clone(line)
				}
			case m.method == methodInitialized && len(msgs) == 1 && len(line) <= maxHandshake:
				s.initialized = bytes.Clone(line)
			case m.response():
				delete(s.asked, m.id)
			}
		}
	}
	w := s.toServer
	s.mu.Unlock()
	_, err := w.Write(line)
	return err
}

// pass gives the server input as it is, untracked.
func (s *session) pass(b []byte) error {
	s.mu.Lock()
	w := s.toServer
	s.mu.Unlock()
	_, err := w.Write(b)
	return err
}

// pump passes the output of a server to the client line by line; own is this process's server.
func (s *session) pump(r io.Reader, own bool) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			s.toClient(line, own)
		}
		if err != nil {
			return
		}
	}
}

func (s *session) toClient(line []byte, own bool) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if !own {
		_, _ = s.out.Write(line)
		return
	}
	msgs := classify(line)
	s.mu.Lock()
	if s.proxied {
		s.mu.Unlock()
		return
	}
	if len(msgs) == 1 && s.swallowing && msgs[0].response() && msgs[0].id == s.swallow {
		s.swallowing = false
		delete(s.pending, msgs[0].id)
		if msgs[0].isErr {
			s.failed = errors.New("mcp: the server refused the handshake handed over")
			s.mu.Unlock()
			close(s.initDone)
			s.cancel()
			return
		}
		s.mu.Unlock()
		close(s.initDone)
		_, _ = s.out.Write(toolsChanged)
		return
	}
	for _, m := range msgs {
		if m.request() {
			s.asked[m.id] = true
		}
	}
	s.mu.Unlock()
	_, _ = s.out.Write(line)
	// Only once the answer is out is its call no longer in flight.
	s.mu.Lock()
	for _, m := range msgs {
		if m.response() {
			delete(s.pending, m.id)
		}
	}
	s.mu.Unlock()
}

// handshake is the client's handshake, once it is done.
func (s *session) handshake() (resume, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.init == nil || s.initialized == nil || s.swallowing {
		return resume{}, false
	}
	return resume{Init: s.init, Initialized: s.initialized}, true
}

// quiet is whether the session may move: the handshake done and nothing in flight either way.
func (s *session) quiet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.proxied && s.init != nil && s.initialized != nil && !s.swallowing &&
		len(s.pending) == 0 && len(s.asked) == 0
}

// watchFrom notes the executable as the session starts.
func (s *session) watchFrom() {
	if s.sw == nil {
		return
	}
	st, err := s.sw.stat()
	if err != nil {
		s.tell("cannot read the executable %s to watch it: %v", s.sw.exe, err)
		return
	}
	s.base = &st
	s.tell("watching the executable %s (file %d) for a new build", s.sw.exe, st[1].ino)
}

// replaced is the new file when the executable on disk is another than the session started
// from and has stayed the same for settle. A file missing (an update in progress) or failing to
// stat is not a replacement yet.
func (s *session) replaced() (stamp, bool) {
	st, err := s.sw.stat()
	if err != nil {
		s.seen = nil
		return stamp{}, false
	}
	if s.base == nil {
		s.base = &st
		return stamp{}, false
	}
	for i := range st {
		if st[i].ok && !s.base[i].ok {
			s.base[i] = st[i] // a path readable only now
		}
	}
	if !st.differs(*s.base) {
		s.seen = nil
		return stamp{}, false
	}
	now := s.sw.now()
	if s.seen == nil || *s.seen != st {
		s.seen, s.seenAt = &st, now
		s.failures, s.retryAt = 0, time.Time{}
		s.tell("the executable was replaced on disk (file %d, was %d); trying the new one once it stays the same",
			st[1].ino, s.base[1].ino)
	}
	return st, now.Sub(s.seenAt) >= s.sw.settle
}

// dropPrepared lets a try go, and its executable with it: here when the try is done, else by
// the try itself when it ends.
func (s *session) dropPrepared() {
	s.mu.Lock()
	p := s.prep
	s.prep = nil
	var ready any
	if p != nil && p.done {
		ready = p.ready
	}
	s.mu.Unlock()
	if ready != nil && s.sw.abort != nil {
		s.sw.abort(ready)
	}
}

// failedTry counts a failed try of the new file and puts the next one off, doubling the wait.
func (s *session) failedTry() {
	s.failures++
	wait := s.sw.retry
	for i := 1; i < s.failures && wait < s.sw.retryCap; i++ {
		wait *= 2
	}
	s.retryAt = s.sw.now().Add(min(wait, max(s.sw.retryCap, s.sw.retry)))
}

// trySwitch moves the session to the new executable when it was replaced, a try of it took
// the handshake and nothing is in flight, carrying the input not yet passed on; true when the
// input now goes to a successor (a process that became the new one does not come back). The try
// runs off the input; a failed one leaves the session as it was, to try again later.
func (s *session) trySwitch(carry []byte) bool {
	if s.sw == nil || s.ctx.Err() != nil {
		return false
	}
	st, ok := s.replaced()
	if !ok {
		if s.seen == nil {
			s.dropPrepared()
		}
		return false
	}
	s.mu.Lock()
	p := s.prep
	s.mu.Unlock()
	if p == nil || p.st != st {
		s.dropPrepared()
		s.startTry(st)
		return false
	}
	s.mu.Lock()
	done, ready, err := p.done, p.ready, p.err
	s.mu.Unlock()
	if !done {
		return false
	}
	if err != nil {
		s.mu.Lock()
		s.prep = nil
		s.mu.Unlock()
		s.failedTry()
		s.tell("a try of the new executable failed (%d of %d): %v", s.failures, max(s.sw.tries, 1), err)
		return false
	}
	if len(carry) > maxCarry {
		return false
	}
	// An answer still being written to the client (toClient holds outMu until it is counted out)
	// is waited for: the client may have it already and have sent this input after it (#241).
	if !s.outMu.TryLock() {
		if s.sw.onHeldByAnswer != nil {
			s.sw.onHeldByAnswer()
		}
		s.outMu.Lock()
	}
	if !s.quiet() {
		s.outMu.Unlock()
		return false
	}
	hs, _ := s.handshake()
	r := resume{Init: hs.Init, Initialized: hs.Initialized, Carry: bytes.Clone(carry)}
	if s.sw.children != nil {
		r.Children = s.sw.children()
	}
	s.tell("the new executable took the handshake; moving the session to it")
	next, err := s.sw.commit(s.ctx, ready, r)
	if err != nil || next == nil {
		s.outMu.Unlock()
		s.dropPrepared()
		s.failedTry()
		s.tell("moving to the new executable failed (%d of %d): %v", s.failures, max(s.sw.tries, 1), err)
		return false
	}
	s.mu.Lock()
	s.prep = nil
	s.proxied, s.next = true, next
	old := s.toServer
	s.toServer = next.in
	s.mu.Unlock()
	s.outMu.Unlock()
	_ = old.Close()
	go func() { s.pump(next.out, false); close(s.childDone) }()
	if len(carry) > 0 {
		_, _ = next.in.Write(carry)
	}
	return true
}

// startTry starts a try of the new file st off the input, when one is due.
func (s *session) startTry(st stamp) {
	if s.failures >= max(s.sw.tries, 1) {
		if !s.gaveUp {
			s.gaveUp = true
			s.tell("gave up on the new executable after %d failed tries; another file put there is tried again", s.failures)
		}
		return
	}
	s.gaveUp = false
	if s.sw.now().Before(s.retryAt) {
		return
	}
	hs, ok := s.handshake()
	if !ok {
		return
	}
	p := &prepared{st: st}
	s.mu.Lock()
	s.prep = p
	s.mu.Unlock()
	if s.sw.onTry != nil {
		s.sw.onTry()
	}
	go func() {
		ready, err := s.sw.prepare(s.ctx, hs)
		s.mu.Lock()
		p.done, p.ready, p.err = true, ready, err
		dropped := s.prep != p
		s.mu.Unlock()
		if s.sw.onTryDone != nil {
			s.sw.onTryDone()
		}
		if dropped && err == nil && ready != nil && s.sw.abort != nil {
			s.sw.abort(ready)
		}
		if !dropped && err == nil && ready != nil && s.sw.onPrepared != nil {
			s.sw.onPrepared()
		}
	}()
}

// source is the client's input, read so that a wait for it can end with nothing read.
type source interface {
	// next waits up to d for input: what was read, nothing when d passed, io.EOF at the end.
	next(d time.Duration) ([]byte, error)
}

type chunk struct {
	b   []byte
	err error
}

// readerSource reads any reader on a goroutine of its own; a wait ends as well when its context
// does, so a stopped session ends at once.
type readerSource struct {
	ch   chan chunk
	done <-chan struct{}
	// after, when set, takes the place of the wait's timer (switcher.after).
	after func(time.Duration) <-chan time.Time
}

func newReaderSource(ctx context.Context, r io.Reader) *readerSource {
	s := &readerSource{ch: make(chan chunk), done: ctx.Done()}
	go func() {
		for {
			buf := make([]byte, 64<<10)
			n, err := r.Read(buf)
			select {
			case s.ch <- chunk{buf[:n], err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return s
}

func (s *readerSource) next(d time.Duration) ([]byte, error) {
	var passed <-chan time.Time
	if s.after != nil {
		passed = s.after(d)
	} else {
		t := time.NewTimer(d)
		defer t.Stop()
		passed = t.C
	}
	select {
	case c := <-s.ch:
		return c.b, c.err
	case <-passed:
		return nil, nil
	case <-s.done:
		return nil, nil
	}
}
