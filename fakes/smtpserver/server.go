// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package smtpserver is an in-process SMTP submission server on 127.0.0.1 for tests: one account
// (User, Password), AUTH PLAIN and LOGIN, and XOAUTH2 once given a token with AcceptToken. It
// serves plain, TLS from the first byte, or STARTTLS. The port of Sources/OutwrightFakes'
// FakeSMTPServer.
package smtpserver

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

// The one account.
const (
	User     = "jk@example.org"
	Password = "secret"
)

// Options is how a fake server behaves.
type Options struct {
	// StartTLS offers STARTTLS, upgrading with STARTTLSConfig.
	StartTLS       bool
	STARTTLSConfig *tls.Config
	// TLS serves TLS from the first byte.
	TLS *tls.Config
	// SMTPUTF8 offers SMTPUTF8 (RFC 6531).
	SMTPUTF8 bool
	// RejectRecipient is refused with RejectCode (550, the default: for good; 450: try later).
	RejectRecipient string
	RejectCode      int
	// GreetingCode and EHLOCode other than 220 and 250 refuse the session itself.
	GreetingCode, EHLOCode int
	// AuthRefusal, when set, is the reply every AUTH gets, whatever it carries (as Exchange Online
	// answers a mailbox with SMTP AUTH off); "\r\n" in it makes more lines.
	AuthRefusal string
	// RefuseTokensWith, when set, is the final reply to a refused token once its error challenge is
	// answered; DropAfterChallenge goes without a reply instead.
	RefuseTokensWith   string
	DropAfterChallenge bool
}

// Message is one message the server took.
type Message struct {
	From string
	To   []string
	Data []byte
}

// Server is a running fake.
type Server struct {
	o Options
	l *fakes.Listener

	mu             sync.Mutex
	authAttempts   int
	oauthTokens    map[string]string
	tokenAttempts  []fakes.TokenAttempt
	password       string
	ehloLines      []string
	greeting       []string
	received       []Message
	mailParameters []string
	refusedOnce    map[string]int
	refusedSenders map[string]int
	resets         int
	onMailFrom     func()
	onAccepted     func(data []byte)
	stripStartTLS  bool
	dropAfterData  bool
}

// Start runs a fake for the length of the test.
func Start(t testing.TB, o Options) *Server {
	t.Helper()
	if o.RejectCode == 0 {
		o.RejectCode = 550
	}
	if o.GreetingCode == 0 {
		o.GreetingCode = 220
	}
	if o.EHLOCode == 0 {
		o.EHLOCode = 250
	}
	s := &Server{o: o, oauthTokens: map[string]string{}, password: Password, refusedOnce: map[string]int{}, refusedSenders: map[string]int{}}
	s.l = fakes.Listen(t, fakes.Options{TLS: o.TLS}, s.serve)
	return s
}

// Host is the address the fake listens on.
func (s *Server) Host() string { return s.l.Host() }

// Port is the port the system chose.
func (s *Server) Port() uint16 { return s.l.Port() }

// AuthAttempts is how many AUTH commands came.
func (s *Server) AuthAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authAttempts
}

// TokenAttempts are the XOAUTH2 sign-ins received.
func (s *Server) TokenAttempts() []fakes.TokenAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tokenAttempts)
}

// Received are the messages taken.
func (s *Server) Received() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

// MailParameters is what followed the path of each MAIL FROM, such as SMTPUTF8; "" when nothing did.
func (s *Server) MailParameters() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.mailParameters)
}

// AcceptToken accepts this access token for the address over XOAUTH2 and offers XOAUTH2 from now on.
func (s *Server) AcceptToken(token, address string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthTokens[address] = token
}

func line(c *fakes.Conn, format string, args ...any) { _ = c.WriteLine(fmt.Sprintf(format, args...)) }

type envelope struct {
	from string
	to   []string
}

func (s *Server) serve(c *fakes.Conn) {
	s.mu.Lock()
	greeting := slices.Clone(s.greeting)
	s.mu.Unlock()
	switch {
	case greeting != nil:
		for _, g := range greeting {
			_ = c.WriteLine(g)
		}
	case s.o.GreetingCode == 220:
		line(c, "220 fake.example ESMTP ready")
	default:
		line(c, "%d No service", s.o.GreetingCode)
	}
	var env envelope
	for {
		text, err := c.ReadLine()
		if err != nil || !s.handle(text, c, &env) {
			return
		}
	}
}

// handle answers one command; false closes the connection.
func (s *Server) handle(text string, c *fakes.Conn, env *envelope) bool {
	upper := strings.ToUpper(text)
	switch {
	case strings.HasPrefix(upper, "EHLO"):
		s.ehlo(c)
	case strings.HasPrefix(upper, "AUTH "):
		s.authenticate(text, c)
	case upper == "STARTTLS":
		s.mu.Lock()
		offered := s.o.StartTLS && !s.stripStartTLS
		s.mu.Unlock()
		if !offered || s.o.STARTTLSConfig == nil {
			line(c, "502 Not offered")
			return true
		}
		line(c, "220 Go ahead")
		if c.StartTLS(s.o.STARTTLSConfig) != nil {
			return false
		}
	case strings.HasPrefix(upper, "MAIL FROM:"):
		from := path(text[10:])
		s.mu.Lock()
		s.mailParameters = append(s.mailParameters, parameters(text[10:]))
		code, refused := s.refusedSenders[strings.ToLower(from)]
		onMailFrom := s.onMailFrom
		s.mu.Unlock()
		if onMailFrom != nil {
			onMailFrom()
		}
		if refused {
			*env = envelope{}
			line(c, "%d 5.7.1 Sender not allowed", code)
			return true
		}
		*env = envelope{from: from}
		line(c, "250 OK")
	case strings.HasPrefix(upper, "RCPT TO:"):
		s.offer(path(text[8:]), env, c)
	case upper == "DATA":
		line(c, "354 Go ahead")
		data, ok := readData(c)
		if !ok {
			return false
		}
		s.mu.Lock()
		drop := s.dropAfterData
		if !drop {
			s.received = append(s.received, Message{From: env.from, To: slices.Clone(env.to), Data: data})
		}
		accepted := s.onAccepted
		s.mu.Unlock()
		if accepted != nil && !drop {
			accepted(data)
		}
		if drop {
			return false // gone without a word: the client cannot know whether it was taken
		}
		line(c, "250 Queued")
	case upper == "QUIT":
		line(c, "221 Bye")
		return false
	case upper == "RSET":
		*env = envelope{}
		s.mu.Lock()
		s.resets++
		s.mu.Unlock()
		line(c, "250 OK")
	case upper == "NOOP":
		line(c, "250 OK")
	default:
		line(c, "500 Unknown command")
	}
	return true
}

func (s *Server) offer(recipient string, env *envelope, c *fakes.Conn) {
	s.mu.Lock()
	code, once := s.refusedOnce[recipient]
	delete(s.refusedOnce, recipient)
	reject, rejectCode := s.o.RejectRecipient, s.o.RejectCode
	s.mu.Unlock()
	switch {
	case once:
		line(c, "%d 4.2.0 Try later", code)
	case recipient != "" && recipient == reject:
		if rejectCode >= 500 {
			line(c, "%d 5.1.1 No such mailbox", rejectCode)
		} else {
			line(c, "%d 4.2.0 Try later", rejectCode)
		}
	default:
		env.to = append(env.to, recipient)
		line(c, "250 OK")
	}
}

func (s *Server) ehlo(c *fakes.Conn) {
	if s.o.EHLOCode != 250 {
		line(c, "%d Not now", s.o.EHLOCode)
		return
	}
	s.mu.Lock()
	lines := slices.Clone(s.ehloLines)
	if lines == nil {
		auth := "AUTH PLAIN LOGIN"
		if len(s.oauthTokens) > 0 {
			auth += " XOAUTH2"
		}
		lines = []string{"fake.example", auth, "8BITMIME"}
	}
	if s.o.StartTLS && !s.stripStartTLS {
		lines = append(lines, "STARTTLS")
	}
	s.mu.Unlock()
	if s.o.SMTPUTF8 {
		lines = append(lines, "SMTPUTF8")
	}
	for i, l := range lines {
		sep := "-"
		if i == len(lines)-1 {
			sep = " "
		}
		line(c, "250%s%s", sep, l)
	}
}

func decode(b64 string) (string, bool) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	return string(b), err == nil
}

func (s *Server) authenticate(text string, c *fakes.Conn) {
	s.mu.Lock()
	s.authAttempts++
	tokens := len(s.oauthTokens) > 0
	password := s.password
	s.mu.Unlock()
	if s.o.AuthRefusal != "" {
		line(c, "%s", s.o.AuthRefusal)
		return
	}
	upper := strings.ToUpper(text)
	if strings.HasPrefix(upper, "AUTH XOAUTH2") && tokens {
		s.authenticateToken(strings.TrimSpace(text[12:]), c)
		return
	}
	accepted := false
	switch {
	case strings.HasPrefix(upper, "AUTH PLAIN"):
		got, ok := decode(text[10:])
		accepted = ok && got == "\x00"+User+"\x00"+password
	case upper == "AUTH LOGIN":
		line(c, "334 VXNlcm5hbWU6")
		raw, _ := c.ReadLine()
		name, _ := decode(raw)
		line(c, "334 UGFzc3dvcmQ6")
		raw, _ = c.ReadLine()
		word, _ := decode(raw)
		accepted = name == User && word == password
	}
	if accepted {
		line(c, "235 Authenticated")
	} else {
		line(c, "535 Authentication failed")
	}
}

// authenticateToken: a refused token gets the base64 JSON challenge, then 535 once answered.
func (s *Server) authenticateToken(initial string, c *fakes.Conn) {
	response := initial
	if response == "" {
		line(c, "334 ")
		response, _ = c.ReadLine()
	}
	user, token, ok := fakes.DecodeXOAuth2(response)
	s.mu.Lock()
	accepted := ok && s.oauthTokens[user] == token
	s.tokenAttempts = append(s.tokenAttempts, fakes.TokenAttempt{User: user, Accepted: accepted, InitialResponse: initial != ""})
	s.mu.Unlock()
	if !accepted {
		line(c, "334 %s", fakes.XOAuth2ErrorChallenge)
		_, _ = c.ReadLine()
		switch {
		case s.o.DropAfterChallenge:
			_ = c.Close()
		case s.o.RefuseTokensWith != "":
			line(c, "%s", s.o.RefuseTokensWith)
		default:
			line(c, "535 5.7.3 Authentication unsuccessful")
		}
		return
	}
	line(c, "235 2.7.0 Authentication successful")
}

// readData reads lines up to the lone dot, leading dots undone, each ended by CR LF.
func readData(c *fakes.Conn) ([]byte, bool) {
	var data []byte
	for {
		l, err := c.ReadLine()
		if err != nil {
			return nil, false
		}
		if l == "." {
			return data, true
		}
		data = append(data, strings.TrimPrefix(l, ".")...)
		data = append(data, '\r', '\n')
		if len(data) > 64<<20 {
			return nil, false
		}
	}
}

// parameters is what follows the path's closing bracket, trimmed.
func parameters(text string) string {
	i := strings.LastIndexByte(text, '>')
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(text[i+1:])
}

// path is the address inside <...>.
func path(text string) string {
	open, close := strings.IndexByte(text, '<'), strings.LastIndexByte(text, '>')
	if open < 0 || close <= open {
		return strings.TrimSpace(text)
	}
	return text[open+1 : close]
}
