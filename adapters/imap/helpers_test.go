// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

// The shared pieces of the scenarios: the fake server and scripted servers, clients on them, hand-fired
// timers and the answers hostile servers give.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/wiretime"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

const structureMessage = "From: bo@example.org\r\nTo: jk@example.org\r\nSubject: minutes\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe minutes.\r\n" +
	"--b\r\nContent-Type: application/pdf; name=minutes.pdf\r\nContent-Disposition: attachment; filename=minutes.pdf\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--b--\r\n"

const encryptedMessage = "From: bo@example.org\r\nTo: jk@example.org\r\nSubject: ...\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=e\r\n\r\n" +
	"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
	"--e\r\nContent-Type: application/octet-stream; name=encrypted.asc\r\n\r\n-----BEGIN PGP MESSAGE-----\r\nx\r\n-----END PGP MESSAGE-----\r\n--e--\r\n"

func outlineOf(t *testing.T, line string) []CalendarPartOutline {
	t.Helper()
	s, ok := fetchItems(mustParse(t, line).values).summary()
	if !ok {
		t.Fatal("no summary")
	}
	return s.CalendarParts
}

// fileOf is whether a summary's BODYSTRUCTURE shows a file, and whether it had one at all.
func fileOf(t *testing.T, line string) (has, structured bool) {
	t.Helper()
	s, ok := fetchItems(mustParse(t, line).values).summary()
	if !ok {
		t.Fatal("no summary")
	}
	return s.HasFile, s.Structured
}

const (
	plainPart     = `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL NIL)`
	signaturePart = `("APPLICATION" "PGP-SIGNATURE" ("NAME" "OpenPGP_signature.asc") NIL "OpenPGP digital signature" "7BIT" 665 NIL` +
		` ("ATTACHMENT" ("FILENAME" "OpenPGP_signature.asc")) NIL NIL)`
	signedTail = ` "SIGNED" ("MICALG" "pgp-sha256" "PROTOCOL" "application/pgp-signature" "BOUNDARY" "s") NIL NIL)`
)

// pauses is a retry.Waits whose timers the test fires by hand, on a clock it moves itself, and
// that keeps what it was told.
type pauses struct {
	waits  *retry.Waits
	timers *handTimers

	mu    sync.Mutex
	now   time.Time
	notes []retry.Note
}

func newPauses() *pauses {
	p := &pauses{timers: &handTimers{}, now: time.Unix(1e9, 0)}
	p.waits = &retry.Waits{
		After:  p.timers.afterFunc,
		Jitter: func(n int64) int64 { return n - 1 },
		Now:    func() time.Time { p.mu.Lock(); defer p.mu.Unlock(); return p.now },
		Noted:  func(n retry.Note) { p.mu.Lock(); p.notes = append(p.notes, n); p.mu.Unlock() },
	}
	return p
}

// runOut moves the clock past tm's wait and fires it.
func (p *pauses) runOut(tm *handTimer) {
	p.mu.Lock()
	p.now = p.now.Add(tm.d)
	p.mu.Unlock()
	tm.fire()
}

func (p *pauses) noted() []retry.Note {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.notes)
}

func (p *pauses) started() int {
	p.timers.mu.Lock()
	defer p.timers.mu.Unlock()
	return len(p.timers.armed)
}

// pausedFor waits for the next timer of d; a call that returns (done closes) first fails the test.
func (p *pauses) pausedFor(t *testing.T, d time.Duration, done <-chan struct{}) *handTimer {
	t.Helper()
	var found *handTimer
	returned := false
	wait.Until(t, fmt.Sprintf("a wait of %v", d), func() bool {
		p.timers.mu.Lock()
		defer p.timers.mu.Unlock()
		for _, tm := range p.timers.armed {
			if tm.d == d && !tm.taken && !tm.isStopped() {
				tm.taken, found = true, tm
				return true
			}
		}
		select {
		case <-done:
			returned = true
			return true
		default:
			return false
		}
	})
	if returned {
		t.Fatalf("the call returned before waiting %v", d)
	}
	return found
}

// pausedConnect connects to s with the pauses p.
func pausedConnect(t *testing.T, s *imapserver.Server, p *pauses) *Client {
	t.Helper()
	tm := defaultTiming()
	tm.waits = p.waits
	c, err := connectWith(bg, endpointOf(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, tm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endClient(t, c) })
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	return c
}

// served is the commands s served whose verb is verb.
func served(s *imapserver.Server, verb string) []string {
	var out []string
	for _, cmd := range s.ServedCommands() {
		if ws := strings.Fields(cmd); len(ws) > 1 && (ws[1] == verb || len(ws) > 2 && ws[1] == "UID" && ws[2] == verb) {
			out = append(out, cmd)
		}
	}
	return out
}

func tagsOf(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		out = append(out, strings.Fields(c)[0])
	}
	return out
}

// deadlineContext is a context whose deadline the test runs out by hand (end).
type deadlineContext struct {
	context.Context
	done  chan struct{}
	once  sync.Once
	ended atomic.Bool
}

func newDeadlineContext() *deadlineContext {
	return &deadlineContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *deadlineContext) end() {
	c.once.Do(func() {
		c.ended.Store(true)
		close(c.done)
	})
}

func (c *deadlineContext) Done() <-chan struct{} { return c.done }

func (c *deadlineContext) Err() error {
	if c.ended.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

// scattered is every other UID up to 40 000: as one set, a line far past 64 kB.
func scattered() []uint32 {
	var out []uint32
	for uid := uint32(1); uid <= 40_000; uid += 2 {
		out = append(out, uid)
	}
	return out
}

func servedWith(s *imapserver.Server, word string) []string {
	var out []string
	for _, c := range s.ServedCommands() {
		if strings.Contains(c, word) {
			out = append(out, c)
		}
	}
	return out
}

func pathsOn(t *testing.T, c *Client) []string {
	t.Helper()
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	return paths
}

type idleResult struct {
	changed bool
	err     error
}

func idleIn(c *Client, ctx context.Context, timeout time.Duration) chan idleResult {
	out := make(chan idleResult, 1)
	go func() {
		changed, err := c.Idle(ctx, timeout)
		out <- idleResult{changed, err}
	}()
	return out
}

// The durations the IDLE tests give, each its own so a test can tell its timers apart; none is
// ever waited out.
const (
	idleTimeout = time.Hour
	silentRead  = 10 * time.Minute
)

// handTimers stands in for the IDLE's timers: none runs until the test fires it.
type handTimers struct {
	mu    sync.Mutex
	armed []*handTimer
}

type handTimer struct {
	d time.Duration
	f func()
	// taken: next has handed it to the test (under handTimers.mu).
	taken bool

	mu            sync.Mutex
	stopped, done bool
}

func (h *handTimers) afterFunc(d time.Duration, f func()) func() bool {
	tm := &handTimer{d: d, f: f}
	h.mu.Lock()
	h.armed = append(h.armed, tm)
	h.mu.Unlock()
	return tm.stop
}

func (tm *handTimer) stop() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	live := !tm.stopped && !tm.done
	tm.stopped = true
	return live
}

func (tm *handTimer) isStopped() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.stopped
}

// fire does the timer's work now, as its time running out would, unless it was stopped.
func (tm *handTimer) fire() {
	tm.mu.Lock()
	live := !tm.stopped && !tm.done
	tm.done = true
	tm.mu.Unlock()
	if live {
		tm.f()
	}
}

// next waits for the next timer of d, in the order they started, that is not stopped.
func (h *handTimers) next(t *testing.T, d time.Duration) *handTimer {
	t.Helper()
	var found *handTimer
	wait.Until(t, fmt.Sprintf("a timer of %v to start", d), func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, tm := range h.armed {
			if tm.d == d && !tm.taken && !tm.isStopped() {
				tm.taken, found = true, tm
				return true
			}
		}
		return false
	})
	return found
}

// handTimed is tm with timers the test fires by hand.
func handTimed(tm timing) (timing, *handTimers) {
	h := &handTimers{}
	tm.afterFunc = h.afterFunc
	return tm, h
}

// handTime gives c, not yet in use by another goroutine, timers the test fires by hand.
func handTime(c *Client) *handTimers {
	h := &handTimers{}
	c.timing.afterFunc = h.afterFunc
	return h
}

// opening is a gate a fake server waits at until the test opens it.
type opening struct {
	ch   chan struct{}
	once sync.Once
}

func newOpening() *opening { return &opening{ch: make(chan struct{})} }

func (o *opening) open() { o.once.Do(func() { close(o.ch) }) }

// signal tells the test, without waiting, that a fake server got somewhere.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// changeThenSilence is a server that idles, says something changed, and never ends the IDLE.
func changeThenSilence(t *testing.T) lineconn.Endpoint {
	return scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "IDLE") {
			return []string{"+ idling", "* 1 EXISTS"}
		}
		if line == "DONE" {
			return nil
		}
		return []string{tag + " OK done"}
	})
}

// wireReader is a server's response as a connection gives it: its lines, then its literal's bytes
// copied out of what was received, as lineconn's reads do.
type wireReader struct {
	lines   [][]byte
	literal []byte
}

func (r *wireReader) ReadLineWithin(int, time.Duration, time.Time) ([]byte, error) {
	line := r.lines[0]
	r.lines = r.lines[1:]
	return line, nil
}

func (r *wireReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	copy(dst, r.literal)
	return nil
}

func inbox(t *testing.T, s *imapserver.Server) *Client {
	t.Helper()
	c := signedIn(t, s)
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	return c
}

func uidsOf(ms []imapserver.Message) []uint32 {
	var out []uint32
	for _, m := range ms {
		out = append(out, m.UID)
	}
	return out
}

func sameUIDs(t *testing.T, what string, got []uint32, err error, want ...uint32) {
	t.Helper()
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%s: got %v, %v; want %v", what, got, err, want)
	}
}

const metadataEntry = "/private/vendor/vendor.example/a"

func text(s string) *string { return &s }

func metadataServer(t *testing.T) (*imapserver.Server, *Client) {
	t.Helper()
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferMetadata(true)
	return s, signedIn(t, s)
}

const openIDConfiguration = "https://auth.example.org/.well-known/openid-configuration"

func bearerServer(t *testing.T) (*imapserver.Server, *Client) {
	return bearerServerSASLIR(t, true)
}

func bearerServerSASLIR(t *testing.T, saslIR bool) (*imapserver.Server, *Client) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AcceptToken("t", "jo")
	s.OfferOAuthBearer(openIDConfiguration)
	s.OfferSASLIR(saslIR)
	return s, connected(t, s)
}

// trickyOAuthBearerChallenges are failure answers as a server's `+` line carries them; the fuzz
// target starts from them.
var trickyOAuthBearerChallenges = []string{
	"",
	"=",
	"AQ==",
	"eyJzdGF0dXMiOiJpbnZhbGlkX3Rva2VuIn0=",
	"eyJzdGF0dXMiOiJpbnZhbGlkX3Rva2VuIn0",
	"eyJzdGF0dXMiOiJpbnZhbGlkX3Rva2VuIn0= trailing",
	"e30=\r\n",
	strings.Repeat("A", 20000),
	"WyJhIiwiYiJd",
}

func checkOAuthBearerChallenge(t *testing.T, text string) {
	failure, ok := oauthBearerFailure(text)
	if !ok {
		if failure != nil {
			t.Fatalf("%q: bytes without ok", text)
		}
		return
	}
	if len(failure) > maxOAuthBearerFailure || !json.Valid(failure) {
		t.Fatalf("%q: kept %d bytes %q", text, len(failure), failure)
	}
}

func mustParse(t *testing.T, s string) response {
	t.Helper()
	r, err := parseResponse([]byte(s))
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return r
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

// literalReader answers one line and fails the test if a literal is read.
type literalReader struct {
	t    *testing.T
	line string
}

func (r literalReader) ReadLineWithin(int, time.Duration, time.Time) ([]byte, error) {
	return []byte(r.line), nil
}

func (r literalReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	r.t.Fatalf("read a literal of %d bytes", len(dst))
	return nil
}

// longHead is an HTML head past the 4096 bytes a summary samples, as a mail template's styles make
// it, with an Outlook-only comment in it.
var longHead = "<!doctype html><html><head><title></title><!--[if mso]><o:PixelsPerInch>96</o:PixelsPerInch><![endif]--><style>" +
	strings.Repeat("p { margin:13px 0; }\r\n", 400) + "</style></head><body>"

func htmlMail(contentType, body string) []byte {
	return []byte("From: a@example.org\r\nTo: b@example.org\r\nSubject: Notice\r\nDate: " + recent + "\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: " + contentType + "\r\n\r\n" + body)
}

// resyncScripted is a scripted server offering capabilities that ends an IDLE with its own tag.
func resyncScripted(t *testing.T, capabilities string, respond func(tag, line string) []string) lineconn.Endpoint {
	t.Helper()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		if c.WriteLine("* OK [CAPABILITY IMAP4rev1 "+capabilities+"] Ready") != nil {
			return
		}
		idleTag := ""
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			if line == "DONE" {
				if c.WriteLine(idleTag+" OK idle done") != nil {
					return
				}
				continue
			}
			tag, _, _ := strings.Cut(line, " ")
			if strings.HasSuffix(line, " IDLE") {
				idleTag = tag
			}
			for _, answer := range respond(tag, line) {
				if c.WriteLine(answer) != nil {
					return
				}
			}
		}
	})
	return lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}
}

func flagsEqual(a, b map[uint32][]string) bool { return maps.EqualFunc(a, b, slices.Equal) }

func vanishedUIDs(r *ResyncChanges) []uint32 {
	var out []uint32
	for _, span := range r.Vanished {
		for u := span[0]; ; u++ {
			out = append(out, u)
			if u == span[1] {
				break
			}
		}
	}
	return out
}

// changedSinceMark selects the Inbox of three messages, runs change, and selects from the mark.
func changedSinceMark(t *testing.T, s *imapserver.Server, known [2]uint32, change func(c *Client)) (FolderStatus, *ResyncChanges) {
	t.Helper()
	for _, subject := range []string{"a", "b", "c"} {
		s.Deliver(message(subject), "INBOX")
	}
	c := signedIn(t, s)
	mark, err := c.Select(bg, "INBOX")
	if err != nil || mark.HighestModSeq == 0 {
		t.Fatalf("mark %+v, %v", mark, err)
	}
	change(c)
	status, changes, err := c.SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: mark.HighestModSeq, Known: &known})
	if err != nil {
		t.Fatal(err)
	}
	return status, changes
}

func seenAndExpunged(t *testing.T) func(c *Client) {
	return func(c *Client) {
		if err := c.SetFlags(bg, []string{`\Seen`}, []uint32{1}, true); err != nil {
			t.Fatal(err)
		}
		if err := c.SetFlags(bg, []string{`\Deleted`}, []uint32{2}, true); err != nil {
			t.Fatal(err)
		}
		if err := c.Expunge(bg, []uint32{2}); err != nil {
			t.Fatal(err)
		}
	}
}

// evenUIDs is 2,4,6,… n of them.
func evenUIDs(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa((i + 1) * 2)
	}
	return strings.Join(parts, ",")
}

// noise is n bytes, each from alphabet or any byte, as the Swift tests' generator makes them.
func noise(r *rand.Rand, alphabet string, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		if r.IntN(2) == 0 {
			out[i] = alphabet[r.IntN(len(alphabet))]
		} else {
			out[i] = byte(r.IntN(256))
		}
	}
	return out
}

const ready = "* OK [CAPABILITY IMAP4rev1] Ready"

var bg = context.Background()

const recent = "Fri, 06 Nov 2026 10:00:00 +0000"

func message(subject string) []byte { return mail(subject, recent, "Hello there") }

func mail(subject, date, body string) []byte {
	return []byte("From: Bo <bo@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: " + date +
		"\r\n\r\n" + body + "\r\n")
}

func utc(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func endpointOf(s *imapserver.Server, sec lineconn.Security) lineconn.Endpoint {
	return lineconn.Endpoint{Host: s.Host(), Port: s.Port(), Security: sec}
}

func secret(s string) model.Secret { return model.NewSecret(s) }

// connected is a client connected to s, logged out at the test's end.
func connected(t *testing.T, s *imapserver.Server) *Client {
	t.Helper()
	c, err := Connect(bg, endpointOf(s, lineconn.PlainLoopbackOnly), lineconn.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endClient(t, c) })
	return c
}

// signedIn is a connected client logged in.
// endClient logs c out at the test's end; after a failure it only closes the connection, as a
// call the test left waiting may keep the turn the logout would wait for.
func endClient(t *testing.T, c *Client) {
	if t.Failed() {
		_ = c.Close()
		return
	}
	c.Logout(bg)
}

func signedIn(t *testing.T, s *imapserver.Server) *Client {
	t.Helper()
	c := connected(t, s)
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	return c
}

func kindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// is is whether err is an Error of kind with text (Swift's IMAPError cases with their text).
func is(err error, kind Kind, text string) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind && e.Text == text
}

func isClosed(err error) bool { return kindOf(err) == KindNet && errors.Is(err, lineconn.ErrClosed) }

// scripted is a server that sends greeting and answers each command line with what respond gives
// for its tag and line. It sees what a client sends but keeps no mailbox.
func scripted(t *testing.T, greeting []string, respond func(tag, line string) []string) lineconn.Endpoint {
	t.Helper()
	if respond == nil {
		respond = func(tag, _ string) []string { return []string{tag + " OK done"} }
	}
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		for _, line := range greeting {
			if c.WriteLine(line) != nil {
				return
			}
		}
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			for _, answer := range respond(tag, line) {
				if c.WriteLine(answer) != nil {
					return
				}
			}
		}
	})
	return lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}
}

// quick is timing for scripted servers: reads that outlast the test's wait, so a client that
// waits for what never comes hangs and fails the test, and no deadline decides an outcome.
func quick() timing {
	t := defaultTiming()
	t.perRead, t.response = 2*wait.Limit, 2*wait.Limit
	return t
}

func scriptedClient(t *testing.T, e lineconn.Endpoint, tm timing) *Client {
	t.Helper()
	c, err := connectWith(bg, e, lineconn.Options{}, tm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endClient(t, c) })
	if err := c.Login(bg, "jk@example.org", secret("secret")); err != nil {
		t.Fatal(err)
	}
	return c
}

func folderBy(folders []Folder, match func(Folder) bool) (Folder, bool) {
	i := slices.IndexFunc(folders, match)
	if i < 0 {
		return Folder{}, false
	}
	return folders[i], true
}

func countServed(s *imapserver.Server, verb string) int {
	n := 0
	for _, c := range s.ServedCommands() {
		if strings.Contains(strings.ToUpper(c), " "+verb) {
			n++
		}
	}
	return n
}

// greetingContext is a deadline the test runs out by hand, telling when the client itself (not
// the dial before it) has begun to watch it.
type greetingContext struct {
	*deadlineContext
	watched atomic.Int32
}

// AfterFunc is what context.AfterFunc calls for this context; a call made from this package's
// code is counted.
func (c *greetingContext) AfterFunc(f func()) func() bool {
	if calledByThisPackage() {
		c.watched.Add(1)
	}
	return context.AfterFunc(c.deadlineContext, f)
}

// calledByThisPackage is whether the context.AfterFunc under way was called by this package.
func calledByThisPackage() bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		f, more := frames.Next()
		if f.Function == "context.AfterFunc" {
			caller, _ := frames.Next()
			return strings.HasPrefix(caller.Function, "github.com/outwright/outwright-engine/adapters/imap.")
		}
		if !more {
			return false
		}
	}
}

// trickySignInAnswers are tagged answers to a LOGIN or AUTHENTICATE.
var trickySignInAnswers = []string{
	"A1 NO [AUTHENTICATIONFAILED] Invalid credentials\r\n", "A1 NO [UNAVAILABLE] Later\r\n",
	"A1 NO [SERVERBUG] Oops\r\n", "A1 NO Bad password secret\r\n", "A1 BAD [CLIENTBUG] What\r\n",
	"A1 NO [expired] old\r\n", "A1 NO [CONTACTADMIN] Call us\r\n", "A1 NO [INUSE] Busy\r\n", "A1 NO [] x\r\n", "A1 NO [AUTHENTICATIONFAILED\r\n", "A1 OK done\r\n",
}

// checkSignInAnswer reads a sign-in's answer from b: whatever the server says, the failure keeps
// none of its words; a BAD is KindBad, and a NO is KindAuthenticationFailed unless its code says
// the server could not take it now (UNAVAILABLE, SERVERBUG) or to wait (INUSE, LIMIT).
func checkSignInAnswer(t *testing.T, b []byte) {
	resp, err := parseResponse(b)
	if err != nil || resp.kind != respStatus || resp.status == statusOK {
		return
	}
	got := signInFailure(&completion{status: resp.status, code: resp.code, hasCode: resp.hasCode, text: clampText(resp.text)})
	var e *Error
	if !errors.As(got, &e) || e.Text != "" || e.Net != nil {
		t.Fatalf("%q: %#v", b, got)
	}
	switch {
	case resp.status == statusBad:
		if e.Kind != KindBad {
			t.Fatalf("%q: a BAD as kind %d", b, e.Kind)
		}
	case e.Code == "UNAVAILABLE" || e.Code == "SERVERBUG" || e.Code == "INUSE" || e.Code == "LIMIT":
		if e.Kind == KindAuthenticationFailed {
			t.Fatalf("%q: a refused credential for code %q", b, e.Code)
		}
	case e.Kind != KindAuthenticationFailed:
		t.Fatalf("%q: code %q as kind %d, not a refused sign-in", b, e.Code, e.Kind)
	}
}

// observed collects the requests to server from here to the test's end.
func observed(t *testing.T, server string) func() []wiretime.Request {
	t.Helper()
	var mu sync.Mutex
	var got []wiretime.Request
	wiretime.SetObserver(func(r wiretime.Request) {
		if r.Server != server {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r)
	})
	t.Cleanup(func() { wiretime.SetObserver(nil) })
	return func() []wiretime.Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]wiretime.Request(nil), got...)
	}
}

func serverOf(s *imapserver.Server) string { return fmt.Sprintf("%s:%d", s.Host(), s.Port()) }

const token = "synthetic-access-token-1"

func tokenServer(t *testing.T, saslIR bool) (*imapserver.Server, *Client) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AcceptToken(token, "")
	s.OfferSASLIR(saslIR)
	return s, connected(t, s)
}

func hasInbox(t *testing.T, c *Client) {
	t.Helper()
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := folderBy(folders, func(f Folder) bool { return f.Path == "INBOX" }); !ok {
		t.Fatalf("no INBOX in %+v", folders)
	}
}

func accepted(attempts []fakes.TokenAttempt) []bool {
	var out []bool
	for _, a := range attempts {
		out = append(out, a.Accepted)
	}
	return out
}
