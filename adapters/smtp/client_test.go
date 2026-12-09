// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The tests of Tests/OutwrightSMTPTests/ClientTests.swift.

var message = []byte("From: jk@example.org\r\nTo: a@example.org\r\nSubject: Hi\r\n\r\nHello\r\n")

func endpoint(s *smtpserver.Server, sec lineconn.Security) lineconn.Endpoint {
	return lineconn.Endpoint{Host: s.Host(), Port: s.Port(), Security: sec}
}

func password(p string) Credential { return Credential{Password: model.NewSecret(p)} }

func sendTo(s *smtpserver.Server, data []byte, from string, to []string, cred Credential) error {
	return Send(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", cred, from, to, data)
}

func kind(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

func TestSendsMessageToAllRecipients(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	to := []string{"a@example.org", "b@example.org", "c@example.org"}
	if err := sendTo(s, message, "jk@example.org", to, password("secret")); err != nil {
		t.Fatal(err)
	}
	r := s.Received()
	if len(r) != 1 || r[0].From != "jk@example.org" || !slices.Equal(r[0].To, to) || string(r[0].Data) != string(message) {
		t.Fatalf("received %+v", r)
	}
}

func TestDotStuffsLinesStartingWithDot(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, []byte("Subject: x\r\n\r\n.hidden\r\n..two\r\n.\r\nend"), "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if got := string(s.Received()[0].Data); got != "Subject: x\r\n\r\n.hidden\r\n..two\r\n.\r\nend\r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStartTLSNotOfferedRefusedBeforeAuth(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	err := Send(context.Background(), endpoint(s, lineconn.StartTLS), lineconn.Options{}, "jk@example.org", password("secret"), "jk@example.org", []string{"a@example.org"}, message)
	if kind(err) != KindStartTLSNotOffered || s.AuthAttempts() != 0 {
		t.Fatalf("got %v, %d auth attempts", err, s.AuthAttempts())
	}
}

func TestStrippedStartTLSIsRefusedBeforeAUTH(t *testing.T) {
	ca := fakes.NewCA(t)
	s := smtpserver.Start(t, smtpserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
	s.StripStartTLS()
	err := Send(context.Background(), endpoint(s, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", password("secret"), "jk@example.org", []string{"a@example.org"}, message)
	if kind(err) != KindStartTLSNotOffered || s.AuthAttempts() != 0 {
		t.Fatalf("got %v, %d auth attempts", err, s.AuthAttempts())
	}
}

func TestSendsOverStartTLSAndTLS(t *testing.T) {
	ca := fakes.NewCA(t)
	s := smtpserver.Start(t, smtpserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
	if err := Send(context.Background(), endpoint(s, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", password("secret"), "jk@example.org", []string{"a@example.org"}, message); err != nil {
		t.Fatalf("STARTTLS: %v", err)
	}
	tlsServer := smtpserver.Start(t, smtpserver.Options{TLS: ca.ServerConfig(t)})
	if err := Send(context.Background(), endpoint(tlsServer, lineconn.TLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", password("secret"), "jk@example.org", []string{"a@example.org"}, message); err != nil {
		t.Fatalf("TLS: %v", err)
	}
	if len(s.Received()) != 1 || len(tlsServer.Received()) != 1 {
		t.Fatal("not received")
	}
}

func TestRejectedRecipientThrowsWithCode(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org"})
	err := sendTo(s, message, "jk@example.org", []string{"a@example.org", "x@example.org"}, password("secret"))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindRecipientRejected || e.Code != 550 || len(e.Text) > 200 || e.Recipient != "x@example.org" {
		t.Fatalf("got %v", err)
	}
	if len(s.Received()) != 0 {
		t.Fatal("sent anyway")
	}
}

func TestStripsCRLFFromEnvelope(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "a@example.org\r\nRCPT TO:<evil@example.org>", []string{"b@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if r := s.Received(); len(r) != 1 || !slices.Equal(r[0].To, []string{"b@example.org"}) {
		t.Fatalf("received %+v", r)
	}
}

func TestWrongPasswordIsAuthenticationFailedWithoutThePassword(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("hunter2-wrong"))
	if kind(err) != KindAuthenticationFailed || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "hunter2") {
		t.Fatalf("got %v", err)
	}
}

func TestNoRecipientsIsRefused(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", nil, password("secret")); kind(err) != KindNoRecipients {
		t.Fatalf("got %v", err)
	}
}

func TestARecipientThatIsNoAddressRefusesTheWholeMessage(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org", "<\r\n>"}, password("secret")); kind(err) != KindInvalidRecipient || len(s.Received()) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestSignInCheckSendsNoMessage(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := SignIn(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", password("secret")); err != nil {
		t.Fatal(err)
	}
	if s.AuthAttempts() != 1 || len(s.Received()) != 0 {
		t.Fatalf("%d attempts, %d received", s.AuthAttempts(), len(s.Received()))
	}
}

func TestSignInCheckWithWrongPasswordFails(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := SignIn(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", password("wrong")); kind(err) != KindAuthenticationFailed {
		t.Fatalf("got %v", err)
	}
}

func TestARecipientLongerThanAPathRefusesTheWholeMessage(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org", strings.Repeat("a", 250) + "@example.org"}, password("secret")); kind(err) != KindInvalidRecipient || len(s.Received()) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestAPasswordWithALineBreakSignsIn(t *testing.T) {
	for _, lines := range [][]string{nil, {"fake.example", "AUTH LOGIN"}} {
		s := smtpserver.Start(t, smtpserver.Options{})
		s.AcceptPassword("se\r\ncret")
		if lines != nil {
			s.Announce(lines)
		}
		if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("se\r\ncret")); err != nil || len(s.Received()) != 1 {
			t.Fatalf("%v: %v", lines, err)
		}
	}
}

func TestAPasswordWithNULIsNeverSent(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("se\x00cret")); kind(err) != KindAuthenticationFailed || s.AuthAttempts() != 0 {
		t.Fatalf("got %v, %d attempts", err, s.AuthAttempts())
	}
}

func TestAuthMethodsAreReadFromEveryEHLOLine(t *testing.T) {
	got := authMethods([]string{"FAKE.EXAMPLE", "AUTH=X-UNKNOWN", "AUTH PLAIN LOGIN", "SIZE 1000"})
	if !got["X-UNKNOWN"] || !got["PLAIN"] || !got["LOGIN"] || len(got) != 3 {
		t.Fatalf("got %v", got)
	}
}

func TestAuthMethodsOnAnyEHLOLineCount(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.Announce([]string{"fake.example", "AUTH=X-UNKNOWN", "AUTH PLAIN LOGIN"})
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil || len(s.Received()) != 1 {
		t.Fatal(err)
	}
}

func refusal(t *testing.T, greeting []string) error {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.Greet(greeting)
	return sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret"))
}

func TestAReplyOfMoreThanAHundredLinesIsRefused(t *testing.T) {
	lines := append(slices.Repeat([]string{"220-hello"}, 150), "220 ready")
	if err := refusal(t, lines); !errors.Is(err, ErrReplyTooLong) {
		t.Fatalf("got %v", err)
	}
}

func TestAReplyWithoutAThreeDigitCodeIsRefused(t *testing.T) {
	for _, g := range [][]string{{"2x0 hello"}, {"22"}} {
		if err := refusal(t, g); !errors.Is(err, ErrMalformedReply) {
			t.Fatalf("%v: %v", g, err)
		}
	}
}

func TestAnOverlongReplyLineIsRefused(t *testing.T) {
	if err := refusal(t, []string{"220 " + strings.Repeat("x", 10_000)}); !errors.Is(err, lineconn.ErrLineTooLong) {
		t.Fatalf("got %v", err)
	}
}

func TestAMessageWithBareLineFeedsGoesWithCRLF(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, []byte("Subject: x\n\none\n.two\nend"), "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if got := string(s.Received()[0].Data); got != "Subject: x\r\n\r\none\r\n.two\r\nend\r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestNoReplyAfterDataIsRetryable(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.DropAfterData()
	err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret"))
	var e *Error
	if !errors.As(err, &e) || !e.Retryable() {
		t.Fatalf("got %v", err)
	}
}

// A send whose reply to the message's data never came may have been taken; one that failed before
// cannot have been.
func TestOnlyALostReplyToTheDataMayHaveBeenTaken(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.DropAfterData()
	var e *Error
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret")); !errors.As(err, &e) || !e.MayHaveBeenTaken() {
		t.Fatalf("no reply to the data: %v", err)
	}
	refused := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org", RejectCode: 450})
	if err := sendTo(refused, message, "jk@example.org", []string{"x@example.org"}, password("secret")); !errors.As(err, &e) || e.MayHaveBeenTaken() {
		t.Fatalf("a recipient refused: %v", err)
	}
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("wrong")); !errors.As(err, &e) || e.MayHaveBeenTaken() {
		t.Fatalf("a sign-in refused: %v", err)
	}
}

func TestAPermanentRefusalIsNotRetryable(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org", RejectCode: 550})
	var e *Error
	if err := sendTo(s, message, "jk@example.org", []string{"x@example.org"}, password("secret")); !errors.As(err, &e) || e.Retryable() {
		t.Fatalf("got %v", err)
	}
	later := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org", RejectCode: 450})
	if err := sendTo(later, message, "jk@example.org", []string{"x@example.org"}, password("secret")); !errors.As(err, &e) || !e.Retryable() {
		t.Fatalf("a 450 is worth another try: %v", err)
	}
}

// Only a refusal of the message itself is final; anything else keeps the message for another try,
// as the app's queue does.
func TestOnlyARefusedMessageIsFinal(t *testing.T) {
	for _, c := range []struct {
		e     *Error
		final bool
	}{
		{&Error{Kind: KindAuthenticationFailed}, false}, {&Error{Kind: KindStartTLSNotOffered}, false},
		{&Error{Kind: KindXOAuth2NotOffered}, false}, {&Error{Kind: KindRejected, Code: 221}, false},
		{&Error{Kind: KindRejected, Code: 451}, false}, {&Error{Kind: KindRecipientRejected, Code: 450}, false},
		{&Error{Kind: KindRejected, Code: 552}, true}, {&Error{Kind: KindRecipientRejected, Code: 550}, true},
		{&Error{Kind: KindNoRecipients}, true}, {&Error{Kind: KindInvalidRecipient}, true}, {&Error{Kind: KindSMTPUTF8NotOffered}, true},
	} {
		if c.e.Retryable() == c.final {
			t.Errorf("%v: retryable %v", c.e, c.e.Retryable())
		}
	}
	s := smtpserver.Start(t, smtpserver.Options{})
	var e *Error
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("wrong")); !errors.As(err, &e) || !e.Retryable() {
		t.Fatalf("a wrong password: %v", err)
	}
}

// A server that echoes the AUTH line it refuses never puts the credential in the error.
func TestAnEchoedAUTHLineStaysOutOfTheError(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_ = c.WriteLine("220 ready")
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			switch {
			case strings.HasPrefix(line, "EHLO"):
				_ = c.WriteLine("250-fake.example")
				_ = c.WriteLine("250 AUTH PLAIN")
			default:
				_ = c.WriteLine("500 5.5.1 Unknown command '" + line + "'")
			}
		}
	})
	err := Send(context.Background(), lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{},
		"jk@example.org", password("hunter2"), "jk@example.org", []string{"a@example.org"}, message)
	text := fmt.Sprintf("%v %+v %#v", err, err, err)
	if err == nil || strings.Contains(text, "hunter2") || strings.Contains(text, "AGprQGV4YW1wbGUub3JnAGh1bnRlcjI") {
		t.Fatalf("got %s", text)
	}
}

func TestACredentialIsExactlyOneOfTheTwo(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.AcceptToken(token, "jk@example.org")
	for _, cred := range []Credential{{}, {Password: model.NewSecret("secret"), AccessToken: model.NewSecret(token)}} {
		if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, cred); kind(err) != KindAuthenticationFailed {
			t.Fatalf("got %v", err)
		}
	}
	if s.AuthAttempts() != 0 || len(s.TokenAttempts()) != 0 {
		t.Fatal("a credential was sent")
	}
}

// A context that ends before the session is set up ends the send then: a server that takes the
// connection and never greets does not hold it for the read timeout, and nothing is sent.
func TestAnEndedContextEndsTheWaitForTheGreeting(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	accepted := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			accepted <- struct{}{}
		}
	}()
	at, _ := l.Addr().(*net.TCPAddr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := sending(ctx, lineconn.Endpoint{Host: "127.0.0.1", Port: uint16(at.Port), Security: lineconn.PlainLoopbackOnly},
		lineconn.Options{Timeout: 2 * wait.Limit})
	wait.Recv(t, "the connection is taken", accepted)
	cancel()
	if err := wait.Recv(t, "the send ends", sent); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestAQuotedLocalPartGoesInThePathWithItsSpaces(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, `"j k"@example.org`, []string{`"a b"@example.org`, ` "c\"d" @ example.org`}, password("secret")); err != nil {
		t.Fatal(err)
	}
	r := s.Received()
	if len(r) != 1 || r[0].From != `"j k"@example.org` || !slices.Equal(r[0].To, []string{`"a b"@example.org`, `"c\"d"@example.org`}) {
		t.Fatalf("received %+v", r)
	}
}

func TestAQuotedLocalPartLosesItsLineBreaks(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", []string{"\"a\r\nRCPT TO:<evil@example.org> b\"@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if r := s.Received(); len(r) != 1 || !slices.Equal(r[0].To, []string{`"aRCPT TO:<evil@example.org> b"@example.org`}) {
		t.Fatalf("received %+v", r)
	}
}

// A control byte in a recipient, outside a quoted local part or in one, never reaches RCPT TO.
func TestARecipientWithAControlByteRefusesTheWholeMessage(t *testing.T) {
	for _, r := range []string{"a\x01b@example.org", "a@exa\x7fmple.org", "\"a\tb\"@example.org", "\"a\x1bb\"@example.org"} {
		s := smtpserver.Start(t, smtpserver.Options{})
		if err := sendTo(s, message, "jk@example.org", []string{"a@example.org", r}, password("secret")); kind(err) != KindInvalidRecipient || len(s.Received()) != 0 {
			t.Fatalf("%q: got %v", r, err)
		}
	}
}

func checkSender(s *smtpserver.Server, from string) error {
	return CheckSender(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", password("secret"), from, "jk@example.org")
}

func TestCheckSenderNoData(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.RefuseSender("other@example.org", 553)
	if err := checkSender(s, "info@example.org"); err != nil {
		t.Fatal(err)
	}
	var e *Error
	if err := checkSender(s, "Other@example.org"); !errors.As(err, &e) || e.Kind != KindRejected || e.Code != 553 {
		t.Fatalf("got %v", err)
	}
	if len(s.Received()) != 0 || s.Resets() != 1 {
		t.Fatalf("%d received, %d resets", len(s.Received()), s.Resets())
	}
}

func TestCheckSenderRecipientRefused(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "jk@example.org"})
	var e *Error
	if err := checkSender(s, "info@example.org"); !errors.As(err, &e) || e.Kind != KindRecipientRejected {
		t.Fatalf("got %v", err)
	}
}

func TestCheckSenderNotAnAddress(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := checkSender(s, "a@example.org>\r\nDATA"); kind(err) != KindInvalidRecipient || s.AuthAttempts() != 0 {
		t.Fatalf("got %v", err)
	}
}
