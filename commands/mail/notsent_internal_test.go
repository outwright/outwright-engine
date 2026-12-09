// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// A draft from an address the account no longer has is named on the wire.
func TestASenderNoLongerTheAccountsIsNamedOnTheWire(t *testing.T) {
	if got := row(mailservice.Found{Row: model.MessageRow{NotSent: model.SenderUnknown}}, nil).NotSent; got != "sender_unknown" {
		t.Fatalf("not_sent %q", got)
	}
}

// A protected message too large to send over Graph is named on the wire.
func TestAProtectedMessageTooLargeIsNamedOnTheWire(t *testing.T) {
	if got := row(mailservice.Found{Row: model.MessageRow{NotSent: model.ProtectedTooLarge}}, nil).NotSent; got != "protected_too_large" {
		t.Fatalf("not_sent %q", got)
	}
}

// A protected message with Bcc that can't be sent over Graph is named on the wire.
func TestAProtectedMessageWithBccIsNamedOnTheWire(t *testing.T) {
	if got := row(mailservice.Found{Row: model.MessageRow{NotSent: model.ProtectedBcc}}, nil).NotSent; got != "protected_bcc" {
		t.Fatalf("not_sent %q", got)
	}
}

// A send that may have gone, refused rather than sent twice, is named on the wire.
func TestAMaybeSentMessageIsNamedOnTheWire(t *testing.T) {
	if got := row(mailservice.Found{Row: model.MessageRow{NotSent: model.MaybeSent}}, nil).NotSent; got != "maybe_sent" {
		t.Fatalf("not_sent %q", got)
	}
}

// A message only SMTP can carry, from a mailbox with SMTP turned off or never consented to, is
// named on the wire.
func TestASubmissionRefusalIsNamedOnTheWire(t *testing.T) {
	for r, want := range map[model.SendRefusal]string{model.SubmissionOff: "submission_off",
		model.SubmissionNotGranted: "submission_not_granted"} {
		if got := row(mailservice.Found{Row: model.MessageRow{NotSent: r}}, nil).NotSent; got != want {
			t.Fatalf("%s: not_sent %q", r, got)
		}
		if !r.Valid() {
			t.Fatalf("%s is not valid", r)
		}
	}
}
