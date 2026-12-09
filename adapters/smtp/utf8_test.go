// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/smtpserver"
)

// The tests of Tests/OutwrightSMTPTests/UTF8AddressTests.swift.

func TestANonASCIIDomainGoesAsItsALabelsWithoutSMTPUTF8(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{})
	if err := sendTo(s, message, "jk@example.org", []string{"bo@räksmörgås.se"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Received()[0].To, []string{"bo@xn--rksmrgs-5wao1o.se"}) || !slices.Equal(s.MailParameters(), []string{""}) {
		t.Fatalf("got %v %q", s.Received()[0].To, s.MailParameters())
	}
}

func TestANonASCIILocalPartAsksForSMTPUTF8WhenOffered(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{SMTPUTF8: true})
	if err := sendTo(s, message, "jk@example.org", []string{"göran@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Received()[0].To, []string{"göran@example.org"}) || !slices.Equal(s.MailParameters(), []string{"SMTPUTF8"}) {
		t.Fatalf("got %v %q", s.Received()[0].To, s.MailParameters())
	}
}

func TestAMessageWithUTF8HeadersAsksForSMTPUTF8(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{SMTPUTF8: true})
	if err := sendTo(s, []byte("From: jk@example.org\r\nCc: göran@example.org\r\n\r\nHello\r\n"), "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.MailParameters(), []string{"SMTPUTF8"}) {
		t.Fatalf("got %q", s.MailParameters())
	}
}

func TestAnASCIIMessageDoesNotAskForSMTPUTF8EvenWhenOffered(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{SMTPUTF8: true})
	if err := sendTo(s, []byte("Subject: x\r\n\r\nHej på dig\r\n"), "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.MailParameters(), []string{""}) {
		t.Fatalf("got %q", s.MailParameters())
	}
}

func TestAServerWithoutSMTPUTF8GetsNoMessageThatNeedsIt(t *testing.T) {
	for _, c := range []struct {
		to       []string
		from     string
		inHeader bool
	}{{[]string{"göran@example.org"}, "jk@example.org", false}, {[]string{"a@example.org"}, "göran@example.org", false}, {[]string{"a@example.org"}, "jk@example.org", true}} {
		s := smtpserver.Start(t, smtpserver.Options{})
		data := message
		if c.inHeader {
			data = []byte("From: jk@example.org\r\nTo: göran@example.org\r\n\r\nHello\r\n")
		}
		err := sendTo(s, data, c.from, c.to, password("secret"))
		if kind(err) != KindSMTPUTF8NotOffered || len(s.Received()) != 0 || len(s.MailParameters()) != 0 {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}

func TestADomainWithNoASCIIFormIsAnInvalidRecipient(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{SMTPUTF8: true})
	if err := sendTo(s, message, "jk@example.org", []string{"a@" + strings.Repeat("ö", 70) + ".se"}, password("secret")); kind(err) != KindInvalidRecipient {
		t.Fatalf("got %v", err)
	}
}
