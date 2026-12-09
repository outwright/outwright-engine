// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/fakes"
)

// readCommand reads one command, its literals read in; longest is raised to its longest line
// (literals not counted). A synchronizing literal is answered with a continuation through out.
func readCommand(c *fakes.Conn, out *outbox, longest *int) ([]byte, bool) {
	line, err := c.ReadLine()
	if err != nil {
		return nil, false
	}
	var command []byte
	for range 64 {
		*longest = max(*longest, len(line))
		command = append(command, line...)
		length, synchronizing, ok := literalAtEnd(line)
		if !ok {
			return command, true
		}
		if synchronizing {
			out.send(wireLine("+ Ready for literal data"))
		}
		data, err := c.ReadFull(length)
		if err != nil {
			return nil, false
		}
		next, err := c.ReadLine()
		if err != nil {
			return nil, false
		}
		command = append(command, "\r\n"...)
		command = append(command, data...)
		line = next
	}
	return nil, false
}

// literalAtEnd reads a `{n}` or `{n+}` closing a line: its length and whether it synchronizes.
func literalAtEnd(line string) (int, bool, bool) {
	if !strings.HasSuffix(line, "}") {
		return 0, false, false
	}
	open := strings.LastIndexByte(line, '{')
	if open < 0 {
		return 0, false, false
	}
	digits := line[open+1 : len(line)-1]
	plus := strings.HasSuffix(digits, "+")
	digits = strings.TrimSuffix(digits, "+")
	length, err := strconv.Atoi(digits)
	if err != nil || length < 0 || length > 64<<20 {
		return 0, false, false
	}
	return length, !plus, true
}

func wireLine(text string) []byte { return []byte(text + "\r\n") }

// key is a folder's name as the fake keeps it: INBOX in any case is INBOX.
func key(path string) string {
	if strings.EqualFold(path, "INBOX") {
		return "INBOX"
	}
	return path
}

func quoted(text string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`) + `"`
}

func literalItem(name string, data []byte) []byte {
	out := []byte(name + " {" + strconv.Itoa(len(data)) + "}\r\n")
	return append(out, data...)
}

// split is a message's header block (with its blank line) and the text after it.
func split(data []byte) ([]byte, []byte) {
	for i := range data {
		if bytes.HasPrefix(data[i:], []byte("\r\n\r\n")) {
			return data[:i+4], data[i+4:]
		}
		if bytes.HasPrefix(data[i:], []byte("\n\n")) {
			return data[:i+2], data[i+2:]
		}
	}
	return data, nil
}

// matched is a message a set names, with its sequence number.
type matched struct {
	position int
	message  stored
}

// matching is the messages a sequence set (`1:3,7`, `5:*`) names.
func matching(set string, f *folder, byUID bool) []matched {
	var highest uint32
	if byUID {
		if n := len(f.messages); n > 0 {
			highest = f.messages[n-1].uid
		}
	} else {
		highest = uint32(len(f.messages))
	}
	type span struct{ low, high uint32 }
	var spans []span
	for _, part := range strings.FieldsFunc(set, func(r rune) bool { return r == ',' }) {
		ends := strings.FieldsFunc(part, func(r rune) bool { return r == ':' })
		var values []uint32
		valid := true
		for _, end := range ends {
			if end == "*" {
				values = append(values, highest)
				continue
			}
			n, err := strconv.ParseUint(end, 10, 32)
			if err != nil {
				valid = false
				break
			}
			values = append(values, uint32(n))
		}
		if !valid || len(values) == 0 {
			continue
		}
		first, last := values[0], values[len(values)-1]
		spans = append(spans, span{min(first, last), max(first, last)})
	}
	var out []matched
	for i, m := range f.messages {
		number := uint32(i + 1)
		if byUID {
			number = m.uid
		}
		for _, s := range spans {
			if number >= s.low && number <= s.high {
				out = append(out, matched{i + 1, m})
				break
			}
		}
	}
	return out
}

var months = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}

func internalDate(t time.Time) string {
	return t.UTC().Format("02-Jan-2006 15:04:05") + " +0000"
}

// day is the start of a `6-Nov-2026` day in UTC.
func day(text string) (time.Time, bool) {
	parts := strings.Split(text, "-")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	d, err1 := strconv.Atoi(parts[0])
	y, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	for i, m := range months {
		if strings.EqualFold(m, parts[1]) {
			return time.Date(y, time.Month(i+1), d, 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

// tokenKind is what a token of a command line is.
type tokenKind int

const (
	atomToken tokenKind = iota
	stringToken
	listToken
)

// token is the fake's reading of a piece of a command line: an atom, a string or a list.
type token struct {
	kind tokenKind
	atom string
	data []byte
	list []token
}

// text is an atom's or a string's text; ok is false for a list.
func (t token) text() (string, bool) {
	switch t.kind {
	case atomToken:
		return t.atom, true
	case stringToken:
		return string(t.data), true
	default:
		return "", false
	}
}

// textOr is the token's text, or "" for a list.
func (t token) textOr() string {
	s, _ := t.text()
	return s
}

func parseTokens(b []byte) ([]token, bool) {
	r := tokenReader{bytes: b}
	return r.tokens(0)
}

type tokenReader struct {
	bytes    []byte
	position int
}

func (r *tokenReader) tokens(depth int) ([]token, bool) {
	if depth >= 16 {
		return nil, false
	}
	var out []token
	for r.position < len(r.bytes) {
		switch r.bytes[r.position] {
		case ' ':
			r.position++
		case ')':
			r.position++
			return out, depth > 0
		case '(':
			r.position++
			inner, ok := r.tokens(depth + 1)
			if !ok {
				return nil, false
			}
			out = append(out, token{kind: listToken, list: inner})
		case '"':
			out = append(out, token{kind: stringToken, data: r.quoted()})
		case '{':
			data, ok := r.literal()
			if !ok {
				return nil, false
			}
			out = append(out, token{kind: stringToken, data: data})
		default:
			out = append(out, token{kind: atomToken, atom: r.atom()})
		}
	}
	return out, depth == 0
}

func (r *tokenReader) quoted() []byte {
	r.position++
	var text []byte
	for r.position < len(r.bytes) && r.bytes[r.position] != '"' {
		if r.bytes[r.position] == '\\' && r.position+1 < len(r.bytes) {
			r.position++
		}
		text = append(text, r.bytes[r.position])
		r.position++
	}
	r.position++
	return text
}

func (r *tokenReader) literal() ([]byte, bool) {
	rel := bytes.IndexByte(r.bytes[r.position:], '}')
	if rel < 0 {
		return nil, false
	}
	closing := r.position + rel
	length, err := strconv.Atoi(strings.ReplaceAll(string(r.bytes[r.position+1:closing]), "+", ""))
	if err != nil || length < 0 || closing+3+length > len(r.bytes) {
		return nil, false
	}
	begin := closing + 3
	r.position = begin + length
	return r.bytes[begin:r.position], true
}

func (r *tokenReader) atom() string {
	begin := r.position
	brackets := 0
	for r.position < len(r.bytes) {
		current := r.bytes[r.position]
		if current == '[' {
			brackets++
		}
		if current == ']' {
			brackets--
		}
		ends := current == ' ' || current == '(' || current == ')'
		if brackets == 0 && ends {
			break
		}
		r.position++
	}
	return string(r.bytes[begin:r.position])
}

// outbox sends a connection's bytes in order from a goroutine of its own, so the server never
// waits on a client to read (as the Swift fake's sends are queued).
type outbox struct {
	conn *fakes.Conn
	// sent counts the bytes written, every connection's together (Server.Sent).
	sent    *atomic.Int64
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []piece
	writing bool
	closing bool
	// closed closes with closing, for a hold to stop waiting.
	closed    chan struct{}
	closeOnce sync.Once
	done      chan struct{}
}

// piece is what an outbox sends next: bytes, or a hold (gate) the bytes after it wait at.
type piece struct {
	b    []byte
	gate <-chan struct{}
	// held counts the hold in and out of the server's Held.
	held func(delta int)
}

func newOutbox(c *fakes.Conn, sent *atomic.Int64) *outbox {
	o := &outbox{conn: c, sent: sent, closed: make(chan struct{}), done: make(chan struct{})}
	o.cond = sync.NewCond(&o.mu)
	go o.run()
	return o
}

// send queues bytes; after close they are dropped.
func (o *outbox) send(b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		return
	}
	o.queue = append(o.queue, piece{b: b})
	o.cond.Broadcast()
}

// hold makes what is sent after it wait until gate closes; held counts it as held meanwhile. A
// close ends the hold and drops what waits behind it.
func (o *outbox) hold(gate <-chan struct{}, held func(delta int)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		return
	}
	o.queue = append(o.queue, piece{gate: gate, held: held})
	o.cond.Broadcast()
}

// close sends what is queued, then closes the connection.
func (o *outbox) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closing = true
	o.closeOnce.Do(func() { close(o.closed) })
	o.cond.Broadcast()
}

// flush waits until everything queued is written.
func (o *outbox) flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for (len(o.queue) > 0 || o.writing) && !o.closing {
		o.cond.Wait()
	}
}

// wait closes the outbox and waits for its goroutine to end.
func (o *outbox) wait() {
	o.close()
	<-o.done
}

// waitAt waits at the hold p until its gate opens or the outbox closes; a close drops what waits.
func (o *outbox) waitAt(p piece) {
	p.held(1)
	select {
	case <-p.gate:
	case <-o.closed:
	}
	p.held(-1)
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		o.queue = nil
	}
	o.writing = false
	o.cond.Broadcast()
}

func (o *outbox) run() {
	defer close(o.done)
	failed := false
	for {
		o.mu.Lock()
		for len(o.queue) == 0 && !o.closing {
			o.cond.Wait()
		}
		if len(o.queue) == 0 {
			o.mu.Unlock()
			_ = o.conn.Close()
			return
		}
		p := o.queue[0]
		o.queue = o.queue[1:]
		o.writing = true
		o.mu.Unlock()
		if p.gate != nil {
			o.waitAt(p)
			continue
		}
		b := p.b
		if !failed && o.conn.Write(b) != nil {
			failed = true
		}
		if !failed {
			o.sent.Add(int64(len(b)))
		}
		o.mu.Lock()
		o.writing = false
		o.cond.Broadcast()
		o.mu.Unlock()
	}
}
