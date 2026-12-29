// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/wiretime"
)

// Writing commands and reading what comes back.

type argKind byte

const (
	// argWord is protocol text we wrote ourselves: atoms, sets, lists of flags.
	argWord argKind = iota
	// argString is a string from the caller: quoted when it is 7-bit, else a literal.
	argString
	argLiteral
)

type argument struct {
	kind argKind
	text string
	data []byte
}

func word(s string) argument { return argument{kind: argWord, text: s} }
func str(s string) argument  { return argument{kind: argString, text: s} }

// mailbox is a folder's wire path, sent as it is (a literal if it is not 7-bit).
func mailbox(path string) argument { return str(path) }
func literal(b []byte) argument    { return argument{kind: argLiteral, data: b} }

// wire is the argument on the wire: inline text, or a literal that needs the server's `+` first.
// CR, LF and NUL never reach the wire from anything but a literal.
func (a argument) wire() (text string, lit []byte, isLiteral bool) {
	switch a.kind {
	case argWord:
		return lineconn.Clean(a.text), nil, false
	case argString:
		t := lineconn.Clean(a.text)
		if isASCII(t) {
			return quoted(t), nil, false
		}
		return "", []byte(t), true
	}
	return "", a.data, true
}

// completion is how a command ended, with the untagged responses it brought.
type completion struct {
	status   statusKind
	code     string
	hasCode  bool
	text     string
	untagged []response
	// verb is the verb of the command it ends (verbOf), which a refusal names.
	verb string
}

func (c *Client) nextTag() string {
	c.tagNumber = (c.tagNumber + 1) % 100_000_000
	return fmt.Sprintf("A%04d", c.tagNumber)
}

// pieces is the command in pieces: each but the last ends with a literal's {n} and CR LF, and
// the next starts with that literal's bytes.
func pieces(tag string, args []argument) [][]byte {
	var out [][]byte
	line := []byte(tag)
	for _, a := range args {
		line = append(line, ' ')
		text, lit, isLiteral := a.wire()
		if !isLiteral {
			line = append(line, text...)
			continue
		}
		line = append(line, "{"+strconv.Itoa(len(lit))+"}\r\n"...)
		out = append(out, line)
		line = slices.Clone(lit)
	}
	return append(out, append(line, '\r', '\n'))
}

// collected is what one command has brought back so far, and how many bytes that took.
type collected struct {
	untagged []response
	bytes    int
	// challenge is the text of the last continuation request read.
	challenge string
}

// execute runs a command and returns how it ended, NO and BAD included. A NO asking to wait
// (askedToWait) is waited out and the command sent again, up to retry.Tries times, until another
// answer or the call's end; past that the server's NO is the caller's. Each send is timed
// (wiretime).
func (c *Client) execute(args ...argument) (*completion, error) {
	for try := 0; ; try++ {
		if err := c.awaitPause(); err != nil {
			return nil, err
		}
		done, err := c.executeOnce(args...)
		if err != nil || !c.askedToWait(done, args) {
			return done, err
		}
		if try >= retry.Tries {
			code, _ := waitCode(done)
			c.timing.waits.GaveUp(c.noteContext(), "imap", c.pauseName, commandName(args), code)
			return done, err
		}
	}
}

func (c *Client) executeOnce(args ...argument) (done *completion, err error) {
	defer c.timed(args, time.Now(), &done, &err)
	tag := c.nextTag()
	var col collected
	ps := pieces(tag, args)
	for i, p := range ps {
		if err := c.write(p); err != nil {
			return nil, err
		}
		done, err := c.responses(tag, i < len(ps)-1, &col)
		if err != nil || done != nil {
			return done, err
		}
	}
	return nil, ErrProtocolViolation
}

// timed tells wiretime of the command args, sent from started: by its verb alone, failed unless
// the server answered OK. The completion is marked with the verb.
func (c *Client) timed(args []argument, started time.Time, done **completion, err *error) {
	if *done != nil {
		(*done).verb = verbOf(args)
	}
	if !wiretime.On() {
		return
	}
	wiretime.Observe(wiretime.Request{Protocol: "imap", Op: verbOf(args), Server: c.server, Started: started,
		Took: time.Since(started), Failed: *err != nil || *done == nil || (*done).status != statusOK})
}

// verbOf is a command's verb: its first word, and the second after UID (UID FETCH), whether the
// command gives them as one argument or two.
func verbOf(args []argument) string {
	var words []string
	for _, a := range args {
		if a.kind != argWord || len(words) >= 2 {
			break
		}
		words = append(words, strings.Fields(a.text)...)
	}
	if len(words) == 0 {
		return "OTHER"
	}
	verb := wiretime.Verb(words[0])
	if verb == "UID" && len(words) > 1 {
		return verb + " " + wiretime.Verb(words[1])
	}
	return verb
}

// waitCodes are the response codes of a NO that asks to wait (RFC 5530): the server did not run
// the command and will later. Any other code (OVERQUOTA, ALERT, CONTACTADMIN, SERVERBUG) refuses.
var waitCodes = map[string]bool{"UNAVAILABLE": true, "LIMIT": true, "INUSE": true}

// waitCode is the code of a NO that asks to wait; false for any other completion.
func waitCode(done *completion) (string, bool) {
	if done == nil || done.status != statusNo {
		return "", false
	}
	code := responseCode(done.code, done.hasCode)
	return code, waitCodes[code]
}

// askedToWait tells the server's pause how done ended: true when it asked to wait, the pause
// then set. Outside a call (no context: a LOGOUT) nothing is waited for.
func (c *Client) askedToWait(done *completion, args []argument) bool {
	if c.ctx == nil || c.timing.waits == nil || done == nil {
		return false
	}
	code, ok := waitCode(done)
	if !ok {
		c.timing.waits.Answered(c.pauseName)
		return false
	}
	c.timing.waits.BusyIn(c.noteContext(), "imap", c.pauseName, commandName(args), code, 0)
	return true
}

// noteContext is the call's context naming the connection's account, for a note of its server's
// ask to wait.
func (c *Client) noteContext() context.Context {
	if retry.AccountOf(c.ctx) != "" || c.account == "" {
		return c.ctx
	}
	return retry.WithAccount(c.ctx, c.account)
}

// awaitPause waits out the server's pause before a command is sent; KindCancelled, nothing sent,
// when the call's context ends first.
func (c *Client) awaitPause() error {
	if c.ctx == nil || c.timing.waits == nil {
		return nil
	}
	c.pauseMu.Lock()
	c.pausing = true
	c.pauseMu.Unlock()
	waited := c.timing.waits.Wait(c.ctx, c.pauseName)
	// The ctx is read under the lock that cutUnlessPausing reads pausing under: a ctx that ended
	// while pausing was set (so the connection was not cut) ends the call here, nothing sent.
	// One that ended keeps pausing set for the rest of the call, so a cut that comes late is not
	// made either.
	c.pauseMu.Lock()
	ended := waited != nil || c.ctx.Err() != nil
	c.pausing = ended
	c.pauseMu.Unlock()
	if ended {
		c.pauseEnded = true
		return &Error{Kind: KindCancelled}
	}
	return nil
}

// commandName is a command's verb for the log, without its arguments: FETCH, or UID FETCH.
func commandName(args []argument) string {
	if len(args) == 0 || args[0].kind != argWord {
		return ""
	}
	ws := words(lineconn.Clean(args[0].text))
	switch {
	case len(ws) == 0:
		return ""
	case upper(ws[0]) == "UID" && len(ws) > 1:
		return "UID " + upper(ws[1])
	}
	return upper(ws[0])
}

// streamLimit bounds what one streamed command reads: its untagged answers' bytes on the wire and
// their number.
type streamLimit struct {
	bytes, answers int
}

// errCut is a streamed command ended by its caller before the server ended it: the connection is
// closed, the rest of the answer unread.
var errCut = errors.New("imap: the command was cut short")

// executeEach runs a command as execute does, handing each untagged response to each as it
// arrives, with its size on the wire, instead of collecting it: an answer of many large literals (a
// set of bodies) is never held whole. Past limit it is a protocol violation; when each says cut,
// the connection is closed and errCut returned. A continuation is a protocol violation (no piece
// of such a command waits for one).
func (c *Client) executeEach(each func(r response, n int) (cut bool), limit streamLimit, args ...argument) (*completion, error) {
	for try := 0; ; try++ {
		if err := c.awaitPause(); err != nil {
			return nil, err
		}
		done, handed, err := c.executeEachOnce(each, limit, args...)
		// Once an answer was handed over, the command is not sent again: its error is returned.
		if err != nil || handed || !c.askedToWait(done, args) || try >= retry.Tries {
			return done, err
		}
	}
}

// executeEachOnce is executeEach sent once; handed is whether each was given an answer.
func (c *Client) executeEachOnce(each func(r response, n int) (cut bool), limit streamLimit, args ...argument) (done *completion, handed bool, err error) {
	defer c.timed(args, time.Now(), &done, &err)
	tag := c.nextTag()
	for _, p := range pieces(tag, args) {
		if err := c.write(p); err != nil {
			return nil, false, err
		}
	}
	read := 0
	for answered := 0; ; answered++ {
		if answered > min(limit.answers, maxStreamed) {
			return nil, handed, ErrProtocolViolation
		}
		r, n, err := c.read(0)
		if err != nil {
			return nil, handed, err
		}
		if read = saturatingAdd(read, n); read > limit.bytes {
			return nil, handed, ErrProtocolViolation
		}
		switch {
		case r.kind == respStatus && r.tag == tag:
			return &completion{status: r.status, code: r.code, hasCode: r.hasCode, text: clampText(r.text)}, handed, nil
		case r.kind == respStatus && r.tag != "", r.kind == respContinuation:
			return nil, handed, ErrProtocolViolation
		}
		handed = true
		if each(r, n) {
			c.closeNow()
			return nil, handed, errCut
		}
	}
}

// maxStreamed bounds the untagged answers one streamed command reads: a server that answers
// without end is cut off.
const maxStreamed = 100_000

// run runs a command and fails on NO and BAD.
func (c *Client) run(args ...argument) (*completion, error) {
	done, err := c.execute(args...)
	if err != nil {
		return nil, err
	}
	if done.status != statusOK {
		return nil, failure(done)
	}
	return done, nil
}

// responses reads until the command tagged tag ends, collecting untagged responses, at most
// commandTotal bytes of them. With continuation, a `+` also ends the wait, and nil is returned.
func (c *Client) responses(tag string, continuation bool, col *collected) (*completion, error) {
	for {
		r, n, err := c.read(0)
		if err != nil {
			return nil, err
		}
		col.bytes = saturatingAdd(col.bytes, n)
		if col.bytes > c.timing.commandTotal {
			return nil, ErrProtocolViolation
		}
		switch {
		case r.kind == respContinuation && continuation:
			col.challenge = r.text
			return nil, nil
		case r.kind == respStatus && r.tag == tag:
			return &completion{status: r.status, code: r.code, hasCode: r.hasCode, text: clampText(r.text), untagged: col.untagged}, nil
		case r.kind == respStatus && r.tag != "", r.kind == respContinuation:
			return nil, ErrProtocolViolation
		}
		if len(col.untagged) >= c.timing.untaggedLimit() {
			return nil, ErrProtocolViolation
		}
		col.untagged = append(col.untagged, r)
	}
}

func (c *Client) write(b []byte) error {
	if err := c.conn.Write(b); err != nil {
		return netError(err)
	}
	return nil
}

// read reads one response with its literals within budget (the response time when zero) plus
// time for its literals, and its size on the wire. A long wait (IDLE) waits as long for each
// piece; anything else gives up on a silent server after the per-read time.
func (c *Client) read(budget time.Duration) (response, int, error) {
	perRead := c.timing.perRead
	if budget > 0 {
		perRead = max(budget, perRead)
	} else {
		budget = c.timing.response
	}
	r, n, err := readResponseWith(c.conn, perRead, budget, c.timing.literalBytesPerSecond, c.timing.readLimits)
	if err != nil {
		return response{}, 0, err
	}
	c.observe(r)
	return r, n, nil
}

// observe takes the capabilities a response announces, and what NOTIFY tells.
func (c *Client) observe(r response) {
	c.noteNotification(r)
	var found map[string]bool
	switch {
	case r.kind == respData && !r.hasNumber && r.keyword == "CAPABILITY":
		found = map[string]bool{}
		for _, v := range r.values {
			if t, ok := v.text(); ok {
				found[upper(t)] = true
			}
		}
	case r.kind == respStatus && r.hasCode:
		found = capabilitiesFromCode(r.code)
	}
	if found != nil {
		c.mu.Lock()
		c.caps = found
		c.mu.Unlock()
	}
}

func capabilitiesFromCode(code string) map[string]bool {
	ws := words(code)
	if len(ws) == 0 || upper(ws[0]) != "CAPABILITY" {
		return nil
	}
	out := map[string]bool{}
	for _, w := range ws[1:] {
		out[upper(w)] = true
	}
	return out
}

// refreshCapabilities takes capabilities from a [CAPABILITY ...] code (already seen by observe),
// or asks.
func (c *Client) refreshCapabilities(code string, hasCode bool) error {
	if hasCode && capabilitiesFromCode(code) != nil {
		return nil
	}
	_, err := c.run(word("CAPABILITY"))
	return err
}

func (c *Client) greet(security lineconn.Security) error {
	r, _, err := c.read(0)
	if err != nil {
		return err
	}
	if r.kind != respStatus || r.tag != "" {
		return ErrProtocolViolation
	}
	switch r.status {
	case statusOK:
	case statusPreauth:
		// Already signed in: STARTTLS is no longer allowed, so a required one cannot happen.
		if security == lineconn.StartTLS {
			return &Error{Kind: KindStartTLSNotOffered}
		}
	case statusBye:
		return &Error{Kind: KindNo, Text: clampText(r.text), Code: responseCode(r.code, r.hasCode)}
	default:
		return ErrProtocolViolation
	}
	if err := c.refreshCapabilities(r.code, r.hasCode); err != nil {
		return err
	}
	if security != lineconn.StartTLS {
		return nil
	}
	if !c.has("STARTTLS") {
		return &Error{Kind: KindStartTLSNotOffered}
	}
	if _, err := c.run(word("STARTTLS")); err != nil {
		return err
	}
	if err := c.conn.StartTLS(); err != nil {
		return netError(err)
	}
	c.mu.Lock()
	c.caps = map[string]bool{}
	c.mu.Unlock()
	return c.refreshCapabilities("", false)
}

// search runs UID SEARCH with keys: the UIDs found, sorted, each once. Where the server offers
// ESEARCH the answer comes as ranges (esearch).
func (c *Client) search(keys ...argument) ([]uint32, error) {
	if c.has("ESEARCH") {
		return c.esearch(keys...)
	}
	done, err := c.run(append([]argument{word("UID SEARCH")}, keys...)...)
	if err != nil {
		return nil, err
	}
	found := map[uint32]bool{}
	for _, r := range done.untagged {
		if r.kind != respData || r.hasNumber || r.keyword != "SEARCH" {
			continue
		}
		for _, v := range r.values {
			if n, ok := v.number(); ok {
				found[n] = true
			}
		}
	}
	return sortedUIDs(found), nil
}

func saturatingAdd(a, b int) int {
	if s := a + b; s >= a {
		return s
	}
	return int(^uint(0) >> 1)
}
