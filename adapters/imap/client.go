// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/wiretime"
	"github.com/outwright/outwright-engine/model"
)

const (
	// maxCommandTotal is what one command (or one IDLE) may bring in all.
	maxCommandTotal = 128 << 20
	// maxUntagged is the most untagged responses one command collects.
	maxUntagged = 200_000
	fetchChunk  = 100
	storeChunk  = 500
)

// UIDPage is how many uids one command of a sync names (a flag fetch, a check of which are
// left): a caller comparing a folder a page at a time pages by it, so a page is one command.
const UIDPage = storeChunk

// timing is how long to wait: for each piece read, for a whole response, and for each byte of a
// literal on top of that (a 64 MiB message gets 1,024 more seconds).
type timing struct {
	perRead               time.Duration
	response              time.Duration
	literalBytesPerSecond int
	// idleGrace is how long past its timeout an IDLE may take to end (the answer to DONE).
	idleGrace time.Duration
	// commandTotal is maxCommandTotal, lower only in a test, so the cap is reached without
	// sending 128 MiB.
	commandTotal int
	// afterFunc starts the IDLE's timers (its refresh, the poll without IDLE, the waits for an
	// answer after DONE and after a cancel): time.AfterFunc when nil, a hand-fired timer in a test.
	afterFunc func(d time.Duration, f func()) (stop func() bool)
	// waits is the pauses of servers that asked to wait (retry.Shared but in a test).
	waits *retry.Waits
	// fetchChunk and storeChunk are how many UIDs one FETCH, or one STORE, MOVE or SEARCH, names, and maxUntagged
	// the most untagged responses one command collects: zero is the constants, a test sets them small so
	// the limits are crossed with a few messages.
	fetchChunk, storeChunk, maxUntagged int
	// setSlack is what one FETCH of bodies may take beyond its messages' sizes (bodySlackPerSet), and drain the
	// most of a stopped set left to come that is still read (drainBytes).
	setSlack, drain int
	// readLimits are the sizes a response is read within: zero fields are the constants.
	readLimits readLimits
}

// fetchChunkSize, storeChunkSize, untaggedLimit, setSlackBytes and drainBytes are the limits timing holds,
// the constants when a test set none.
func (t timing) fetchChunkSize() int {
	if t.fetchChunk > 0 {
		return t.fetchChunk
	}
	return fetchChunk
}

func (t timing) storeChunkSize() int {
	if t.storeChunk > 0 {
		return t.storeChunk
	}
	return storeChunk
}

func (t timing) untaggedLimit() int {
	if t.maxUntagged > 0 {
		return t.maxUntagged
	}
	return maxUntagged
}

func (t timing) setSlackBytes() int {
	if t.setSlack > 0 {
		return t.setSlack
	}
	return bodySlackPerSet
}

func (t timing) drainBytes() int {
	if t.drain > 0 {
		return t.drain
	}
	return drainBytes
}

// TimeIdlesWith has after start the IDLE's timers (its timeout, its refresh, the poll without
// IDLE, the waits after DONE and after a cancel) in place of time.AfterFunc: a test fires them by
// hand. Called before the client is shared.
func (c *Client) TimeIdlesWith(after func(d time.Duration, f func()) (stop func() bool)) {
	c.timing.afterFunc = after
}

// after runs f once d has passed; stop keeps it from running.
func (c *Client) after(d time.Duration, f func()) (stop func() bool) {
	if c.timing.afterFunc != nil {
		return c.timing.afterFunc(d, f)
	}
	return time.AfterFunc(d, f).Stop
}

func defaultTiming() timing {
	return timing{perRead: 30 * time.Second, response: 120 * time.Second, literalBytesPerSecond: 64 << 10,
		idleGrace: 60 * time.Second, commandTotal: maxCommandTotal, waits: retry.Shared}
}

// Client is an IMAP4rev1 client (RFC 3501) with SPECIAL-USE (6154), MOVE (6851), UIDPLUS (4315),
// IDLE (2177), CONDSTORE and QRESYNC (7162), and where offered NOTIFY (5465), COMPRESS=DEFLATE
// (4978), ESEARCH (4731) and BINARY (3516). Commands take turns on one connection, in the order
// they were called; a ctx that ends while a call waits for its turn ends the call with
// KindCancelled, nothing sent.
//
// Paths are wire paths, as ListFolders gives them; only Create takes a display name. After any
// failure but a NO or BAD from the server (a timeout, a closed connection, a protocol violation)
// the connection is closed and every later call fails with KindNet wrapping lineconn.ErrClosed.
type Client struct {
	conn *lineconn.Conn
	// server is the host and port, as the requests timed are told (wiretime).
	server string
	timing timing
	// turn is held by the call that has the connection; the others wait for it in order.
	turn   turn
	broken atomic.Bool

	// mu guards what is read outside the turn.
	mu        sync.Mutex
	caps      map[string]bool
	enabled   map[string]bool
	namespace *namespaceAnswer
	// notifying is the folders a NOTIFY watches, told what the server told of them since
	// Notified was last asked (extensions.go).
	notifying map[string]bool
	told      map[string]NotifiedStatus

	// compressed: COMPRESS=DEFLATE is on (within the turn only).
	compressed bool

	// pauseName is the name the server's pause is kept under (serverName).
	pauseName string
	// account is the account the connection was made for (retry.WithAccount on Connect's
	// context), named with its server's asks to wait; "" for none.
	account string

	// Within the turn only. ctx is the call's context while it has the turn (nil outside one).
	tagNumber   int
	hasSelected bool
	ctx         context.Context
	// pauseEnded is whether the call ended waiting out the server's pause, nothing in flight.
	pauseEnded bool

	// pauseMu guards pausing, whether the call waits out the server's pause (or ended in it),
	// when a ctx that ends leaves the connection as it is (cutUnlessPausing), and call, which
	// call has the turn, so a cut meant for an earlier one is not made.
	pauseMu sync.Mutex
	pausing bool
	call    uint64

	// idleMu guards the IDLE under way, which a timer or a cancel may end.
	idleMu    sync.Mutex
	idleGen   int
	idleStage idleStage
}

type namespaceAnswer struct{ value *Namespace }

// Connect connects and reads the greeting. For lineconn.StartTLS the server must offer STARTTLS,
// or the connection is closed with KindStartTLSNotOffered before anything else is sent.
func Connect(ctx context.Context, e lineconn.Endpoint, o lineconn.Options) (*Client, error) {
	return connectWith(ctx, e, o, defaultTiming())
}

func connectWith(ctx context.Context, e lineconn.Endpoint, o lineconn.Options, t timing) (*Client, error) {
	name := serverName(e)
	for try := 0; ; try++ {
		if t.waits != nil {
			// A ctx that ends here ends the dial below as it always has.
			_ = t.waits.Wait(ctx, name)
		}
		c, err := dial(ctx, e, o, t, name)
		code, busy := byeAsksToWait(err)
		if t.waits == nil {
			return c, err
		}
		if !busy {
			if err == nil {
				t.waits.Answered(name)
			}
			return c, err
		}
		t.waits.BusyIn(ctx, "imap", name, "greeting", code, 0)
		if try >= retry.Tries {
			t.waits.GaveUp(ctx, "imap", name, "greeting", code)
			return c, err
		}
	}
}

// byeAsksToWait is the code of a greeting that turned the connection away asking to wait
// (* BYE [UNAVAILABLE], RFC 5530); false for any other outcome.
func byeAsksToWait(err error) (string, bool) {
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindNo || !waitCodes[e.Code] {
		return "", false
	}
	return e.Code, true
}

// dial connects once and reads the greeting.
func dial(ctx context.Context, e lineconn.Endpoint, o lineconn.Options, t timing, name string) (*Client, error) {
	if o.Timeout <= 0 {
		o.Timeout = t.perRead
	}
	conn, err := lineconn.Open(ctx, e, o)
	if err != nil {
		return nil, netError(err)
	}
	c := &Client{conn: conn, server: wiretime.Server(e.Host, int(e.Port)), pauseName: name, timing: t, caps: map[string]bool{}, enabled: map[string]bool{},
		account: retry.AccountOf(ctx)}
	// Nothing is sent before the greeting: a ctx that ends while it is awaited closes the
	// connection, so a server that never speaks does not hold the caller for the read timeout.
	gaveUp := context.AfterFunc(ctx, c.closeNow)
	err = c.perform(ctx, func() error { return c.greet(e.Security) })
	if !gaveUp() {
		c.closeNow()
		return nil, &Error{Kind: KindCancelled}
	}
	if err != nil {
		// Refused (STARTTLS not offered, a BYE) or broken: either way nothing more is sent.
		c.closeNow()
		return nil, err
	}
	return c, nil
}

// serverName is the name a server's pause is kept under: its host, lower case without a trailing
// dot, and port.
func serverName(e lineconn.Endpoint) string { return ServerName(e) }

// ServerName is the name e's server is paused and paced under.
func ServerName(e lineconn.Endpoint) string {
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(e.Host), "."), strconv.Itoa(int(e.Port)))
}

// Capabilities is what the server offers now, upper-cased.
func (c *Client) Capabilities() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.caps)
}

// IsGmail is whether the server is Gmail, by its own capability (X-GM-EXT-1).
func (c *Client) IsGmail() bool { return c.has("X-GM-EXT-1") }

func (c *Client) has(capability string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps[capability]
}

// Login signs in with a password. The server's words after a LOGIN may repeat what it was sent:
// a failure never keeps them (signInFailure), and only a refused credential is
// KindAuthenticationFailed.
func (c *Client) Login(ctx context.Context, user string, password model.Secret) error {
	return c.perform(ctx, func() error {
		if c.has("LOGINDISABLED") {
			return &Error{Kind: KindNo, Text: "The server does not allow LOGIN on this connection"}
		}
		done, err := c.execute(word("LOGIN"), str(user), str(password.Reveal()))
		if err != nil {
			return err
		}
		if done.status != statusOK {
			return signInFailure(done)
		}
		if err := c.refreshCapabilities(done.code, done.hasCode); err != nil {
			return err
		}
		return c.enableResync()
	})
}

// Select selects a folder by its wire path.
func (c *Client) Select(ctx context.Context, path string) (FolderStatus, error) {
	status, _, err := c.SelectFrom(ctx, path, nil)
	return status, err
}

// folderStatus is what a SELECT's untagged responses say of the folder; a SELECT without UIDVALIDITY
// is a protocol violation.
func folderStatus(untagged []response) (FolderStatus, error) {
	var s FolderStatus
	hasValidity := false
	for _, r := range untagged {
		switch {
		case r.kind == respData && r.hasNumber && r.keyword == "EXISTS":
			s.Exists = int(r.number)
		case r.kind == respStatus && r.tag == "" && r.status == statusOK && r.hasCode:
			parts := words(r.code)
			if len(parts) < 2 {
				continue
			}
			switch upper(parts[0]) {
			case "UIDVALIDITY":
				if n, ok := decimal(parts[1], 10); ok && n <= 0xffff_ffff {
					s.UIDValidity, hasValidity = uint32(n), true
				}
			case "UIDNEXT":
				if n, ok := decimal(parts[1], 10); ok && n <= 0xffff_ffff {
					s.UIDNext = uint32(n)
				}
			case "HIGHESTMODSEQ":
				s.HighestModSeq, _ = decimal(parts[1], 20)
			case "PERMANENTFLAGS":
				s.PermanentFlags, s.PermanentFlagsSent = permanentFlags(parts[1:]), true
			}
		}
	}
	if !hasValidity {
		return FolderStatus{}, ErrProtocolViolation
	}
	return s, nil
}

// permanentFlags is a PERMANENTFLAGS list's flags, at most maxPermanentFlags of them.
func permanentFlags(parts []string) []string {
	var out []string
	for _, p := range parts {
		p = strings.Trim(p, "()")
		if p == "" {
			continue
		}
		if len(out) == maxPermanentFlags {
			break
		}
		out = append(out, p)
	}
	return out
}

// Logout sends LOGOUT and closes the connection, after the call that has the connection now. It
// waits for its turn whatever ctx says: giving it up would break the turn-taking.
func (c *Client) Logout(_ context.Context) {
	c.logout(false)
}

// LogoutAwaitingClose is Logout that, once LOGOUT is answered, returns only when the server has
// closed the connection (RFC 3501 6.1.3), which is when it has let the session go: work that counts
// the server's sessions counts this one until then. A server that keeps the connection open, or
// keeps sending, holds it for up to afterLogoutResponses reads, each with the usual response time:
// the caller bounds the wait with Close.
func (c *Client) LogoutAwaitingClose(_ context.Context) {
	c.logout(true)
}

func (c *Client) logout(awaitClose bool) {
	c.turn.take(nil)
	defer c.release()
	if !c.broken.Load() {
		if done, err := c.execute(word("LOGOUT")); awaitClose && err == nil && done != nil {
			c.awaitServerClose()
		}
	}
	c.closeNow()
}

// afterLogoutResponses is the most responses read after LOGOUT's answer while waiting for the
// server to close the connection.
const afterLogoutResponses = 16

// awaitServerClose reads until the server closes the connection.
func (c *Client) awaitServerClose() {
	readUntilClosed(c.conn, c.timing)
}

// readUntilClosed reads responses from r until it fails (the server closed the connection, or a
// read ran out its time), at most afterLogoutResponses of them.
func readUntilClosed(r lineReader, t timing) {
	for range afterLogoutResponses {
		if _, _, err := readResponseWith(r, t.perRead, t.response, t.literalBytesPerSecond, t.readLimits); err != nil {
			return
		}
	}
}

// WaitOn has the connection wait out and space by w's pauses in place of retry.Shared; called
// before the connection is used.
func (c *Client) WaitOn(w *retry.Waits) { c.timing.waits = w }

// Close closes the connection at once, without LOGOUT and without waiting for the call that has
// the connection (an IDLE on a server that stopped answering); that call fails.
func (c *Client) Close() error {
	c.closeNow()
	return nil
}

// Broken is whether the connection was let go (closed, cut short, or failed): it serves nothing more.
func (c *Client) Broken() bool { return c.broken.Load() }

// cutUnlessPausing closes the connection for call, whose ctx ended, unless it waits out the
// server's pause (nothing is in flight then, and the call ends by itself: awaitPause) or another
// call has the turn by now.
func (c *Client) cutUnlessPausing(call uint64) {
	c.pauseMu.Lock()
	cut := call == c.call && !c.pausing
	c.pauseMu.Unlock()
	if cut {
		c.closeNow()
	}
}

func (c *Client) closeNow() {
	c.broken.Store(true)
	_ = c.conn.Close()
}

// acquire waits for the turn on the connection; KindCancelled, without the turn, when ctx ends
// before it comes.
func (c *Client) acquire(ctx context.Context) error {
	if !c.turn.take(ctx.Done()) {
		return &Error{Kind: KindCancelled}
	}
	return nil
}

func (c *Client) release() { c.turn.give() }

// waitingForTurn is how many calls wait for the turn now, behind the one that has it.
func (c *Client) waitingForTurn() int { return c.turn.waiting() }

// turn is the connection's turn: one call has it while it uses the connection, and the others
// wait for it in the order they asked.
type turn struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
}

// take takes the turn, waiting in line for it; false, without the turn, when done closes before
// it comes (a nil done never does).
func (t *turn) take(done <-chan struct{}) bool {
	t.mu.Lock()
	if !t.busy {
		t.busy = true
		t.mu.Unlock()
		return true
	}
	select {
	case <-done:
		t.mu.Unlock()
		return false
	default:
	}
	handed := make(chan struct{})
	t.waiters = append(t.waiters, handed)
	t.mu.Unlock()
	select {
	case <-handed:
		return true
	case <-done:
	}
	t.mu.Lock()
	for i, w := range t.waiters {
		if w == handed {
			t.waiters = append(t.waiters[:i], t.waiters[i+1:]...)
			t.mu.Unlock()
			return false
		}
	}
	t.mu.Unlock()
	// The turn was handed over as done closed: it goes on to the next in line.
	t.give()
	return false
}

// give hands the turn to the first in line, or frees it.
func (t *turn) give() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.waiters) == 0 {
		t.busy = false
		return
	}
	next := t.waiters[0]
	t.waiters = t.waiters[1:]
	close(next)
}

func (t *turn) waiting() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiters)
}

func errClosed() error { return &Error{Kind: KindNet, Net: lineconn.ErrClosed} }

// perform runs body alone on the connection; a failure that leaves the connection out of step
// closes it for good.
func (c *Client) perform(ctx context.Context, body func() error) error {
	return c.performOn(ctx, true, body)
}

// performOn is perform; with cut, a ctx that ends while body waits on the server closes the
// connection, so the call returns then (its state is past knowing) with ctx's error. IDLE ends a
// cancel its own way (DONE), keeping the connection, so it runs without cut.
func (c *Client) performOn(ctx context.Context, cut bool, body func() error) error {
	// A call nobody waits for (retry.Paced) takes its place on a server that asked to wait before
	// it takes the connection's turn, so no owner's call queues behind the spacing.
	if retry.IsPaced(ctx) && c.timing.waits != nil && c.timing.waits.Pace(ctx, c.pauseName) != nil {
		return &Error{Kind: KindCancelled}
	}
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.release()
	if c.broken.Load() {
		return errClosed()
	}
	c.ctx, c.pauseEnded = ctx, false
	defer func() { c.ctx = nil }()
	// Ended before anything is sent: the connection is as it was (IDLE answers its own end).
	if err := ctx.Err(); cut && err != nil {
		return err
	}
	c.pauseMu.Lock()
	c.call++
	call := c.call
	c.pausing = false
	c.pauseMu.Unlock()
	if cut {
		stop := context.AfterFunc(ctx, func() { c.cutUnlessPausing(call) })
		defer stop()
	}
	err := body()
	if cut && c.pauseEnded {
		// Ended waiting out the server's pause: nothing was in flight.
		return ctx.Err()
	}
	if cut && err != nil && ctx.Err() != nil {
		c.closeNow()
		return ctx.Err()
	}
	if breaksConnection(err) {
		c.closeNow()
	}
	return err
}

func breaksConnection(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return err != nil
	}
	switch e.Kind {
	case KindNet, KindProtocolViolation, KindCertificate, KindUnknownHost, KindDataBeforeTLS:
		return true
	}
	return false
}
