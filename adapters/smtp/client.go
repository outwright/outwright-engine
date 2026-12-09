// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

const (
	maxMessage    = 64 << 20
	maxReplyLines = 100
	maxLine       = 4096
	maxText       = 200
	// maxPath is the longest address a path takes (RFC 5321's 256, less its brackets).
	maxPath = 254
)

// dataReplyWait is how long the reply to the message's data may take in all (RFC 5321 section
// 4.5.3.2.6): a server that checks the message before answering is not given up on early, which
// would leave a message it took counted as unsure. A var for the tests.
var dataReplyWait = 10 * time.Minute

// Credential is how a submission signs in: a password (AUTH PLAIN, else LOGIN) or an OAuth
// access token (AUTH XOAUTH2). Exactly one is set.
type Credential struct {
	Password    model.Secret
	AccessToken model.Secret
}

// valid is whether exactly one of the two is set.
func (c Credential) valid() bool { return c.Password.IsZero() != c.AccessToken.IsZero() }

// Send submits one message to every recipient, or to none: a recipient that is no address, or
// one the server refuses, fails the whole send before DATA.
func Send(ctx context.Context, e lineconn.Endpoint, o lineconn.Options, user string, cred Credential,
	from string, to []string, message []byte) error {
	if len(to) == 0 {
		return fail(KindNoRecipients)
	}
	if !cred.valid() {
		return fail(KindAuthenticationFailed)
	}
	// Dropping one would send the message to fewer people than the owner asked for; one too long
	// for a path, or with a domain that has no ASCII form, no server takes.
	paths := make([]string, 0, len(to))
	for _, r := range to {
		p, ok := mime.ASCIIAddress(pathAddress(r))
		if !ok || p == "" || len(p) > maxPath || hasControl(p) {
			return fail(KindInvalidRecipient)
		}
		paths = append(paths, p)
	}
	sender, ok := mime.ASCIIAddress(pathAddress(from))
	if !ok || hasControl(sender) {
		return fail(KindInvalidRecipient)
	}
	if len(message) > maxMessage {
		return &Error{Kind: KindRejected, Code: 552, Text: "message too large"}
	}
	needsUTF8 := headersAreNotASCII(message)
	for _, p := range append([]string{sender}, paths...) {
		needsUTF8 = needsUTF8 || !isASCII(p)
	}
	c, err := lineconn.Open(ctx, e, o)
	if err != nil {
		return netFail(err)
	}
	defer c.Close()
	w := wire{c}
	features, err := handshakeWithin(ctx, w, e, user, cred)
	if err != nil {
		return err
	}
	if needsUTF8 && !features["SMTPUTF8"] {
		_ = w.send("QUIT")
		return fail(KindSMTPUTF8NotOffered)
	}
	// Until the message's last line is written nothing is sent, so an ended ctx ends the send then.
	// After it, the server's answer is waited for up to dataReplyWait in all; an ended ctx cuts the
	// wait (quitting), the server then maybe having taken the message, so it is never sent twice.
	gaveUp := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer gaveUp()
	if err := envelope(w, sender, needsUTF8, paths, message); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	rep, err := readReplyBy(c, time.Now().Add(dataReplyWait))
	if err != nil && ctx.Err() != nil {
		// The whole message went out before the connection was cut: the server may have taken it.
		return &Error{Kind: KindNet, Net: ctx.Err(), afterData: true}
	}
	if err == nil && rep.code != 250 {
		err = &Error{Kind: KindRejected, Code: rep.code, Text: rep.text()}
	}
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Kind == KindNet {
			e.afterData = true
		}
		return err
	}
	_ = w.send("QUIT")
	return nil
}

// envelope sends MAIL, every RCPT, DATA and the message, up to its closing dot.
func envelope(w wire, sender string, needsUTF8 bool, paths []string, message []byte) error {
	c := w.c
	mail := "MAIL FROM:<" + sender + ">"
	if needsUTF8 {
		mail += " SMTPUTF8"
	}
	if err := w.send(mail); err != nil {
		return err
	}
	if err := expect(w, 250); err != nil {
		return err
	}
	for _, p := range paths {
		if err := w.send("RCPT TO:<" + p + ">"); err != nil {
			return err
		}
		rep, err := readReply(c)
		if err != nil {
			return err
		}
		if rep.code != 250 && rep.code != 251 {
			return &Error{Kind: KindRecipientRejected, Code: rep.code, Text: rep.text(), Recipient: p}
		}
	}
	if err := w.send("DATA"); err != nil {
		return err
	}
	if err := expect(w, 354); err != nil {
		return err
	}
	if err := c.Write(stuffed(message)); err != nil {
		return netFail(err)
	}
	return nil
}

// CheckSender asks the server whether the account may send as from: it signs in, gives from as
// the sender and to as the one recipient, then resets and says goodbye before DATA, so nothing is
// sent. A refusal of either is the server's *Error (KindRejected for the sender,
// KindRecipientRejected for the recipient). A server that refuses senders only after DATA lets
// every address through here.
func CheckSender(ctx context.Context, e lineconn.Endpoint, o lineconn.Options, user string, cred Credential,
	from, to string) error {
	if !cred.valid() {
		return fail(KindAuthenticationFailed)
	}
	if strings.ContainsAny(from, "\r\n\x00<>") || strings.ContainsAny(to, "\r\n\x00<>") {
		return fail(KindInvalidRecipient)
	}
	sender, ok := mime.ASCIIAddress(pathAddress(from))
	recipient, okTo := mime.ASCIIAddress(pathAddress(to))
	if !ok || !okTo || sender == "" || recipient == "" || len(sender) > maxPath || len(recipient) > maxPath ||
		hasControl(sender) || hasControl(recipient) {
		return fail(KindInvalidRecipient)
	}
	c, err := lineconn.Open(ctx, e, o)
	if err != nil {
		return netFail(err)
	}
	defer c.Close()
	w := wire{c}
	features, err := handshakeWithin(ctx, w, e, user, cred)
	if err != nil {
		return err
	}
	needsUTF8 := !isASCII(sender) || !isASCII(recipient)
	if needsUTF8 && !features["SMTPUTF8"] {
		_ = w.send("QUIT")
		return fail(KindSMTPUTF8NotOffered)
	}
	mail := "MAIL FROM:<" + sender + ">"
	if needsUTF8 {
		mail += " SMTPUTF8"
	}
	if err := w.send(mail); err != nil {
		return err
	}
	if err := expect(w, 250); err != nil {
		_ = w.send("QUIT")
		return err
	}
	if err := w.send("RCPT TO:<" + recipient + ">"); err != nil {
		return err
	}
	rep, err := readReply(c)
	if err != nil {
		return err
	}
	if rep.code != 250 && rep.code != 251 {
		_ = w.send("QUIT")
		return &Error{Kind: KindRecipientRejected, Code: rep.code, Text: rep.text(), Recipient: recipient}
	}
	if err := w.send("RSET"); err != nil {
		return err
	}
	_ = expect(w, 250)
	_ = w.send("QUIT")
	return nil
}

// SignIn connects and signs in, then says goodbye without sending anything: whether the server
// takes these credentials (an account being added).
func SignIn(ctx context.Context, e lineconn.Endpoint, o lineconn.Options, user string, cred Credential) error {
	if !cred.valid() {
		return fail(KindAuthenticationFailed)
	}
	c, err := lineconn.Open(ctx, e, o)
	if err != nil {
		return netFail(err)
	}
	defer c.Close()
	w := wire{c}
	if _, err := handshakeWithin(ctx, w, e, user, cred); err != nil {
		return err
	}
	_ = w.send("QUIT")
	return nil
}

// handshakeWithin is handshake, cut short when ctx ends (nothing of the message is sent before it
// is done): ctx's error then.
func handshakeWithin(ctx context.Context, w wire, e lineconn.Endpoint, user string, cred Credential) (map[string]bool, error) {
	gaveUp := context.AfterFunc(ctx, func() { _ = w.c.Close() })
	features, err := handshake(w, e, user, cred)
	if !gaveUp() {
		return nil, ctx.Err()
	}
	return features, err
}

// handshake is the greeting, EHLO, the required STARTTLS and AUTH: no credential before the
// encryption asked for. It answers the features EHLO offered last.
func handshake(w wire, e lineconn.Endpoint, user string, cred Credential) (map[string]bool, error) {
	if err := expectSession(w, 220); err != nil {
		return nil, err
	}
	features, err := ehlo(w)
	if err != nil {
		return nil, err
	}
	if e.Security == lineconn.StartTLS {
		if !features["STARTTLS"] {
			return nil, fail(KindStartTLSNotOffered)
		}
		if err := w.send("STARTTLS"); err != nil {
			return nil, err
		}
		if err := expectSession(w, 220); err != nil {
			return nil, err
		}
		if err := w.c.StartTLS(); err != nil {
			return nil, netFail(err)
		}
		if features, err = ehlo(w); err != nil {
			return nil, err
		}
	}
	if !cred.AccessToken.IsZero() {
		return features, authenticateToken(w, features, user, cred.AccessToken)
	}
	return features, authenticatePassword(w, features, user, cred.Password)
}

func ehlo(w wire) (map[string]bool, error) {
	if err := w.send("EHLO outwright.invalid"); err != nil {
		return nil, err
	}
	rep, err := readReply(w.c)
	if err != nil {
		return nil, err
	}
	if rep.code != 250 {
		return nil, &Error{Kind: KindSessionRefused, Code: rep.code, Text: rep.text()}
	}
	features := map[string]bool{}
	for _, l := range rep.lines {
		features[strings.ToUpper(l)] = true
	}
	return features, nil
}

func authenticatePassword(w wire, features map[string]bool, user string, password model.Secret) error {
	methods := authMethods(keys(features))
	// Both go base64-encoded, so CR and LF are sent as they are; a NUL cannot be (it ends a field
	// of AUTH PLAIN), and a changed password is never sent in its place.
	secret := password.Reveal()
	if strings.ContainsRune(user, 0) || strings.ContainsRune(secret, 0) {
		return fail(KindAuthenticationFailed)
	}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	switch {
	case methods["PLAIN"]:
		if err := w.sendSecret("AUTH PLAIN " + b64("\x00"+user+"\x00"+secret)); err != nil {
			return err
		}
		return expectAuth(w, 235)
	case methods["LOGIN"]:
		if err := w.send("AUTH LOGIN"); err != nil {
			return err
		}
		if err := expectAuth(w, 334); err != nil {
			return err
		}
		if err := w.send(b64(user)); err != nil {
			return err
		}
		if err := expectAuth(w, 334); err != nil {
			return err
		}
		if err := w.sendSecret(b64(secret)); err != nil {
			return err
		}
		return expectAuth(w, 235)
	}
	return fail(KindAuthenticationFailed)
}

// authMethods are the AUTH methods EHLO offered: servers may list them over more than one line
// (AUTH= for old clients), and every line counts.
func authMethods(features []string) map[string]bool {
	out := map[string]bool{}
	for _, f := range features {
		if strings.HasPrefix(f, "AUTH ") || strings.HasPrefix(f, "AUTH=") {
			for _, m := range strings.Fields(f[5:]) {
				out[m] = true
			}
		}
	}
	return out
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func authFailure(code int) bool { return code == 535 || code == 534 || code == 538 || code == 454 }

// authFailed is a refused sign-in with its reply's enhanced status code, never its words.
func authFailed(rep reply) error {
	return &Error{Kind: KindAuthenticationFailed, Status: enhancedStatus(rep)}
}

// enhancedStatus is the enhanced status code (RFC 3463: class "." subject "." detail, each of
// up to three digits) that begins the reply's last line, or "" when it has none.
func enhancedStatus(rep reply) string {
	if len(rep.lines) == 0 {
		return ""
	}
	first, _, _ := strings.Cut(rep.lines[len(rep.lines)-1], " ")
	parts := strings.Split(first, ".")
	if len(parts) != 3 || (parts[0] != "2" && parts[0] != "4" && parts[0] != "5") {
		return ""
	}
	for _, p := range parts[1:] {
		if len(p) < 1 || len(p) > 3 || !isDigits([]byte(p)) {
			return ""
		}
	}
	return first
}

func expectAuth(w wire, code int) error {
	rep, err := readReply(w.c)
	if err != nil {
		return err
	}
	switch {
	case rep.code == code:
		return nil
	case authFailure(rep.code):
		return authFailed(rep)
	}
	// The server's words after a credential may repeat it; never pass them on.
	return &Error{Kind: KindRejected, Code: rep.code}
}

func expect(w wire, code int) error {
	rep, err := readReply(w.c)
	if err != nil {
		return err
	}
	if rep.code != code {
		return &Error{Kind: KindRejected, Code: rep.code, Text: rep.text()}
	}
	return nil
}

// expectSession reads a reply before any of the message is sent: another code refuses the session.
func expectSession(w wire, code int) error {
	rep, err := readReply(w.c)
	if err != nil {
		return err
	}
	if rep.code != code {
		return &Error{Kind: KindSessionRefused, Code: rep.code, Text: rep.text()}
	}
	return nil
}

// headersAreNotASCII is whether the header section (up to the first empty line) holds a byte that
// is not ASCII: UTF-8 headers (RFC 6532), which only a server with SMTPUTF8 takes.
func headersAreNotASCII(message []byte) bool {
	var previous byte
	for _, b := range message {
		if b >= 0x80 {
			return true
		}
		if b == '\n' && previous == '\n' {
			return false
		}
		if b != '\r' {
			previous = b
		}
	}
	return false
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// hasControl is whether s has a control byte (below 0x20, or DEL), which no path may carry,
// quoted or not (RFC 5321 section 4.1.2).
func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// pathAddress is an address fit for a path: no CR, LF or NUL, and outside a quoted local part
// (RFC 5321 section 4.1.2) no angle brackets or white space.
func pathAddress(s string) string { return mime.AddrSpec(s, "<>") }

// stuffed is the message with every line ending as CR LF, lines that start with a dot doubled, a
// final CR LF if missing, and the closing dot line.
func stuffed(message []byte) []byte {
	out := make([]byte, 0, len(message)+len(message)/40+8)
	atLineStart, previousCR := true, false
	for _, b := range message {
		if b == '\n' {
			if !previousCR {
				out = append(out, '\r')
			}
			out = append(out, '\n')
			atLineStart, previousCR = true, false
			continue
		}
		if atLineStart && b == '.' {
			out = append(out, '.')
		}
		out = append(out, b)
		atLineStart, previousCR = false, b == '\r'
	}
	if !atLineStart {
		out = append(out, '\r', '\n')
	}
	return append(out, ".\r\n"...)
}

type reply struct {
	code  int
	lines []string
}

func (r reply) text() string {
	t := strings.Join(r.lines, " ")
	if rs := []rune(t); len(rs) > maxText {
		t = string(rs[:maxText])
	}
	return t
}

// replyReader reads reply lines.
type replyReader interface {
	ReadLine(maxBytes int, deadline time.Time) ([]byte, error)
}

// readReply reads one reply to its final line; "250-" lines continue it. Bounded in lines and length.
func readReply(r replyReader) (reply, error) {
	return readLines(func() ([]byte, error) { return r.ReadLine(maxLine, time.Time{}) })
}

// readReplyBy is readReply, the whole of it by deadline.
func readReplyBy(c *lineconn.Conn, deadline time.Time) (reply, error) {
	return readLines(func() ([]byte, error) { return c.ReadLine(maxLine, deadline) })
}

func readLines(next func() ([]byte, error)) (reply, error) {
	var lines []string
	for range maxReplyLines {
		raw, err := next()
		if err != nil {
			return reply{}, netFail(err)
		}
		if len(raw) < 3 || !isDigits(raw[:3]) {
			return reply{}, netFail(ErrMalformedReply)
		}
		code, _ := strconv.Atoi(string(raw[:3]))
		rest := raw[3:]
		text := ""
		if len(rest) > 0 {
			text = strings.ToValidUTF8(string(rest[1:]), "�")
		}
		if rs := []rune(text); len(rs) > maxText {
			text = string(rs[:maxText])
		}
		lines = append(lines, text)
		if len(rest) == 0 || rest[0] != '-' {
			return reply{code: code, lines: lines}, nil
		}
	}
	return reply{}, netFail(ErrReplyTooLong)
}

func isDigits(b []byte) bool {
	return bytes.IndexFunc(b, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

// wire writes protocol lines.
type wire struct{ c *lineconn.Conn }

// send writes a line with CR, LF and NUL taken out.
func (w wire) send(line string) error {
	if err := w.c.Write([]byte(lineconn.Clean(line) + "\r\n")); err != nil {
		return netFail(err)
	}
	return nil
}

// sendSecret writes a line that carries a credential, already base64 and so clean.
func (w wire) sendSecret(line string) error { return w.send(line) }
