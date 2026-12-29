// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/wiretime"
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
// would leave a message it took counted as unsure.
const dataReplyWait = 10 * time.Minute

// replyWait is how long any other reply may take in all, however its lines come (IMAP's cap on a
// response is the same): a server that drips the lines of one is given up on then.
const replyWait = 2 * time.Minute

// Credential is how a submission signs in: a password (AUTH PLAIN, else LOGIN) or an OAuth
// access token (AUTH XOAUTH2, or OAUTHBEARER with Bearer). Exactly one is set.
type Credential struct {
	Password    model.Secret
	AccessToken model.Secret
	// Bearer signs in with AccessToken by AUTH OAUTHBEARER (RFC 7628) instead of XOAUTH2.
	Bearer bool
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
	w := newWire(c, e)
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
	// A server that takes fewer recipients than the message has answers the rest 452 (552 before
	// RFC 5321): they go in a further transaction, after RSET, each recipient's once.
	var delivered []string
	rest := make([]int, len(paths))
	for i := range rest {
		rest[i] = i
	}
	for len(rest) > 0 {
		if len(delivered) > 0 {
			if err := w.send("RSET"); err != nil {
				return withDelivered(ctx, err, delivered)
			}
			if err := expect(w, 250); err != nil {
				return withDelivered(ctx, err, delivered)
			}
		}
		taken, left, err := envelope(w, sender, needsUTF8, paths, rest, message)
		if err != nil {
			return withDelivered(ctx, err, delivered)
		}
		rep, err := w.replyBy(c.Now().Add(dataReplyWait))
		if err != nil && ctx.Err() != nil {
			// The whole message went out before the connection was cut: the server may have taken it.
			return &Error{Kind: KindNet, Net: ctx.Err(), afterData: true, Delivered: delivered}
		}
		if err == nil && rep.code != 250 {
			err = w.refusal(KindRejected, rep)
		}
		if err != nil {
			var e *Error
			if errors.As(err, &e) && e.Kind == KindNet {
				e.afterData = true
			}
			return withDelivered(ctx, err, delivered)
		}
		for _, i := range taken {
			delivered = append(delivered, to[i])
		}
		rest = left
	}
	_ = w.send("QUIT")
	return nil
}

// withDelivered is err with the recipients earlier transactions delivered to (Error.Delivered);
// ctx's error, when it ended the send, is the network's then, so they are not lost with it.
func withDelivered(ctx context.Context, err error, delivered []string) error {
	if ctx.Err() != nil {
		if len(delivered) == 0 {
			return ctx.Err()
		}
		return &Error{Kind: KindNet, Net: ctx.Err(), Delivered: delivered}
	}
	var e *Error
	if len(delivered) > 0 && errors.As(err, &e) {
		e.Delivered = slices.Clone(delivered)
	}
	return err
}

// envelope sends MAIL, an RCPT for each of the paths at rest, DATA and the message, up to its
// closing dot: the recipients taken, and those left for a further transaction (the server would
// take no more in this one). A refused MAIL or recipient is reset (RSET) before its error.
func envelope(w wire, sender string, needsUTF8 bool, paths []string, rest []int, message []byte) (taken, left []int, err error) {
	c := w.c
	mail := "MAIL FROM:<" + sender + ">"
	if needsUTF8 {
		mail += " SMTPUTF8"
	}
	if err := w.send(mail); err != nil {
		return nil, nil, err
	}
	if err := expect(w, 250); err != nil {
		w.reset()
		return nil, nil, err
	}
	for n, i := range rest {
		if err := w.send("RCPT TO:<" + paths[i] + ">"); err != nil {
			return nil, nil, err
		}
		rep, err := w.reply()
		if err != nil {
			return nil, nil, err
		}
		if rep.code == 250 || rep.code == 251 {
			taken = append(taken, i)
			continue
		}
		if tooManyRecipients(rep) && len(taken) > 0 {
			// Too many for one transaction: these go now, the rest in the next.
			left = rest[n:]
			break
		}
		e := w.refusal(KindRecipientRejected, rep)
		e.Recipient = paths[i]
		w.reset()
		return nil, nil, e
	}
	if err := w.send("DATA"); err != nil {
		return nil, nil, err
	}
	if err := expect(w, 354); err != nil {
		return nil, nil, err
	}
	w.k.start("MESSAGE")
	if err := c.Write(stuffed(message)); err != nil {
		w.k.done(reply{}, err)
		return nil, nil, netFail(err)
	}
	return taken, left, nil
}

// tooManyRecipients is a recipient's answer that says the transaction takes no more: 452 (RFC 5321
// section 4.5.3.1.10), or 552 as before it, with no enhanced status or X.5.3 (RFC 3463: too many
// recipients). With another (552 5.2.2, the mailbox full) it is that recipient's refusal.
func tooManyRecipients(rep reply) bool {
	if rep.code != 452 && rep.code != 552 {
		return false
	}
	status := enhancedStatus(rep)
	_, detail, _ := strings.Cut(status, ".")
	return status == "" || detail == "5.3"
}

// reset drops the transaction under way (RSET) and says goodbye, its answers not waited on past
// their reading: the send fails either way.
func (w wire) reset() {
	if w.send("RSET") == nil {
		_, _ = w.reply()
	}
	_ = w.send("QUIT")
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
	w := newWire(c, e)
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
		w.reset()
		return err
	}
	if err := w.send("RCPT TO:<" + recipient + ">"); err != nil {
		return err
	}
	rep, err := w.reply()
	if err != nil {
		return err
	}
	if rep.code != 250 && rep.code != 251 {
		e := w.refusal(KindRecipientRejected, rep)
		e.Recipient = recipient
		w.reset()
		return e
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
	w := newWire(c, e)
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
		return features, authenticateToken(w, features, e, user, cred.AccessToken, cred.Bearer)
	}
	return features, authenticatePassword(w, features, user, cred.Password)
}

func ehlo(w wire) (map[string]bool, error) {
	if err := w.send("EHLO outwright.invalid"); err != nil {
		return nil, err
	}
	rep, err := w.reply()
	if err != nil {
		return nil, err
	}
	if rep.code != 250 {
		return nil, w.refusal(KindSessionRefused, rep)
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
	// No mechanism we speak: the account's setup, never its password.
	return fail(KindAuthSetup)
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

// authAnswer is the error of a reply other than the one a sign-in step waits for, with its code
// and enhanced status, never its words (they may repeat the credential): 535 and 534 refuse the
// credential; 538 asks for stronger encryption, the account's setup; a 4xx (454, 421) is the
// server's failure of the moment. Any other reply refuses the credential when refused says so (the
// answer to a token's error challenge), else it is the account's setup (KindAuthSetup: 504, 530,
// 500), never the password and never the message.
func authAnswer(rep reply, refused bool) error {
	kind := KindAuthSetup
	switch {
	case rep.code == 535 || rep.code == 534:
		kind = KindAuthenticationFailed
	case rep.code == 538:
		kind = KindEncryptionRequired
	case rep.code >= 400 && rep.code <= 499:
		kind = KindSessionRefused
	case refused:
		kind = KindAuthenticationFailed
	}
	return &Error{Kind: kind, Code: rep.code, Status: enhancedStatus(rep), Command: "AUTH"}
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
	rep, err := w.reply()
	if err != nil {
		return err
	}
	if rep.code == code {
		return nil
	}
	return authAnswer(rep, false)
}

func expect(w wire, code int) error {
	rep, err := w.reply()
	if err != nil {
		return err
	}
	if rep.code != code {
		return w.refusal(KindRejected, rep)
	}
	return nil
}

// expectSession reads a reply before any of the message is sent: another code refuses the session.
func expectSession(w wire, code int) error {
	rep, err := w.reply()
	if err != nil {
		return err
	}
	if rep.code != code {
		return w.refusal(KindSessionRefused, rep)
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

// readReply reads one reply to its final line; "250-" lines continue it. Bounded in lines and
// length, each line by the read timeout and the whole of it by replyWait, counted on the real clock
// (a line that comes past it fails it).
func readReply(r replyReader) (reply, error) { return readReplyOn(r, time.Now) }

// readReplyOn is readReply with the whole of it counted on now, the clock of the connection.
func readReplyOn(r replyReader, now func() time.Time) (reply, error) {
	deadline := now().Add(replyWait)
	return readLines(func() ([]byte, error) {
		if !now().Before(deadline) {
			return nil, lineconn.ErrTimeout
		}
		line, err := r.ReadLine(maxLine, time.Time{})
		if err == nil && !now().Before(deadline) {
			return nil, lineconn.ErrTimeout
		}
		return line, err
	})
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
type wire struct {
	c *lineconn.Conn
	k *clock
}

func newWire(c *lineconn.Conn, e lineconn.Endpoint) wire {
	return wire{c: c, k: &clock{server: wiretime.Server(e.Host, int(e.Port))}}
}

// clock times each command from its line to its reply, for wiretime; last is the verb of the
// command last sent, which a refusal names.
type clock struct {
	server, verb, last string
	at                 time.Time
}

// smtpVerbs are the commands told by name; any other line (a credential, a message's text) is
// never told.
var smtpVerbs = map[string]bool{"EHLO": true, "HELO": true, "STARTTLS": true, "AUTH": true, "MAIL": true,
	"RCPT": true, "DATA": true, "BDAT": true, "RSET": true, "QUIT": true, "NOOP": true}

func (k *clock) start(verb string) {
	k.verb, k.last, k.at = verb, verb, time.Now()
}

// done tells wiretime of the command awaiting rep, if one is.
func (k *clock) done(rep reply, err error) {
	if k.verb == "" || !wiretime.On() {
		k.verb = ""
		return
	}
	wiretime.Observe(wiretime.Request{Protocol: "smtp", Op: k.verb, Server: k.server, Started: k.at,
		Took: time.Since(k.at), Failed: err != nil || rep.code >= 400})
	k.verb = ""
}

// reply reads the reply to the command last sent, timing it.
func (w wire) reply() (reply, error) {
	rep, err := readReplyOn(w.c, w.c.Now)
	w.k.done(rep, err)
	return rep, err
}

// replyBy is reply, the whole of it by deadline.
func (w wire) replyBy(deadline time.Time) (reply, error) {
	rep, err := readReplyBy(w.c, deadline)
	w.k.done(rep, err)
	return rep, err
}

// send writes a line with CR, LF and NUL taken out.
func (w wire) send(line string) error {
	verb, _, _ := strings.Cut(line, " ")
	if verb = strings.ToUpper(verb); smtpVerbs[verb] {
		w.k.start(verb)
	} else {
		w.k.start("OTHER")
	}
	if err := w.c.Write([]byte(lineconn.Clean(line) + "\r\n")); err != nil {
		// A line that could not be written is a request that failed, told with its time.
		w.k.done(reply{}, err)
		return netFail(err)
	}
	return nil
}

// refusal is the error of rep, a reply other than the one the command last sent waits for: its
// code, enhanced status and words, and the command's verb (the message's data is DATA's).
func (w wire) refusal(kind Kind, rep reply) *Error {
	command := w.k.last
	switch command {
	case "MESSAGE":
		command = "DATA"
	case "OTHER":
		command = ""
	}
	return &Error{Kind: kind, Code: rep.code, Text: rep.text(), Status: enhancedStatus(rep), Command: command}
}

// sendSecret writes a line that carries a credential, already base64 and so clean.
func (w wire) sendSecret(line string) error { return w.send(line) }
