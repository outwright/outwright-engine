// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package managesieve

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

const (
	// maxLine bounds one line of an answer.
	maxLine = 64 << 10
	// maxLiteral bounds one literal (a script) in an answer, and a script sent.
	maxLiteral = 1 << 20
	// maxDataLines bounds the lines before an answer's OK, NO or BYE (a LISTSCRIPTS).
	maxDataLines = 10000
	// maxResponse bounds the bytes of one answer, lines and literals together.
	maxResponse = 4 << 20
	// maxText bounds the human text kept from an OK, NO or BYE.
	maxText = 1024
	// defaultWait is the wait for each piece of a literal when Options has no timeout.
	defaultWait = 30 * time.Second
)

var (
	// ErrNoStartTLS is a server that does not offer the STARTTLS the endpoint requires: nothing
	// was sent, no credential among it.
	ErrNoStartTLS = errors.New("managesieve: the server does not offer STARTTLS")
	// ErrAuth is a sign-in the server refused.
	ErrAuth = errors.New("managesieve: the server refused the sign-in")
	// errProtocol is an answer that is not ManageSieve.
	errProtocol = errors.New("managesieve: a malformed answer")
	// errTooLarge is a script over maxLiteral.
	errTooLarge = errors.New("managesieve: a script too large")
)

// Refused is a command the server answered NO: Code is its response code (NONEXISTENT, ACTIVE,
// QUOTA/MAXSIZE, TRYLATER…), upper case, "" for none; Text its message, cleaned and bounded.
type Refused struct{ Code, Text string }

func (r *Refused) Error() string {
	if r.Code == "" {
		return "managesieve: refused: " + r.Text
	}
	return "managesieve: refused (" + r.Code + "): " + r.Text
}

// Capabilities are what the server announced last (after STARTTLS, the list it sent then):
// its SASL mechanisms (upper case), its Sieve extensions, and whether it offers STARTTLS.
type Capabilities struct {
	SASL, Sieve []string
	StartTLS    bool
}

// Script is one of the user's scripts.
type Script struct {
	Name   string
	Active bool
}

// Client is a ManageSieve session. Its commands take turns; an ended ctx closes the connection.
type Client struct {
	mu   sync.Mutex
	conn *lineconn.Conn
	r    timed
	caps Capabilities
}

// timed reads literals with the connection's wait for each piece.
type timed struct {
	*lineconn.Conn
	wait time.Duration
}

func (t timed) ReadFullWithin(dst []byte, _ time.Duration, deadline time.Time) error {
	return t.Conn.ReadFullWithin(dst, t.wait, deadline)
}

// Connect opens a session: the greeting's capabilities, then STARTTLS when the endpoint asks for
// it (ErrNoStartTLS when the server does not offer it) and the capabilities sent after it.
func Connect(ctx context.Context, e lineconn.Endpoint, o lineconn.Options) (*Client, error) {
	conn, err := lineconn.Open(ctx, e, o)
	if err != nil {
		return nil, err
	}
	wait := o.Timeout
	if wait <= 0 {
		wait = defaultWait
	}
	c := &Client{conn: conn, r: timed{Conn: conn, wait: wait}}
	gaveUp := context.AfterFunc(ctx, func() { _ = conn.Close() })
	err = c.open(e)
	if !gaveUp() {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) open(e lineconn.Endpoint) error {
	if err := c.readCapabilities(); err != nil {
		return err
	}
	if e.Security != lineconn.StartTLS {
		return nil
	}
	if !c.caps.StartTLS {
		return ErrNoStartTLS
	}
	if _, err := c.exchange([]byte("STARTTLS\r\n")); err != nil {
		return err
	}
	if err := c.conn.StartTLS(); err != nil {
		return err
	}
	return c.readCapabilities()
}

func (c *Client) readCapabilities() error {
	resp, err := readResponse(c.r)
	if err != nil {
		return err
	}
	if err := resp.err(); err != nil {
		return err
	}
	caps := Capabilities{}
	for _, line := range resp.data {
		if len(line) == 0 || line[0].kind != stringToken {
			continue
		}
		value := ""
		if len(line) > 1 && line[1].kind == stringToken {
			value = line[1].s
		}
		switch strings.ToUpper(line[0].s) {
		case "SASL":
			caps.SASL = strings.Fields(strings.ToUpper(value))
		case "SIEVE":
			caps.Sieve = strings.Fields(value)
		case "STARTTLS":
			caps.StartTLS = true
		}
	}
	c.caps = caps
	return nil
}

// Capabilities are the server's last announced capabilities.
func (c *Client) Capabilities() Capabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps
}

// AuthenticatePlain signs in with SASL PLAIN (RFC 4616) as an initial response.
func (c *Client) AuthenticatePlain(ctx context.Context, user string, password model.Secret) error {
	p := password.Reveal()
	if p == "" || strings.ContainsRune(user, 0) || strings.ContainsRune(p, 0) {
		return ErrAuth
	}
	initial := base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + p))
	return c.authenticate(ctx, "PLAIN", initial, `"*"`)
}

// AuthenticateXOAuth2 signs in with an OAuth access token by SASL XOAUTH2.
func (c *Client) AuthenticateXOAuth2(ctx context.Context, user string, token model.Secret) error {
	initial, ok := lineconn.XOAuth2(user, token)
	if !ok {
		return ErrAuth
	}
	return c.authenticate(ctx, "XOAUTH2", initial.Reveal(), `""`)
}

// AuthenticateOAuthBearer signs in with an OAuth access token by SASL OAUTHBEARER (RFC 7628),
// naming the host and port connected to. A refused token's error challenge is answered with %x01
// (RFC 7628 section 3.2.3), and the server's NO is ErrAuth. A token, user or host with a control
// character is refused unsent.
func (c *Client) AuthenticateOAuthBearer(ctx context.Context, user, host string, port uint16, token model.Secret) error {
	initial, ok := lineconn.OAuthBearer(user, host, port, token)
	if !ok {
		return ErrAuth
	}
	return c.authenticate(ctx, "OAUTHBEARER", initial.Reveal(), bearerAck)
}

// bearerAck is the response to an OAUTHBEARER error challenge: %x01, base64, as a string.
const bearerAck = `"AQ=="`

// authenticate sends AUTHENTICATE with its initial response (base64, so clean). A challenge after
// it (XOAUTH2's or OAUTHBEARER's error) is answered with onChallenge ("" for XOAUTH2, "AQ==" for
// OAUTHBEARER, "*" cancelling PLAIN) and the final answer read.
func (c *Client) authenticate(ctx context.Context, mechanism, initial, onChallenge string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.within(ctx, func() error {
		if err := c.conn.Write([]byte("AUTHENTICATE \"" + mechanism + "\" \"" + initial + "\"\r\n")); err != nil {
			return err
		}
		used := 0
		for range 2 {
			line, err := readLine(c.r, &used)
			if err != nil {
				return err
			}
			if status(line) == "" {
				if err := c.conn.Write([]byte(onChallenge + "\r\n")); err != nil {
					return err
				}
				continue
			}
			var resp response
			resp.setStatus(line)
			switch err := resp.err(); {
			case err == nil:
				return nil
			case resp.status == "NO" && resp.code != "TRYLATER":
				return ErrAuth
			default:
				return err
			}
		}
		return errProtocol
	})
}

// ListScripts is the user's scripts.
func (c *Client) ListScripts(ctx context.Context) ([]Script, error) {
	resp, err := c.command(ctx, []byte("LISTSCRIPTS\r\n"))
	if err != nil {
		return nil, err
	}
	out := make([]Script, 0, len(resp.data))
	for _, line := range resp.data {
		if len(line) == 0 || line[0].kind != stringToken {
			continue
		}
		active := len(line) > 1 && line[1].kind == atomToken && strings.EqualFold(line[1].s, "ACTIVE")
		out = append(out, Script{Name: line[0].s, Active: active})
	}
	return out, nil
}

// GetScript is a script's content.
func (c *Client) GetScript(ctx context.Context, name string) (string, error) {
	resp, err := c.command(ctx, []byte("GETSCRIPT "+quote(name)+"\r\n"))
	if err != nil {
		return "", err
	}
	if len(resp.data) == 0 || len(resp.data[0]) == 0 || resp.data[0][0].kind != stringToken {
		return "", errProtocol
	}
	return resp.data[0][0].s, nil
}

// CheckScript has the server check a script without storing it: a *Refused when it finds fault.
func (c *Client) CheckScript(ctx context.Context, content string) error {
	line, err := withLiteral("CHECKSCRIPT ", content)
	if err != nil {
		return err
	}
	_, err = c.command(ctx, line)
	return err
}

// PutScript stores a script under name, replacing one by that name; a *Refused leaves the server
// as it was.
func (c *Client) PutScript(ctx context.Context, name, content string) error {
	line, err := withLiteral("PUTSCRIPT "+quote(name)+" ", content)
	if err != nil {
		return err
	}
	_, err = c.command(ctx, line)
	return err
}

// SetActive makes name the active script; "" leaves none active.
func (c *Client) SetActive(ctx context.Context, name string) error {
	_, err := c.command(ctx, []byte("SETACTIVE "+quote(name)+"\r\n"))
	return err
}

// DeleteScript deletes a script (the server refuses the active one).
func (c *Client) DeleteScript(ctx context.Context, name string) error {
	_, err := c.command(ctx, []byte("DELETESCRIPT "+quote(name)+"\r\n"))
	return err
}

// Logout ends the session and closes the connection, whatever the server answers.
func (c *Client) Logout(ctx context.Context) error {
	_, err := c.command(ctx, []byte("LOGOUT\r\n"))
	_ = c.conn.Close()
	var refused *Refused
	if err != nil && !errors.Is(err, lineconn.ErrClosed) && !errors.As(err, &refused) {
		return err
	}
	return nil
}

// command sends one command and reads its answer: NO is a *Refused, BYE the connection closed.
func (c *Client) command(ctx context.Context, line []byte) (response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var resp response
	err := c.within(ctx, func() error {
		var err error
		resp, err = c.exchange(line)
		return err
	})
	return resp, err
}

func (c *Client) exchange(line []byte) (response, error) {
	if err := c.conn.Write(line); err != nil {
		return response{}, err
	}
	resp, err := readResponse(c.r)
	if err != nil {
		return response{}, err
	}
	if resp.status == "BYE" {
		_ = c.conn.Close()
	}
	return resp, resp.err()
}

// within runs f with the connection closed when ctx ends: ctx's error then.
func (c *Client) within(ctx context.Context, f func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	gaveUp := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	err := f()
	if !gaveUp() {
		return ctx.Err()
	}
	return err
}

// withLiteral is a command ending in content as a non-synchronizing literal (RFC 5804 › 4).
func withLiteral(prefix, content string) ([]byte, error) {
	if len(content) > maxLiteral {
		return nil, errTooLarge
	}
	head := lineconn.Clean(prefix) + "{" + strconv.Itoa(len(content)) + "+}\r\n"
	return []byte(head + content + "\r\n"), nil
}

// quote is s as a quoted string: CR, LF and NUL taken out, quotes and backslashes escaped.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(lineconn.Clean(s)) + `"`
}

type tokenKind int

const (
	atomToken tokenKind = iota
	stringToken
	codeToken
)

// token is one word of an answer: an atom, a string (quoted or literal), or a response code's
// text in parentheses.
type token struct {
	s    string
	kind tokenKind
}

// response is one answer: the lines before its status, and the status line's parts.
type response struct {
	data               [][]token
	status, code, text string
}

// err is the answer as an error: nil for OK, *Refused for NO, the connection closed for BYE.
func (r response) err() error {
	switch r.status {
	case "OK":
		return nil
	case "NO":
		return &Refused{Code: r.code, Text: r.text}
	}
	return fmt.Errorf("managesieve: the server ended the session: %w", lineconn.ErrClosed)
}

func (r *response) setStatus(line []token) {
	r.status = status(line)
	for _, t := range line[1:] {
		switch {
		case t.kind == codeToken && r.code == "":
			code, _, _ := strings.Cut(t.s, " ")
			r.code = strings.ToUpper(clean(code))
		case t.kind == stringToken && r.text == "":
			r.text = clean(t.s)
		}
	}
}

// status is OK, NO or BYE when line is a status line, else "".
func status(line []token) string {
	if len(line) == 0 || line[0].kind != atomToken {
		return ""
	}
	switch s := strings.ToUpper(line[0].s); s {
	case "OK", "NO", "BYE":
		return s
	}
	return ""
}

// clean is server text kept for an error: control characters out, at most maxText bytes.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > maxText {
		s = strings.ToValidUTF8(s[:maxText], "")
	}
	return s
}

// lineReader is what an answer is read from: lineconn.Conn, or bytes in a fuzz test.
type lineReader interface {
	ReadLine(maxBytes int, deadline time.Time) ([]byte, error)
	ReadFullWithin(dst []byte, perRead time.Duration, deadline time.Time) error
}

// readResponse reads lines up to a status line, every bound held.
func readResponse(r lineReader) (response, error) {
	var resp response
	used := 0
	for range maxDataLines + 1 {
		line, err := readLine(r, &used)
		if err != nil {
			return response{}, err
		}
		if status(line) != "" {
			resp.setStatus(line)
			return resp, nil
		}
		resp.data = append(resp.data, line)
	}
	return response{}, errProtocol
}

// readLine reads one line of an answer as tokens, the literals in it read too, counting the bytes
// into used against maxResponse.
func readLine(r lineReader, used *int) ([]token, error) {
	var out []token
	for range maxDataLines {
		raw, err := r.ReadLine(maxLine, time.Time{})
		if err != nil {
			return nil, err
		}
		if *used += len(raw); *used > maxResponse {
			return nil, errProtocol
		}
		toks, literal, err := tokenize(string(raw))
		if err != nil {
			return nil, err
		}
		out = append(out, toks...)
		if literal < 0 {
			return out, nil
		}
		if *used += literal; *used > maxResponse {
			return nil, errProtocol
		}
		buf := make([]byte, literal)
		if err := r.ReadFullWithin(buf, 0, time.Time{}); err != nil {
			return nil, err
		}
		out = append(out, token{s: string(buf), kind: stringToken})
	}
	return nil, errProtocol
}

// tokenize splits one line into tokens, and the size of the literal it ends with (-1 for none).
func tokenize(line string) ([]token, int, error) {
	var out []token
	for i := 0; i < len(line); {
		switch line[i] {
		case ' ':
			i++
		case '"':
			s, next, ok := quoted(line, i+1)
			if !ok {
				return nil, 0, errProtocol
			}
			out = append(out, token{s: s, kind: stringToken})
			i = next
		case '(':
			end := strings.IndexByte(line[i:], ')')
			if end < 0 {
				return nil, 0, errProtocol
			}
			out = append(out, token{s: line[i+1 : i+end], kind: codeToken})
			i += end + 1
		case '{':
			n, ok := literalSize(line[i:])
			if !ok {
				return nil, 0, errProtocol
			}
			return out, n, nil
		default:
			j := i
			for j < len(line) && !strings.ContainsRune(` "(){`, rune(line[j])) {
				j++
			}
			if j == i {
				return nil, 0, errProtocol
			}
			out = append(out, token{s: line[i:j], kind: atomToken})
			i = j
		}
	}
	return out, -1, nil
}

// quoted reads a quoted string from just after its opening quote: its value and the offset after
// its closing quote.
func quoted(line string, i int) (string, int, bool) {
	var b strings.Builder
	for i < len(line) {
		switch line[i] {
		case '\\':
			if i+1 >= len(line) {
				return "", 0, false
			}
			b.WriteByte(line[i+1])
			i += 2
		case '"':
			return b.String(), i + 1, true
		default:
			b.WriteByte(line[i])
			i++
		}
	}
	return "", 0, false
}

// literalSize is n of "{n}" or "{n+}" ending the line, at most maxLiteral.
func literalSize(s string) (int, bool) {
	digits, ok := strings.CutSuffix(strings.TrimPrefix(s, "{"), "}")
	if !ok {
		return 0, false
	}
	digits = strings.TrimSuffix(digits, "+")
	if digits == "" || len(digits) > 8 {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 || n > maxLiteral {
		return 0, false
	}
	return n, true
}
