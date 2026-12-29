// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

const sample = "From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: Hello\r\n" +
	"Date: Fri, 6 Nov 2026 10:00:00 +0000\r\nMessage-ID: <1@example.org>\r\n\r\nHi there.\r\n"

// client is a raw IMAP client for the tests.
type client struct {
	t    *testing.T
	nc   net.Conn
	r    *bufio.Reader
	next int
}

func dial(t *testing.T, s *Server, cfg *tls.Config) *client {
	t.Helper()
	address := net.JoinHostPort(s.Host(), strconv.Itoa(int(s.Port())))
	var nc net.Conn
	var err error
	if cfg != nil {
		nc, err = tls.Dial("tcp", address, cfg)
	} else {
		nc, err = net.Dial("tcp", address)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	// A hang guard: a read or write that never ends fails the test.
	_ = nc.SetDeadline(time.Now().Add(wait.Limit))
	c := &client{t: t, nc: nc, r: bufio.NewReader(nc)}
	if greeting := c.line(); !strings.HasPrefix(greeting, "* OK [CAPABILITY ") {
		t.Fatalf("greeting %q", greeting)
	}
	return c
}

func (c *client) line() string {
	c.t.Helper()
	line, err := c.r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

// run sends a command and returns the untagged lines (literals read in) and the tagged one.
func (c *client) run(command string) ([]string, string) {
	c.t.Helper()
	c.next++
	tag := "a" + strconv.Itoa(c.next)
	if _, err := io.WriteString(c.nc, tag+" "+command+"\r\n"); err != nil {
		c.t.Fatal(err)
	}
	var untagged []string
	for {
		line := c.line()
		if n, ok := clientLiteral(line); ok {
			data := make([]byte, n)
			if _, err := io.ReadFull(c.r, data); err != nil {
				c.t.Fatal(err)
			}
			line += "\r\n" + string(data) + c.line()
		}
		if strings.HasPrefix(line, tag+" ") {
			return untagged, strings.TrimPrefix(line, tag+" ")
		}
		untagged = append(untagged, line)
	}
}

func clientLiteral(line string) (int, bool) {
	open := strings.LastIndexByte(line, '{')
	if open < 0 || !strings.HasSuffix(line, "}") {
		return 0, false
	}
	n, err := strconv.Atoi(line[open+1 : len(line)-1])
	return n, err == nil
}

func (c *client) ok(command string) []string {
	c.t.Helper()
	untagged, done := c.run(command)
	if !strings.HasPrefix(done, "OK") {
		c.t.Fatalf("%s: %s", command, done)
	}
	return untagged
}

func (c *client) capabilities() string {
	c.t.Helper()
	for _, line := range c.ok("CAPABILITY") {
		if strings.HasPrefix(line, "* CAPABILITY ") {
			return line
		}
	}
	c.t.Fatal("no CAPABILITY")
	return ""
}

func (c *client) login() {
	c.t.Helper()
	c.ok(`LOGIN "` + User + `" "` + Password + `"`)
}

// open is a session signed in: it upgrades by STARTTLS when the server offers it.
func open(t *testing.T, s *Server, ca *fakes.CA) *client {
	t.Helper()
	c := dial(t, s, nil)
	if strings.Contains(c.capabilities(), " STARTTLS") {
		c.upgrade(ca)
	}
	c.login()
	return c
}

func (c *client) upgrade(ca *fakes.CA) {
	c.t.Helper()
	c.ok("STARTTLS")
	tc := tls.Client(c.nc, &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		c.t.Fatal(err)
	}
	c.nc, c.r = tc, bufio.NewReader(tc)
}

// idle starts IDLE and returns once the server has said it is idling.
func (c *client) idle(s *Server, waitForIt bool) {
	c.t.Helper()
	if _, err := io.WriteString(c.nc, "i1 IDLE\r\n"); err != nil {
		c.t.Fatal(err)
	}
	if got := c.line(); !strings.HasPrefix(got, "+") {
		c.t.Fatalf("IDLE: %q", got)
	}
	if waitForIt {
		s.WaitUntilIdling(c.t)
	}
}

// done ends IDLE.
func (c *client) done() {
	c.t.Helper()
	_, _ = io.WriteString(c.nc, "DONE\r\n")
	if got := c.line(); got != "i1 OK IDLE terminated" {
		c.t.Fatalf("DONE: %q", got)
	}
}

// emptyFolder expunges what the folder holds, through the selected session.
func (c *client) emptyFolder() {
	c.t.Helper()
	c.ok(`STORE 1:* +FLAGS (\Deleted)`)
	c.ok("EXPUNGE")
}

func (c *client) close() {
	c.t.Helper()
	c.ok("LOGOUT")
}

func contains(lines []string, part string) bool {
	for _, line := range lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

// TestTheIMAPFake is the fake IMAP server answering as IMAP does: one server that offers STARTTLS
// carries the whole mailbox story, and two more servers differ by what they are (TLS from the
// first byte, Dovecot's limits).
func TestTheIMAPFake(t *testing.T) {
	ca := fakes.NewCA(t)
	s := Start(t, Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
	s.AddFolder("Sent", `\Sent`)
	uid := s.Deliver([]byte(sample), "INBOX", `\Seen`)

	if !t.Run("STARTTLS is offered and signing in waits for it", func(t *testing.T) {
		c := dial(t, s, nil)
		if !strings.Contains(c.capabilities(), " STARTTLS") {
			t.Fatal("STARTTLS not offered")
		}
		if _, done := c.run(`LOGIN "` + User + `" "` + Password + `"`); !strings.HasPrefix(done, "NO") {
			t.Fatalf("LOGIN before STARTTLS: %s", done)
		}
		c.upgrade(ca)
		if strings.Contains(c.capabilities(), "STARTTLS") {
			t.Fatal("STARTTLS offered after the upgrade")
		}
		before := s.LoginAttempts()
		if _, done := c.run(`LOGIN "` + User + `" "wrong"`); !strings.HasPrefix(done, "NO") {
			t.Fatalf("a wrong password: %s", done)
		}
		c.login()
		if got := s.LoginAttempts() - before; got != 2 {
			t.Fatalf("login attempts %d", got)
		}
		c.close()
	}) {
		return
	}

	if !t.Run("list, select, fetch and store show the mailbox as delivered", func(t *testing.T) {
		c := open(t, s, ca)
		list := c.ok(`LIST "" "*"`)
		if !contains(list, `"INBOX"`) || !contains(list, `(\HasNoChildren \Sent) "/" "Sent"`) {
			t.Fatalf("LIST %q", list)
		}
		selected := c.ok("SELECT INBOX")
		if !contains(selected, "* 1 EXISTS") || !contains(selected, "[UIDNEXT 2]") {
			t.Fatalf("SELECT %q", selected)
		}
		fetched := c.ok("UID FETCH " + u32(uid) + " (FLAGS BODY.PEEK[] BODYSTRUCTURE)")
		if len(fetched) != 1 || !strings.Contains(fetched[0], `FLAGS (\Seen)`) ||
			!strings.Contains(fetched[0], "Subject: Hello") ||
			!strings.Contains(fetched[0], `BODYSTRUCTURE ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 11 1 NIL NIL NIL NIL)`) {
			t.Fatalf("FETCH %q", fetched)
		}
		c.ok("UID STORE 1 +FLAGS (\\Flagged)")
		if got := s.Messages("INBOX")[0].Flags; len(got) != 2 {
			t.Fatalf("flags %v", got)
		}
		c.close()
	}) {
		return
	}

	if !t.Run("IDLE hears a delivery and a message another session appends", func(t *testing.T) {
		idler := open(t, s, ca)
		idler.ok("SELECT INBOX")
		idler.idle(s, true)
		s.Deliver([]byte(sample), "INBOX")
		if got := idler.line(); got != "* 2 EXISTS" {
			t.Fatalf("delivery notice %q", got)
		}
		other := open(t, s, ca)
		other.ok("APPEND INBOX {" + strconv.Itoa(len(sample)) + "+}\r\n" + sample)
		if got := idler.line(); got != "* 3 EXISTS" {
			t.Fatalf("append notice %q", got)
		}
		idler.done()
		idler.close()
		other.close()
	}) {
		return
	}

	if !t.Run("mail that came before IDLE began is reported when it begins", func(t *testing.T) {
		c := open(t, s, ca)
		c.ok("SELECT INBOX")
		s.Deliver([]byte(sample), "INBOX")
		c.idle(s, false)
		if got := c.line(); got != "* 4 EXISTS" {
			t.Fatalf("notice %q", got)
		}
		c.done()
		c.close()
	}) {
		return
	}

	if !t.Run("after mail was expunged a new delivery is still heard when IDLE begins", func(t *testing.T) {
		c := open(t, s, ca)
		c.ok("SELECT INBOX")
		c.emptyFolder()
		s.Deliver([]byte(sample), "INBOX")
		c.idle(s, false)
		if got := c.line(); got != "* 1 EXISTS" {
			t.Fatalf("notice %q", got)
		}
		c.done()
		c.emptyFolder()
		c.close()
	}) {
		return
	}

	if !t.Run("OBJECTID keeps a message's EMAILID when it is copied", func(t *testing.T) {
		s.OfferObjectID()
		s.AddFolder("Archive", `\Archive`)
		id := s.Deliver([]byte(sample), "INBOX")
		c := open(t, s, ca)
		c.ok(`SELECT INBOX`)
		c.ok(`UID COPY ` + u32(id) + ` Archive`)
		copied := s.Messages("Archive")
		if len(copied) != 1 || s.EmailID("Archive", copied[0].UID) != s.EmailID("INBOX", id) {
			t.Fatalf("copy %+v", copied)
		}
		lines := c.ok(`UID FETCH ` + u32(id) + ` (EMAILID)`)
		if !strings.Contains(strings.Join(lines, "\n"), "EMAILID (M") {
			t.Fatalf("fetch %q", lines)
		}
		c.emptyFolder()
		c.close()
	}) {
		return
	}

	if !t.Run("a server that strips STARTTLS hides it", func(t *testing.T) {
		s.StripStartTLS()
		c := dial(t, s, nil)
		if strings.Contains(c.capabilities(), "STARTTLS") {
			t.Fatal("STARTTLS still offered")
		}
		if _, done := c.run("STARTTLS"); !strings.HasPrefix(done, "BAD") {
			t.Fatalf("STARTTLS: %s", done)
		}
		c.close()
	}) {
		return
	}

	if !t.Run("Gmail mode keeps labels as Gmail does", func(t *testing.T) {
		s.BeGmail()
		id := s.Deliver([]byte(sample), "INBOX")
		all := s.Messages(GmailAllMail)
		if len(all) != 1 || s.EmailID("INBOX", id) == 0 || s.EmailID(GmailAllMail, all[0].UID) != s.EmailID("INBOX", id) {
			t.Fatalf("All Mail %+v", all)
		}
		c := open(t, s, ca)
		if caps := c.capabilities(); !strings.Contains(caps, "X-GM-EXT-1") {
			t.Errorf("capabilities %q", caps)
		}
		c.ok(`SELECT INBOX`)
		lines := c.ok(`UID FETCH ` + u32(id) + ` (X-GM-MSGID)`)
		if !strings.Contains(strings.Join(lines, "\n"), "X-GM-MSGID "+u64(s.EmailID("INBOX", id))) {
			t.Errorf("fetch %q", lines)
		}
		c.ok(`UID MOVE ` + u32(id) + ` "[Gmail]/All Mail"`)
		if n, a := len(s.Messages("INBOX")), len(s.Messages(GmailAllMail)); n != 0 || a != 1 {
			t.Errorf("after archive: %d in INBOX, %d in All Mail", n, a)
		}
		s.Deliver([]byte(sample), "Label")
		c.ok(`SELECT "[Gmail]/All Mail"`)
		c.ok(`UID MOVE 1:* "[Gmail]/Bin"`)
		if a, l, b := len(s.Messages(GmailAllMail)), len(s.Messages("Label")), len(s.Messages(GmailBin)); a != 0 || l != 0 || b != 2 {
			t.Errorf("after the Bin: %d in All Mail, %d in Label, %d in Bin", a, l, b)
		}
		c.close()
	}) {
		return
	}

	if !t.Run("TLS from the first byte offers no STARTTLS", func(t *testing.T) {
		direct := Start(t, Options{TLS: ca.ServerConfig(t)})
		c := dial(t, direct, &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"})
		if strings.Contains(c.capabilities(), "STARTTLS") {
			t.Fatal("STARTTLS offered over TLS")
		}
		c.login()
		c.close()
	}) {
		return
	}

	t.Run("Dovecot's connection limit refuses a sign-in past it", func(t *testing.T) {
		limited := Start(t, Options{})
		limited.KeepDovecotLimits(1, 0)
		first := dial(t, limited, nil)
		first.login()
		second := dial(t, limited, nil)
		_, _ = io.WriteString(second.nc, `b1 LOGIN "`+User+`" "`+Password+`"`+"\r\n")
		if got := second.line(); !strings.HasPrefix(got, "* BYE") {
			t.Fatalf("second sign-in %q", got)
		}
		if limited.LimitRefusals() != 1 || limited.PeakSignedIn() != 1 {
			t.Fatalf("refusals %d peak %d", limited.LimitRefusals(), limited.PeakSignedIn())
		}
	})
}
