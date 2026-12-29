// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package sieveserver is a fake ManageSieve server (RFC 5804) on loopback: it offers STARTTLS
// (with a CA made for the test, RootCAs) and refuses AUTHENTICATE before it, signs in Options.Users
// by SASL PLAIN (the password), XOAUTH2 or OAUTHBEARER (RFC 7628; the same string as the bearer
// token), records each token sign-in (TokenAttempts), and keeps each
// user's scripts in memory. It implements CAPABILITY, STARTTLS, AUTHENTICATE, LISTSCRIPTS,
// GETSCRIPT, CHECKSCRIPT, PUTSCRIPT, SETACTIVE, DELETESCRIPT, NOOP and LOGOUT.
package sieveserver

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

// Options are the fake's users and behaviour.
type Options struct {
	// Users are the accounts: user to password (or bearer token for XOAUTH2).
	Users map[string]string
	// Sieve is the SIEVE capability's extensions; none is "fileinto".
	Sieve []string
	// NoStartTLS stops the server offering STARTTLS (an attacker in the middle stripping it).
	NoStartTLS bool
	// RefuseCheck makes CHECKSCRIPT and PUTSCRIPT refuse every script, as for one with an error.
	RefuseCheck bool
	// RefuseContaining makes CHECKSCRIPT and PUTSCRIPT refuse a script holding this text; "" for
	// none.
	RefuseContaining string
}

// Server is a running fake.
type Server struct {
	o        Options
	ca       *fakes.CA
	tls      *tls.Config
	listener *fakes.Listener

	mu      sync.Mutex
	tokens  []fakes.TokenAttempt
	scripts map[string]map[string]string
	active  map[string]string
	// afterGet is a change another client makes right after the next GETSCRIPT is answered.
	afterGet func()
	// connections counts the connections taken.
	connections int
}

// Connections is how many connections the fake has taken.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connections
}

// Start runs a fake for the length of the test.
func Start(t testing.TB, o Options) *Server {
	t.Helper()
	if len(o.Sieve) == 0 {
		o.Sieve = []string{"fileinto"}
	}
	ca := fakes.NewCA(t)
	s := &Server{o: o, ca: ca, tls: ca.ServerConfig(t), scripts: map[string]map[string]string{}, active: map[string]string{}}
	s.listener = fakes.Listen(t, fakes.Options{}, s.serve)
	return s
}

// Port is the port the fake listens on, on 127.0.0.1.
func (s *Server) Port() uint16 { return s.listener.Port() }

// RootCAs is the trust a client needs for the fake's STARTTLS.
func (s *Server) RootCAs() *x509.CertPool { return s.ca.Pool() }

// TokenAttempts are the XOAUTH2 and OAUTHBEARER sign-ins received, in order.
func (s *Server) TokenAttempts() []fakes.TokenAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakes.TokenAttempt(nil), s.tokens...)
}

// Script is a user's script by name.
func (s *Server) Script(user, name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.scripts[user][name]
	return c, ok
}

// Active is the name of a user's active script, "" for none.
func (s *Server) Active(user string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[user]
}

// SetScript stores a script for a user, active or not, as another client would have.
func (s *Server) SetScript(user, name, content string, active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userScripts(user)[name] = content
	if active {
		s.active[user] = name
	}
}

// ChangeAfterNextGet stores content as the user's script name right after the next GETSCRIPT is
// answered, as another client writing between a read and a write would.
func (s *Server) ChangeAfterNextGet(user, name, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterGet = func() { s.userScripts(user)[name] = content }
}

func (s *Server) userScripts(user string) map[string]string {
	if s.scripts[user] == nil {
		s.scripts[user] = map[string]string{}
	}
	return s.scripts[user]
}

type session struct {
	c    *fakes.Conn
	tls  bool
	user string
}

func (s *Server) serve(c *fakes.Conn) {
	s.mu.Lock()
	s.connections++
	s.mu.Unlock()
	sess := &session{c: c}
	if s.capabilities(sess) != nil {
		return
	}
	for {
		args, err := readCommand(c)
		if err != nil || len(args) == 0 {
			return
		}
		if !s.handle(sess, strings.ToUpper(args[0]), args[1:]) {
			return
		}
	}
}

func (s *Server) capabilities(sess *session) error {
	lines := []string{`"IMPLEMENTATION" "Outwright fake"`}
	if sess.tls || s.o.NoStartTLS {
		lines = append(lines, `"SASL" "PLAIN XOAUTH2 OAUTHBEARER"`)
	} else {
		lines = append(lines, `"SASL" ""`, `"STARTTLS"`)
	}
	lines = append(lines, `"SIEVE" "`+strings.Join(s.o.Sieve, " ")+`"`, `"VERSION" "1.0"`, `OK "ready"`)
	for _, l := range lines {
		if err := sess.c.WriteLine(l); err != nil {
			return err
		}
	}
	return nil
}

// handle answers one command; false ends the session.
func (s *Server) handle(sess *session, cmd string, args []string) bool {
	c := sess.c
	switch cmd {
	case "CAPABILITY":
		return s.capabilities(sess) == nil
	case "NOOP":
		return c.WriteLine(`OK "done"`) == nil
	case "LOGOUT":
		_ = c.WriteLine(`OK "bye"`)
		return false
	case "STARTTLS":
		if sess.tls || s.o.NoStartTLS {
			return c.WriteLine(`NO "STARTTLS not offered"`) == nil
		}
		if c.WriteLine(`OK "begin TLS"`) != nil || c.StartTLS(s.tls) != nil {
			return false
		}
		sess.tls = true
		return s.capabilities(sess) == nil
	case "AUTHENTICATE":
		return s.authenticate(sess, args)
	}
	if sess.user == "" {
		return c.WriteLine(`NO "sign in first"`) == nil
	}
	return s.scriptCommand(sess, cmd, args)
}

func (s *Server) authenticate(sess *session, args []string) bool {
	c := sess.c
	if !sess.tls && !s.o.NoStartTLS {
		return c.WriteLine(`NO (ENCRYPT-NEEDED) "STARTTLS first"`) == nil
	}
	if len(args) != 2 {
		return c.WriteLine(`NO "an initial response is needed"`) == nil
	}
	raw, err := base64.StdEncoding.DecodeString(args[1])
	if err != nil {
		return c.WriteLine(`NO "bad base64"`) == nil
	}
	var user, secret string
	switch strings.ToUpper(args[0]) {
	case "PLAIN":
		parts := strings.Split(string(raw), "\x00")
		if len(parts) == 3 {
			user, secret = parts[1], parts[2]
		}
	case "XOAUTH2":
		u, token, ok := fakes.DecodeXOAuth2(args[1])
		attempt := fakes.TokenAttempt{User: u, InitialResponse: true}
		return s.token(sess, attempt, token, ok, base64.StdEncoding.EncodeToString([]byte(`{"status":"401"}`)), "")
	case "OAUTHBEARER":
		attempt := fakes.TokenAttempt{InitialResponse: true}
		var token string
		var ok bool
		attempt.User, attempt.Host, attempt.Port, token, ok = fakes.DecodeOAuthBearer(args[1])
		// RFC 7628 section 3.2.3: the client answers the error challenge with %x01.
		return s.token(sess, attempt, token, ok, fakes.OAuthBearerChallenge(""), "AQ==")
	default:
		return c.WriteLine(`NO "no such mechanism"`) == nil
	}
	if want, ok := s.o.Users[user]; !ok || want != secret || secret == "" {
		return c.WriteLine(`NO "authentication failed"`) == nil
	}
	sess.user = user
	return c.WriteLine(`OK "signed in"`) == nil
}

// token signs a token's user in, recording the attempt. A refused token gets challenge, a
// continuation carrying the error; the client's answer to it must be ack when ack is not "" (else
// the server ends the session), and the sign-in then fails with NO.
func (s *Server) token(sess *session, attempt fakes.TokenAttempt, token string, ok bool, challenge, ack string) bool {
	c := sess.c
	want, known := s.o.Users[attempt.User]
	attempt.Accepted = ok && known && token != "" && want == token
	s.mu.Lock()
	s.tokens = append(s.tokens, attempt)
	s.mu.Unlock()
	if attempt.Accepted {
		sess.user = attempt.User
		return c.WriteLine(`OK "signed in"`) == nil
	}
	if c.WriteLine(`"`+challenge+`"`) != nil {
		return false
	}
	answer, err := readCommand(c)
	if err != nil {
		return false
	}
	if ack != "" && (len(answer) != 1 || answer[0] != ack) {
		_ = c.WriteLine(`BYE "a wrong answer to the challenge"`)
		return false
	}
	return c.WriteLine(`NO "authentication failed"`) == nil
}

func (s *Server) scriptCommand(sess *session, cmd string, args []string) bool {
	c := sess.c
	s.mu.Lock()
	defer s.mu.Unlock()
	scripts := s.userScripts(sess.user)
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch cmd {
	case "LISTSCRIPTS":
		for name := range scripts {
			line := quote(name)
			if s.active[sess.user] == name {
				line += " ACTIVE"
			}
			if c.WriteLine(line) != nil {
				return false
			}
		}
		return c.WriteLine(`OK "listed"`) == nil
	case "GETSCRIPT":
		content, ok := scripts[arg(0)]
		if !ok {
			return c.WriteLine(`NO (NONEXISTENT) "no such script"`) == nil
		}
		if change := s.afterGet; change != nil {
			s.afterGet = nil
			defer change()
		}
		return c.Write([]byte("{"+strconv.Itoa(len(content))+"}\r\n"+content+"\r\nOK \"got\"\r\n")) == nil
	case "CHECKSCRIPT":
		if s.refuses(arg(0)) {
			return c.WriteLine(`NO "line 1: error"`) == nil
		}
		return c.WriteLine(`OK "fine"`) == nil
	case "PUTSCRIPT":
		if s.refuses(arg(1)) {
			return c.WriteLine(`NO "line 1: error"`) == nil
		}
		scripts[arg(0)] = arg(1)
		return c.WriteLine(`OK "stored"`) == nil
	case "SETACTIVE":
		if arg(0) == "" {
			delete(s.active, sess.user)
			return c.WriteLine(`OK "none active"`) == nil
		}
		if _, ok := scripts[arg(0)]; !ok {
			return c.WriteLine(`NO (NONEXISTENT) "no such script"`) == nil
		}
		s.active[sess.user] = arg(0)
		return c.WriteLine(`OK "active"`) == nil
	case "DELETESCRIPT":
		if _, ok := scripts[arg(0)]; !ok {
			return c.WriteLine(`NO (NONEXISTENT) "no such script"`) == nil
		}
		if s.active[sess.user] == arg(0) {
			return c.WriteLine(`NO (ACTIVE) "the script is active"`) == nil
		}
		delete(scripts, arg(0))
		return c.WriteLine(`OK "deleted"`) == nil
	}
	return c.WriteLine(`NO "unknown command"`) == nil
}

// refuses is whether the server refuses the script content.
func (s *Server) refuses(content string) bool {
	return s.o.RefuseCheck || s.o.RefuseContaining != "" && strings.Contains(content, s.o.RefuseContaining)
}

// readCommand reads one command's words: atoms, quoted strings and literals ({n} or {n+}).
func readCommand(c *fakes.Conn) ([]string, error) {
	var out []string
	for {
		line, err := c.ReadLine()
		if err != nil {
			return nil, err
		}
		words, literal := splitLine(line)
		out = append(out, words...)
		if literal < 0 {
			return out, nil
		}
		b, err := c.ReadFull(literal)
		if err != nil {
			return nil, err
		}
		out = append(out, string(b))
	}
}

// splitLine splits a line into words, and the size of a literal it ends with (-1 for none).
func splitLine(line string) ([]string, int) {
	var out []string
	for i := 0; i < len(line); {
		switch line[i] {
		case ' ':
			i++
		case '"':
			var b strings.Builder
			i++
			for i < len(line) && line[i] != '"' {
				if line[i] == '\\' && i+1 < len(line) {
					i++
				}
				b.WriteByte(line[i])
				i++
			}
			out = append(out, b.String())
			i++
		case '{':
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSuffix(line[i+1:], "}"), "+"))
			if err != nil || n < 0 || n > 1<<20 || !strings.HasSuffix(line, "}") {
				return out, -1
			}
			return out, n
		default:
			j := strings.IndexByte(line[i:], ' ')
			if j < 0 {
				j = len(line) - i
			}
			out = append(out, line[i:i+j])
			i += j
		}
	}
	return out, -1
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
