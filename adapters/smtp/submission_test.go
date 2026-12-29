// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/wiretime"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestSubmission is a series of submissions against fake SMTP servers on loopback: what goes on
// the wire, what is refused before it, how each refusal and each failure is told, and how long a
// reply is waited for.
func TestSubmission(t *testing.T) {
	one := []string{"a@example.org"}
	step := func(name string, f func(t *testing.T)) bool { return t.Run(name, f) }

	if !step("a message goes to every recipient, as the wire wants it", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{})
		to := []string{"a@example.org", "b@example.org", "c@example.org"}
		if err := sendTo(s, message, "jk@example.org", to, password("secret")); err != nil {
			t.Fatal(err)
		}
		if r := s.Received(); len(r) != 1 || r[0].From != "jk@example.org" || !slices.Equal(r[0].To, to) || string(r[0].Data) != string(message) {
			t.Fatalf("received %+v", r)
		}
		// Dot-stuffed, and a bare LF goes as CRLF.
		if err := sendTo(s, []byte("Subject: x\n\n.hidden\n..two\r\n.\r\nend"), "jk@example.org", one, password("secret")); err != nil {
			t.Fatal(err)
		}
		if got := string(s.Received()[1].Data); got != "Subject: x\r\n\r\n.hidden\r\n..two\r\n.\r\nend\r\n" {
			t.Fatalf("got %q", got)
		}
		// A quoted local part goes in the path with its spaces, and loses its line breaks.
		if err := sendTo(s, message, `"j k"@example.org`, []string{`"a b"@example.org`, ` "c\"d" @ example.org`, "\"e\r\nRCPT TO:<x@example.org> f\"@example.org"}, password("secret")); err != nil {
			t.Fatal(err)
		}
		r := s.Received()[2]
		if r.From != `"j k"@example.org` || !slices.Equal(r.To, []string{`"a b"@example.org`, `"c\"d"@example.org`, `"eRCPT TO:<x@example.org> f"@example.org`}) {
			t.Fatalf("received %+v", r)
		}
		// Line breaks in the sender never become a command.
		if err := sendTo(s, message, "a@example.org\r\nRCPT TO:<evil@example.org>", []string{"b@example.org"}, password("secret")); err != nil {
			t.Fatal(err)
		}
		if r := s.Received()[3]; !slices.Equal(r.To, []string{"b@example.org"}) {
			t.Fatalf("received %+v", r)
		}
	}) {
		return
	}

	if !step("a message that needs SMTPUTF8 asks for it only when it must", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{SMTPUTF8: true})
		cases := []struct {
			data []byte
			to   string
			want string
		}{
			{message, "bo@räksmörgås.se", ""},
			{message, "göran@example.org", "SMTPUTF8"},
			{[]byte("From: jk@example.org\r\nCc: göran@example.org\r\n\r\nHello\r\n"), "a@example.org", "SMTPUTF8"},
			{[]byte("Subject: x\r\n\r\nHej på dig\r\n"), "a@example.org", ""},
		}
		for i, c := range cases {
			if err := sendTo(s, c.data, "jk@example.org", []string{c.to}, password("secret")); err != nil {
				t.Fatalf("%d: %v", i, err)
			}
		}
		if got := s.MailParameters(); !slices.Equal(got, []string{"", "SMTPUTF8", "SMTPUTF8", ""}) {
			t.Fatalf("MAIL parameters %q", got)
		}
		// A domain goes as its A-labels, the rest as it is.
		if got := s.Received(); !slices.Equal(got[0].To, []string{"bo@xn--rksmrgs-5wao1o.se"}) || !slices.Equal(got[1].To, []string{"göran@example.org"}) {
			t.Fatalf("recipients %v %v", got[0].To, got[1].To)
		}
		if err := sendTo(s, message, "jk@example.org", []string{"a@" + strings.Repeat("ö", 70) + ".se"}, password("secret")); kind(err) != KindInvalidRecipient {
			t.Fatalf("a domain with no ASCII form: %v", err)
		}
		// A server without it gets no message that needs it, in the recipient, the sender or a header.
		bare := smtpserver.Start(t, smtpserver.Options{})
		for _, c := range []struct {
			data     []byte
			from, to string
		}{
			{message, "jk@example.org", "göran@example.org"},
			{message, "göran@example.org", "a@example.org"},
			{[]byte("From: jk@example.org\r\nTo: göran@example.org\r\n\r\nHello\r\n"), "jk@example.org", "a@example.org"},
		} {
			if err := sendTo(bare, c.data, c.from, []string{c.to}, password("secret")); kind(err) != KindSMTPUTF8NotOffered {
				t.Fatalf("%+v: %v", c, err)
			}
		}
		if len(bare.Received()) != 0 || len(bare.MailParameters()) != 0 {
			t.Fatal("a message went anyway")
		}
	}) {
		return
	}

	if !step("what is refused before the message, and the whole message with it", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org"})
		err := sendTo(s, message, "jk@example.org", []string{"a@example.org", "x@example.org"}, password("secret"))
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindRecipientRejected || e.Code != 550 || len(e.Text) > 200 || e.Recipient != "x@example.org" || len(s.Received()) != 0 {
			t.Fatalf("a rejected recipient: %v", err)
		}
		if err := sendTo(s, message, "jk@example.org", nil, password("secret")); kind(err) != KindNoRecipients {
			t.Fatalf("no recipients: %v", err)
		}
		for _, r := range []string{"<\r\n>", strings.Repeat("a", 250) + "@example.org", "a\x01b@example.org", "a@exa\x7fmple.org", "\"a\tb\"@example.org", "\"a\x1bb\"@example.org"} {
			if err := sendTo(s, message, "jk@example.org", []string{"a@example.org", r}, password("secret")); kind(err) != KindInvalidRecipient || len(s.Received()) != 0 {
				t.Fatalf("%q: %v", r, err)
			}
		}
		// A password with a line break signs in whichever way AUTH is offered; with a NUL it is never sent.
		for _, lines := range [][]string{nil, {"fake.example", "AUTH LOGIN"}, {"fake.example", "AUTH=X-UNKNOWN", "AUTH PLAIN LOGIN"}} {
			br := smtpserver.Start(t, smtpserver.Options{})
			br.AcceptPassword("se\r\ncret")
			if lines != nil {
				br.Announce(lines)
			}
			if err := sendTo(br, message, "jk@example.org", one, password("se\r\ncret")); err != nil || len(br.Received()) != 1 {
				t.Fatalf("%v: %v", lines, err)
			}
		}
		attempts := s.AuthAttempts()
		if err := sendTo(s, message, "jk@example.org", one, password("se\x00cret")); kind(err) != KindAuthenticationFailed || s.AuthAttempts() != attempts {
			t.Fatalf("NUL: %v, %d attempts", err, s.AuthAttempts()-attempts)
		}
		// A credential is exactly one of the two.
		s.AcceptToken(token, "jk@example.org")
		for _, cred := range []Credential{{}, {Password: model.NewSecret("secret"), AccessToken: model.NewSecret(token)}} {
			if err := sendTo(s, message, "jk@example.org", one, cred); kind(err) != KindAuthenticationFailed {
				t.Fatalf("got %v", err)
			}
		}
		if s.AuthAttempts() != attempts || len(s.TokenAttempts()) != 0 {
			t.Fatal("a credential was sent")
		}
	}) {
		return
	}

	if !step("signing in", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{})
		secrets := func(err error, words ...string) {
			t.Helper()
			text := fmt.Sprintf("%v %+v %#v", err, err, err)
			for _, w := range words {
				if strings.Contains(text, w) {
					t.Errorf("%q in the error: %s", w, text)
				}
			}
		}
		err := sendTo(s, message, "jk@example.org", one, password("hunter2-wrong"))
		if kind(err) != KindAuthenticationFailed {
			t.Fatalf("a wrong password: %v", err)
		}
		secrets(err, "hunter2")
		signIn := func(s *smtpserver.Server, cred Credential) error {
			return SignIn(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, smtpserver.User, cred)
		}
		if err := signIn(s, password(smtpserver.Password)); err != nil || s.AuthAttempts() != 2 || len(s.Received()) != 0 {
			t.Fatalf("the check: %v, %d attempts, %d received", err, s.AuthAttempts(), len(s.Received()))
		}
		if kind(signIn(s, password("wrong"))) != KindAuthenticationFailed {
			t.Fatal("the check accepted a wrong password")
		}
		// Only 535 and 534 refuse the sign-in, for a password and for a token alike.
		for _, c := range []struct {
			reply string
			code  int
			want  Kind
		}{
			{"535 5.7.8 Authentication credentials invalid", 535, KindAuthenticationFailed},
			{"534 5.7.9 Authentication mechanism is too weak", 534, KindAuthenticationFailed},
			{"454 4.7.0 Temporary authentication failure", 454, KindSessionRefused},
			{"421 4.3.2 Service not available", 421, KindSessionRefused},
			{"538 5.7.11 Encryption required for requested authentication mechanism", 538, KindEncryptionRequired},
			{"504 5.5.4 Mechanism not supported", 504, KindAuthSetup},
			{"530 5.7.0 Must issue a STARTTLS command first", 530, KindAuthSetup},
			{"500 5.5.1 Unknown command", 500, KindAuthSetup},
		} {
			for _, cred := range []Credential{password(smtpserver.Password), bearer("token")} {
				a := smtpserver.Start(t, smtpserver.Options{})
				a.AcceptToken("token", "jk@example.org")
				a.AnswerAuth(c.reply)
				var e *Error
				if err := signIn(a, cred); !errors.As(err, &e) || e.Kind != c.want || e.Code != c.code {
					t.Errorf("%q: %#v", c.reply, err)
				}
			}
		}
		// A server offering no mechanism we speak is the setup's, and no password is tried.
		cram := smtpserver.Start(t, smtpserver.Options{})
		cram.Announce([]string{"fake.example", "AUTH CRAM-MD5"})
		if err := signIn(cram, password(smtpserver.Password)); kind(err) != KindAuthSetup || cram.AuthAttempts() != 0 {
			t.Fatalf("CRAM-MD5 only: %v, %d AUTH", err, cram.AuthAttempts())
		}
		// A server that echoes the AUTH line it refuses never puts the credential in the error.
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_ = c.WriteLine("220 ready")
			for {
				line, err := c.ReadLine()
				if err != nil {
					return
				}
				if strings.HasPrefix(line, "EHLO") {
					_ = c.WriteLine("250-fake.example")
					_ = c.WriteLine("250 AUTH PLAIN")
					continue
				}
				_ = c.WriteLine("500 5.5.1 Unknown command '" + line + "'")
			}
		})
		err = Send(context.Background(), lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{},
			"jk@example.org", password("hunter2"), "jk@example.org", one, message)
		if err == nil {
			t.Fatal("an echoing server signed in")
		}
		secrets(err, "hunter2", "AGprQGV4YW1wbGUub3JnAGh1bnRlcjI")
		// A server whose certificate does not verify, and a name that does not exist, have kinds of their own.
		ca := fakes.NewCA(t)
		tlsServer := smtpserver.Start(t, smtpserver.Options{TLS: ca.ServerConfig(t)})
		for name, c := range map[string]struct {
			e    lineconn.Endpoint
			want Kind
		}{
			"untrusted":    {endpoint(tlsServer, lineconn.TLS), KindCertificate},
			"unknown host": {lineconn.Endpoint{Host: fakes.UnknownHost, Port: 465, Security: lineconn.TLS}, KindUnknownHost},
		} {
			if err := SignIn(context.Background(), c.e, lineconn.Options{Dial: fakes.Dial}, "jk@example.org", password("secret")); kind(err) != c.want {
				t.Errorf("%s: %v", name, err)
			}
		}
		if tlsServer.AuthAttempts() != 0 {
			t.Error("a password went to a server not verified")
		}
	}) {
		return
	}

	if !step("encryption is required, never silently dropped", func(t *testing.T) {
		ca := fakes.NewCA(t)
		cred := password("secret")
		plain := smtpserver.Start(t, smtpserver.Options{})
		err := Send(context.Background(), endpoint(plain, lineconn.StartTLS), lineconn.Options{}, "jk@example.org", cred, "jk@example.org", one, message)
		if kind(err) != KindStartTLSNotOffered || plain.AuthAttempts() != 0 {
			t.Fatalf("not offered: %v, %d auth attempts", err, plain.AuthAttempts())
		}
		stripped := smtpserver.Start(t, smtpserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
		stripped.StripStartTLS()
		err = Send(context.Background(), endpoint(stripped, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", cred, "jk@example.org", one, message)
		if kind(err) != KindStartTLSNotOffered || stripped.AuthAttempts() != 0 {
			t.Fatalf("stripped: %v, %d auth attempts", err, stripped.AuthAttempts())
		}
		up := smtpserver.Start(t, smtpserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
		if err := Send(context.Background(), endpoint(up, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", cred, "jk@example.org", one, message); err != nil {
			t.Fatalf("STARTTLS: %v", err)
		}
		tlsServer := smtpserver.Start(t, smtpserver.Options{TLS: ca.ServerConfig(t)})
		if err := Send(context.Background(), endpoint(tlsServer, lineconn.TLS), lineconn.Options{RootCAs: ca.Pool()}, "jk@example.org", cred, "jk@example.org", one, message); err != nil {
			t.Fatalf("TLS: %v", err)
		}
		if len(up.Received()) != 1 || len(tlsServer.Received()) != 1 {
			t.Fatal("not received")
		}
	}) {
		return
	}

	if !step("signing in with an access token", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{})
		s.AcceptToken(token, "jk@example.org")
		if err := sendTo(s, message, "jk@example.org", one, bearer(token)); err != nil {
			t.Fatal(err)
		}
		if a := s.TokenAttempts(); len(s.Received()) != 1 || len(a) != 1 || !a[0].Accepted {
			t.Fatalf("attempts %+v", a)
		}
		wrong := "expired-token-must-not-leak"
		err := sendTo(s, message, "jk@example.org", one, bearer(wrong))
		if kind(err) != KindAuthenticationFailed || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), wrong) || len(s.Received()) != 1 {
			t.Fatalf("a wrong token: %v", err)
		}
		before := len(s.TokenAttempts())
		if err := sendTo(s, message, "jk@example.org", one, bearer("abc\r\nMAIL FROM:<x@example.org>")); kind(err) != KindAuthenticationFailed || len(s.TokenAttempts()) != before {
			t.Fatalf("a token with a line break: %v", err)
		}
		if err := sendTo(s, message, "jk@example.org", one, password("secret")); err != nil {
			t.Fatalf("the password path beside it: %v", err)
		}
		// A refused sign-in carries the reply's enhanced status and never the server's words.
		for reply, want := range map[string]string{
			"535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox. " + token: "5.7.139",
			"535 Authentication failed " + token: "",
			"535 5.7.x not a code":               "",
			"535-5.7.139 Authentication unsuccessful\r\n535 5.7.139 SmtpClientAuthentication is disabled " + token: "5.7.139",
		} {
			r := smtpserver.Start(t, smtpserver.Options{AuthRefusal: reply})
			r.AcceptToken(token, "jk@example.org")
			err := sendTo(r, message, "jk@example.org", one, bearer(token))
			var e *Error
			if !errors.As(err, &e) || e.Kind != KindAuthenticationFailed || e.Status != want || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), token) {
				t.Fatalf("%q: got %#v", reply, err)
			}
		}
		// A refused token's final reply carries its code too; a drop instead is the network's.
		final := smtpserver.Start(t, smtpserver.Options{RefuseTokensWith: "535 5.7.139 Authentication unsuccessful"})
		final.AcceptToken(token, "jk@example.org")
		var e *Error
		if err := sendTo(final, message, "jk@example.org", one, bearer("stale")); !errors.As(err, &e) || e.Kind != KindAuthenticationFailed || e.Status != "5.7.139" {
			t.Fatalf("got %#v", err)
		}
		gone := smtpserver.Start(t, smtpserver.Options{DropAfterChallenge: true})
		gone.AcceptToken(token, "jk@example.org")
		if err := sendTo(gone, message, "jk@example.org", one, bearer("stale")); !errors.As(err, &e) || e.Kind != KindNet {
			t.Fatalf("got %#v", err)
		}
		// OAUTHBEARER sends the host and port, and needs the server to offer it.
		b := smtpserver.Start(t, smtpserver.Options{})
		b.AcceptToken(token, "jk@example.org")
		if err := sendTo(b, message, "jk@example.org", one, bearerCredential(token)); kind(err) != KindXOAuth2NotOffered || len(b.TokenAttempts()) != 0 {
			t.Fatalf("not offered: %v", err)
		}
		b.OfferOAuthBearer("https://auth.example.org/.well-known/openid-configuration")
		if err := sendTo(b, message, "jk@example.org", one, bearerCredential(token)); err != nil {
			t.Fatal(err)
		}
		if a := b.TokenAttempts(); len(a) != 1 || a[0].User != "jk@example.org" || a[0].Host != b.Host() || a[0].Port != strconv.Itoa(int(b.Port())) || !a[0].Accepted {
			t.Fatalf("attempts %+v", a)
		}
		if err := sendTo(b, message, "jk@example.org", one, bearerCredential("stale")); kind(err) != KindAuthenticationFailed {
			t.Fatalf("a stale bearer token: %v", err)
		}
	}) {
		return
	}

	if !step("replies that are not replies", func(t *testing.T) {
		if err := refusal(t, append(slices.Repeat([]string{"220-hello"}, 150), "220 ready")); !errors.Is(err, ErrReplyTooLong) {
			t.Fatalf("more than 100 lines: %v", err)
		}
		for _, g := range [][]string{{"2x0 hello"}, {"22"}} {
			if err := refusal(t, g); !errors.Is(err, ErrMalformedReply) {
				t.Fatalf("%v: %v", g, err)
			}
		}
		if err := refusal(t, []string{"220 " + strings.Repeat("x", maxLine+1)}); !errors.Is(err, lineconn.ErrLineTooLong) {
			t.Fatalf("an overlong line: %v", err)
		}
		for _, s := range trickyReplies {
			checkReplies(t, []byte(s))
		}
		for _, s := range trickyPathAddresses {
			checkPathAddress(t, s)
		}
		for _, s := range trickyAuthReplies {
			checkAuthReply(t, []byte(s))
		}
		for _, s := range trickyRecipientReplies {
			checkRecipientReply(t, []byte(s))
		}
		for _, b := range [][]byte{[]byte(".a\n..b\r\n.\r\nc"), nil, []byte(".\r\n"), []byte("\r\n.\n.")} {
			out := stuffed(b)
			if !strings.HasSuffix(string(out), "\r\n.\r\n") && string(out) != ".\r\n" || strings.Contains(string(out[:len(out)-3]), "\r\n.\r\n") {
				t.Fatalf("%q: stuffed as %q", b, out)
			}
		}
		if got := authMethods([]string{"FAKE.EXAMPLE", "AUTH=X-UNKNOWN", "AUTH PLAIN LOGIN", "SIZE 1000"}); len(got) != 3 || !got["X-UNKNOWN"] || !got["PLAIN"] || !got["LOGIN"] {
			t.Fatalf("auth methods %v", got)
		}
	}) {
		return
	}

	if !step("a message in more than one transaction, and every refusal told", func(t *testing.T) {
		pw := password(smtpserver.Password)
		to := []string{"a@example.org", "b@example.org", "c@example.org", "d@example.org", "e@example.org", "f@example.org", "g@example.org"}
		for _, code := range []int{452, 552} {
			s := smtpserver.Start(t, smtpserver.Options{MaxRecipients: 3})
			if code == 552 {
				s.AnswerTooManyWith(552)
			}
			if err := sendTo(s, message, "jk@example.org", to, pw); err != nil {
				t.Fatalf("%d: %v", code, err)
			}
			if got := receivedOnce(t, s); len(s.Received()) != 3 || !slices.Equal(got, to) {
				t.Errorf("%d: %d messages to %v", code, len(s.Received()), got)
			}
		}
		// A further transaction that fails says whom the earlier ones delivered to.
		s := smtpserver.Start(t, smtpserver.Options{MaxRecipients: 2})
		s.RefuseRecipientOnce("c@example.org", 450)
		err := sendTo(s, message, "jk@example.org", to[:3], pw)
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindRecipientRejected || e.Code != 450 {
			t.Fatalf("err = %v", err)
		}
		if got := DeliveredTo(err); !slices.Equal(got, to[:2]) || !slices.Equal(receivedOnce(t, s), to[:2]) {
			t.Errorf("delivered %v, received %v", got, receivedOnce(t, s))
		}
		// A refused RCPT or MAIL is followed by RSET, and each refusal keeps its status and command.
		r := smtpserver.Start(t, smtpserver.Options{})
		refused := func(to string) *Error {
			t.Helper()
			var e *Error
			if err := sendTo(r, message, "jk@example.org", []string{to}, pw); !errors.As(err, &e) {
				t.Fatalf("err = %v", err)
			}
			return e
		}
		r.RefuseRecipient("b@example.org", 550)
		if e := refused("b@example.org"); e.Kind != KindRecipientRejected || e.Code != 550 || e.Status != "5.1.1" || e.Command != "RCPT" || r.Resets() != 1 {
			t.Errorf("recipient: %+v, %d resets", e, r.Resets())
		}
		r.RefuseSender("jk@example.org", 550)
		if e := refused("a@example.org"); e.Kind != KindRejected || e.Code != 550 || e.Status != "5.7.1" || e.Command != "MAIL" || r.Resets() != 2 {
			t.Errorf("sender: %+v, %d resets", e, r.Resets())
		}
		d := smtpserver.Start(t, smtpserver.Options{})
		d.AnswerData("554 5.7.1 Refused as spam")
		if err := sendTo(d, message, "jk@example.org", one, pw); !errors.As(err, &e) || e.Code != 554 || e.Status != "5.7.1" || e.Command != "DATA" {
			t.Errorf("data: %v", err)
		}
		h := smtpserver.Start(t, smtpserver.Options{EHLOCode: 554})
		if err := sendTo(h, message, "jk@example.org", one, pw); !errors.As(err, &e) || e.Code != 554 || e.Status != "" || e.Command != "EHLO" {
			t.Errorf("ehlo: %v", err)
		}
		// A mailbox full after a recipient was taken is that recipient's refusal, never a further transaction.
		for _, c := range []struct {
			reply string
			code  int
		}{{"552 5.2.2 Mailbox full", 552}, {"452 4.2.2 Mailbox full", 452}} {
			f := smtpserver.Start(t, smtpserver.Options{})
			f.AnswerRecipientWith("b@example.org", c.reply)
			err := sendTo(f, message, "jk@example.org", []string{"a@example.org", "b@example.org", "c@example.org"}, pw)
			if !errors.As(err, &e) || e.Kind != KindRecipientRejected || e.Code != c.code || e.Recipient != "b@example.org" || len(f.Received()) != 0 {
				t.Fatalf("%s: err = %v", c.reply, err)
			}
		}
		// Only a lost reply to the data may have been taken.
		lost := smtpserver.Start(t, smtpserver.Options{})
		lost.DropAfterData()
		if err := sendTo(lost, message, "jk@example.org", one, pw); !errors.As(err, &e) || !e.MayHaveBeenTaken() {
			t.Fatalf("no reply to the data: %v", err)
		}
		soft := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "x@example.org", RejectCode: 450})
		if err := sendTo(soft, message, "jk@example.org", []string{"x@example.org"}, pw); !errors.As(err, &e) || e.MayHaveBeenTaken() {
			t.Fatalf("a recipient refused: %v", err)
		}
		if err := sendTo(lost, message, "jk@example.org", one, password("wrong")); !errors.As(err, &e) || e.MayHaveBeenTaken() {
			t.Fatalf("a sign-in refused: %v", err)
		}
	}) {
		return
	}

	if !step("the sender is checked without a message", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{})
		s.RefuseSender("other@example.org", 553)
		check := func(from string) error {
			return CheckSender(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", password("secret"), from, "jk@example.org")
		}
		if err := check("info@example.org"); err != nil {
			t.Fatal(err)
		}
		var e *Error
		if err := check("Other@example.org"); !errors.As(err, &e) || e.Kind != KindRejected || e.Code != 553 {
			t.Fatalf("got %v", err)
		}
		if len(s.Received()) != 0 || s.Resets() != 2 {
			t.Fatalf("%d received, %d resets", len(s.Received()), s.Resets())
		}
		if err := check("a@example.org>\r\nDATA"); kind(err) != KindInvalidRecipient {
			t.Fatalf("not an address: %v", err)
		}
		refusing := smtpserver.Start(t, smtpserver.Options{RejectRecipient: "jk@example.org"})
		if err := CheckSender(context.Background(), endpoint(refusing, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", password("secret"), "info@example.org", "jk@example.org"); !errors.As(err, &e) || e.Kind != KindRecipientRejected {
			t.Fatalf("a recipient refused: %v", err)
		}
	}) {
		return
	}

	if !step("each command is told to the wire-time observer, naming no address", func(t *testing.T) {
		s := smtpserver.Start(t, smtpserver.Options{})
		server := fmt.Sprintf("%s:%d", s.Host(), s.Port())
		var mu sync.Mutex
		var ops, told, messages []string
		wiretime.SetObserver(func(r wiretime.Request) {
			if r.Server != server {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ops = append(ops, r.Op)
			told = append(told, fmt.Sprintf("%+v", r))
			if r.Op == "MESSAGE" {
				messages = append(messages, fmt.Sprintf("%v %v", r.Failed, r.Took > 0))
			}
			if r.Took <= 0 || r.Protocol != "smtp" {
				t.Errorf("observed %+v", r)
			}
		})
		t.Cleanup(func() { wiretime.SetObserver(nil) })
		if err := sendTo(s, message, "jk@example.org", one, password("secret")); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		all := strings.Join(ops, " ")
		for _, want := range []string{"MAIL", "RCPT", "DATA", "MESSAGE"} {
			if !strings.Contains(all, want) {
				t.Fatalf("no %s among %v", want, ops)
			}
		}
		for _, r := range told {
			if strings.Contains(r, "example.org:") || strings.Contains(r, "jk@") || strings.Contains(r, "secret") {
				t.Fatalf("a request carries what it was about: %s", r)
			}
		}
		// A message the server never answers is observed, failed, with its time.
		messages = nil
		s.DropAfterData()
		mu.Unlock()
		err := sendTo(s, message, "jk@example.org", one, password("secret"))
		mu.Lock()
		if err == nil || len(messages) != 1 || messages[0] != "true true" {
			t.Fatalf("%v, observed %v", err, messages)
		}
	}) {
		return
	}

	step("waiting for replies, and stopping", func(t *testing.T) {
		// A server may take minutes to answer the message's data: the send waits for it past the read
		// timeout every other reply keeps.
		gotData, answer, runOut := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
		o := lineconn.Options{Timeout: 2 * wait.Limit, RunOut: runOut}
		sent := sending(context.Background(), scripted(t, script{gotData: gotData, hold: answer}), o)
		wait.Recv(t, "the server has the message", gotData)
		close(runOut)
		answer <- struct{}{}
		if err := wait.Recv(t, "the send ends", sent); err != nil {
			t.Fatalf("a slow data reply: %v", err)
		}
		gotMail, stalledOut := make(chan struct{}, 1), make(chan struct{})
		o.RunOut = stalledOut
		sent = sending(context.Background(), scripted(t, script{stallMail: true, gotMail: gotMail}), o)
		wait.Recv(t, "the server has MAIL", gotMail)
		close(stalledOut)
		if err := wait.Recv(t, "a stalled MAIL ends at the read timeout", sent); err == nil {
			t.Fatal("a stalled MAIL succeeded")
		}

		// A reply that outlasts its deadline, however its lines come, is the network's failure.
		clock := newFakeClock()
		greet := make(chan struct{})
		sent = sending(context.Background(), scripted(t, script{greetHold: greet}), clock.options())
		wait.Until(t, "the greeting is waited for", func() bool { return clock.calls.Load() > 0 })
		clock.advance(replyWait + time.Second)
		close(greet)
		if err := wait.Recv(t, "the send ends", sent); kind(err) != KindNet {
			t.Fatalf("a greeting past its deadline: %v", err)
		}

		// The reply to the data is waited for dataReplyWait in all: a server that keeps it alive by
		// dripping lines is given up on then, the send counting as maybe taken. The clock is moved on
		// a step with every read once the server has the message, so the deadline passes whenever it
		// was set; the reply's second line never comes.
		clock = newFakeClock()
		gotData, release, finish := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { close(finish) })
		drip := func(conn net.Conn) {
			_, _ = conn.Write([]byte("250-still checking\r\n"))
			select {
			case <-finish:
			case <-wait.Timeout():
			}
		}
		sent = sending(context.Background(), scripted(t, script{gotData: gotData, hold: release, answer: drip}), clock.options())
		wait.Recv(t, "the server has the message", gotData)
		clock.tick(dataReplyWait + time.Minute)
		close(release)
		var se *Error
		if err := wait.Recv(t, "the send ends", sent); !errors.As(err, &se) || !se.MayHaveBeenTaken() {
			t.Fatalf("a dripped data reply: %v", err)
		}

		// A send cancelled while the server holds MAIL, or the reply to the data, ends then; the
		// latter counts as maybe taken. A context that ends before the greeting ends the wait for it.
		gotMail = make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sent = sending(ctx, scripted(t, script{stallMail: true, gotMail: gotMail}), lineconn.Options{Timeout: 2 * wait.Limit})
		wait.Recv(t, "the server holds MAIL", gotMail)
		cancel()
		if err := wait.Recv(t, "the send ends", sent); !errors.Is(err, context.Canceled) {
			t.Errorf("at MAIL: %v", err)
		}
		gotData = make(chan struct{}, 1)
		ctx, cancel = context.WithCancel(context.Background())
		defer cancel()
		sent = sending(ctx, scripted(t, script{gotData: gotData, hold: make(chan struct{})}), lineconn.Options{Timeout: 2 * wait.Limit})
		wait.Recv(t, "the server has the message", gotData)
		cancel()
		if err := wait.Recv(t, "the send ends", sent); !errors.As(err, &se) || !se.MayHaveBeenTaken() {
			t.Errorf("at the data reply: %v", err)
		}
		gotConn := make(chan struct{}, 1)
		ctx, cancel = context.WithCancel(context.Background())
		defer cancel()
		sent = sending(ctx, scripted(t, script{gotConn: gotConn, greetHold: make(chan struct{})}), lineconn.Options{Timeout: 2 * wait.Limit})
		wait.Recv(t, "the connection is taken", gotConn)
		cancel()
		if err := wait.Recv(t, "the send ends", sent); !errors.Is(err, context.Canceled) {
			t.Errorf("at the greeting: %v", err)
		}
	})
}
