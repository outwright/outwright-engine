// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The session tests of Tests/OutwrightIMAPTests/ClientTests.swift (connect, capabilities, login,
// folders, namespaces, special-use and the fallback by name), and the session's own.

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

func TestLogsInListsAndSelects(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Sent", `\Sent`)
	s.AddFolder("Skr&AOQ-ppost", "")
	s.AddFolder("Projekt", "")
	s.SetUIDValidity("INBOX", 777)
	s.Deliver(message("one"), "INBOX")
	s.Deliver(message("two"), "INBOX")
	c := signedIn(t, s)
	if !c.Capabilities()["IDLE"] {
		t.Fatalf("capabilities %v", c.Capabilities())
	}
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := folderBy(folders, func(f Folder) bool { return f.Role == RoleInbox }); f.Path != "INBOX" {
		t.Fatalf("inbox %+v", f)
	}
	if f, _ := folderBy(folders, func(f Folder) bool { return f.Role == RoleSent }); f.Path != "Sent" {
		t.Fatalf("sent %+v", f)
	}
	junk, ok := folderBy(folders, func(f Folder) bool { return f.Role == RoleJunk })
	if !ok || junk.Name != "Skräppost" || junk.Path != "Skr&AOQ-ppost" {
		t.Fatalf("junk %+v", junk)
	}
	if f, _ := folderBy(folders, func(f Folder) bool { return f.Path == "Projekt" }); f.Role != RoleOther {
		t.Fatalf("projekt %+v", f)
	}

	status, err := c.Select(bg, "INBOX")
	if err != nil || status.UIDValidity != 777 || status.Exists != 2 || status.UIDNext != 3 {
		t.Fatalf("status %+v, %v", status, err)
	}
	// Paths are wire paths: the one LIST gave selects, the display name does not.
	if st, err := c.Select(bg, junk.Path); err != nil || st.Exists != 0 {
		t.Fatalf("junk %+v, %v", st, err)
	}
	for _, name := range []string{"Skräppost", "Nowhere"} {
		if _, err := c.Select(bg, name); !is(err, KindFolderMissing, name) {
			t.Fatalf("select %s: %v", name, err)
		}
	}
}

func TestWrongPasswordIsAuthenticationFailedWithoutThePassword(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := connected(t, s)
	err := c.Login(bg, imapserver.User, secret(`wrong"pass`))
	if kindOf(err) != KindAuthenticationFailed {
		t.Fatalf("got %v", err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if strings.Contains(fmt.Sprintf(format, err), "wrong") {
			t.Fatalf("%s shows the password: %s", format, fmt.Sprintf(format, err))
		}
	}
	if s.LoginAttempts() != 1 {
		t.Fatalf("%d login attempts", s.LoginAttempts())
	}
}

func TestStartTLSNotOfferedRefusedBeforeLogin(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	_, err := Connect(bg, endpointOf(s, lineconn.StartTLS), lineconn.Options{})
	if kindOf(err) != KindStartTLSNotOffered || s.LoginAttempts() != 0 {
		t.Fatalf("got %v, %d login attempts", err, s.LoginAttempts())
	}
}

func TestStrippedStartTLSIsRefusedBeforeTheLogin(t *testing.T) {
	ca := fakes.NewCA(t)
	s := imapserver.Start(t, imapserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
	s.StripStartTLS()
	_, err := Connect(bg, endpointOf(s, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()})
	if kindOf(err) != KindStartTLSNotOffered || s.LoginAttempts() != 0 {
		t.Fatalf("got %v, %d login attempts", err, s.LoginAttempts())
	}
}

func TestSignsInOverStartTLSAndOverTLS(t *testing.T) {
	ca := fakes.NewCA(t)
	upgrading := imapserver.Start(t, imapserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
	encrypted := imapserver.Start(t, imapserver.Options{TLS: ca.ServerConfig(t)})
	for _, run := range []struct {
		s   *imapserver.Server
		sec lineconn.Security
	}{{upgrading, lineconn.StartTLS}, {encrypted, lineconn.TLS}} {
		c, err := Connect(bg, endpointOf(run.s, run.sec), lineconn.Options{RootCAs: ca.Pool()})
		if err != nil {
			t.Fatal(err)
		}
		if c.Capabilities()["STARTTLS"] || c.Capabilities()["LOGINDISABLED"] {
			t.Fatalf("%s: capabilities from before TLS kept: %v", run.sec, c.Capabilities())
		}
		if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
			t.Fatalf("%s: %v", run.sec, err)
		}
		if folders, err := c.ListFolders(bg); err != nil || len(folders) == 0 {
			t.Fatalf("%s: %v, %v", run.sec, folders, err)
		}
		c.Logout(bg)
	}
}

func TestCreatesFoldersFromDisplayNamesAndStripsLineBreaks(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	for _, name := range []string{"Kvitton", "Skräppost", "R&D", "Evil\r\nA9 DELETE INBOX"} {
		if err := c.Create(bg, name); err != nil {
			t.Fatal(err)
		}
	}
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Path)
	}
	for _, want := range []string{"Kvitton", "Skr&AOQ-ppost", "R&-D", "EvilA9 DELETE INBOX", "INBOX"} {
		if !slices.Contains(paths, want) {
			t.Fatalf("%q missing from %q", want, paths)
		}
	}
	if f, _ := folderBy(folders, func(f Folder) bool { return f.Path == "R&-D" }); f.Name != "R&D" {
		t.Fatalf("R&D named %q", f.Name)
	}
}

func TestAFolderNameCannotInjectACommand(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	names := []string{`a"b\c`, "x\r\nA9 DELETE INBOX", `Ö "q" \ å`}
	for _, name := range names {
		if err := c.Create(bg, name); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
	}
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`a"b\c`, "xA9 DELETE INBOX", `Ö "q" \ å`, "INBOX"} {
		f, ok := folderBy(folders, func(f Folder) bool { return f.Name == want })
		if !ok {
			t.Fatalf("%q not listed back: %+v", want, folders)
		}
		if _, err := c.Select(bg, f.Path); err != nil {
			t.Fatalf("select %q: %v", f.Path, err)
		}
	}
	if len(folders) != 4 {
		t.Fatalf("folders %+v", folders)
	}
}

func TestCreateTakesAnExistingFolderAndThrowsOtherRefusals(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.KeepFoldersUnderInbox(true)
	s.AddFolder("INBOX.Archive", "")
	c := signedIn(t, s)
	if err := c.Create(bg, "INBOX.Archive"); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(bg, "Archive"); err == nil {
		t.Fatal("a refused CREATE succeeded")
	}
}

func TestReadsThePersonalNamespaceOnce(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.KeepFoldersUnderInbox(true)
	c := signedIn(t, s)
	for range 2 {
		ns, err := c.PersonalNamespace(bg)
		if err != nil || ns == nil || *ns != (Namespace{Prefix: "INBOX.", Delimiter: "."}) {
			t.Fatalf("namespace %+v, %v", ns, err)
		}
	}
	if n := countServed(s, "NAMESPACE"); n != 1 {
		t.Fatalf("NAMESPACE asked %d times", n)
	}

	plain := signedIn(t, imapserver.Start(t, imapserver.Options{}))
	if ns, err := plain.PersonalNamespace(bg); err != nil || ns != nil {
		t.Fatalf("without NAMESPACE: %+v, %v", ns, err)
	}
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

func TestDroppedConnectionIsReportedAsClosedAndStaysClosed(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	// Signing in takes two commands (LOGIN, ENABLE); the next one finds the connection gone.
	s.DropNextConnection(2)
	c := signedIn(t, s)
	if _, err := c.Select(bg, "INBOX"); !isClosed(err) {
		t.Fatalf("select: %v", err)
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("list: %v", err)
	}
}

func TestATaggedAnswerToAnotherTagIsAnError(t *testing.T) {
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "LIST") {
			return []string{"A9999 OK not yours", tag + " OK done"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if _, err := c.ListFolders(bg); kindOf(err) != KindProtocolViolation {
		t.Fatalf("got %v", err)
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestAGreetingThatIsNotAStatusIsRefused(t *testing.T) {
	for _, greeting := range []string{"* CAPABILITY IMAP4rev1", "A1 OK hello", "+ go on", "* NO busy"} {
		e := scripted(t, []string{greeting}, nil)
		if _, err := connectWith(bg, e, lineconn.Options{}, quick()); kindOf(err) != KindProtocolViolation {
			t.Fatalf("%q: %v", greeting, err)
		}
	}
	e := scripted(t, []string{"* BYE [ALERT] Too many connections"}, nil)
	if _, err := connectWith(bg, e, lineconn.Options{}, quick()); !is(err, KindNo, "Too many connections") {
		t.Fatalf("BYE: %v", err)
	}
}

// A context that ends while the greeting is awaited ends the connect then: a server that takes the
// connection and never speaks does not hold it for the read timeout (here past the test's limit).
func TestAnEndedContextEndsTheWaitForTheGreeting(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	at, _ := l.Addr().(*net.TCPAddr)
	ctx := &greetingContext{deadlineContext: newDeadlineContext()}
	tm := defaultTiming()
	tm.perRead, tm.response = 2*wait.Limit, 2*wait.Limit
	connected := make(chan error, 1)
	go func() {
		_, err := connectWith(ctx, lineconn.Endpoint{Host: "127.0.0.1", Port: uint16(at.Port), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{}, tm)
		connected <- err
	}()
	wait.Until(t, "the connect to wait for the greeting", func() bool { return ctx.watched.Load() > 0 })
	ctx.end()
	if err := wait.Recv(t, "the connect to end with its context", connected); err == nil {
		t.Fatal("connected to a server that never greeted")
	}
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
