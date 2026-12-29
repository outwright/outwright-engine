// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package failure

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// owned is a service's own failure that settles its class, or leaves it to what it wraps.
type owned struct {
	class model.FailureClass
	err   error
}

func (o *owned) Error() string { return "owned" }
func (o *owned) Unwrap() error { return o.err }
func (o *owned) OwnClass() (model.FailureClass, bool) {
	return o.class, o.class != model.FailureNone
}

// TestFailureClasses is the one classification of a failure, read from the error: every protocol's
// errors map into one class, the outermost class settles, a 503 to a call not safe to repeat is no
// ask to wait, and a Graph failure has one name.
func TestFailureClasses(t *testing.T) {
	if !t.Run("every protocol maps into one class, bare and wrapped", func(t *testing.T) {
		const (
			passing = model.FailurePassing
			signIn  = model.FailureSignIn
			refused = model.FailureRefused
			owner   = model.FailureOwner
		)
		for _, c := range []struct {
			err  error
			want model.FailureClass
		}{
			{imap.ErrNet, passing}, {imap.ErrNo, passing}, {imap.ErrUnavailable, passing}, {imap.ErrFolderMissing, passing},
			{imap.ErrProtocolViolation, passing}, {imap.ErrAuthenticationFailed, signIn}, {imap.ErrStartTLSNotOffered, owner},
			{imap.ErrBad, refused}, {imap.ErrExtensionMissing, refused},
			{&imap.Error{Kind: imap.KindBad, Command: "LOGIN"}, owner}, {&imap.Error{Kind: imap.KindBad, Command: "AUTHENTICATE"}, owner},
			{&imap.Error{Kind: imap.KindAuthenticationFailed, Code: "CONTACTADMIN"}, signIn},

			{&smtp.Error{Kind: smtp.KindNet}, passing}, {&smtp.Error{Kind: smtp.KindSessionRefused, Code: 554}, passing},
			{&smtp.Error{Kind: smtp.KindRejected, Code: 451}, passing}, {&smtp.Error{Kind: smtp.KindRecipientRejected, Code: 450}, passing},
			{&smtp.Error{Kind: smtp.KindAuthenticationFailed, Code: 535}, signIn},
			{&smtp.Error{Kind: smtp.KindAuthenticationFailed, Code: 534}, signIn},
			{&smtp.Error{Kind: smtp.KindSessionRefused, Code: 454}, passing}, {&smtp.Error{Kind: smtp.KindSessionRefused, Code: 421}, passing},
			{&smtp.Error{Kind: smtp.KindEncryptionRequired, Code: 538}, owner},
			{&smtp.Error{Kind: smtp.KindAuthSetup, Code: 504}, owner}, {&smtp.Error{Kind: smtp.KindAuthSetup}, owner},
			{&imap.Error{Kind: imap.KindUnavailable, Code: "SERVERBUG"}, passing},
			{&imap.Error{Kind: imap.KindCertificate}, owner}, {&imap.Error{Kind: imap.KindUnknownHost}, passing},
			{&imap.Error{Kind: imap.KindDataBeforeTLS}, owner}, {&smtp.Error{Kind: smtp.KindCertificate}, owner},
			{&smtp.Error{Kind: smtp.KindUnknownHost}, passing}, {&smtp.Error{Kind: smtp.KindDataBeforeTLS}, owner},
			{&imap.Error{Kind: imap.KindAuthenticationFailed, Code: "EXPIRED"}, signIn},
			{&smtp.Error{Kind: smtp.KindStartTLSNotOffered}, owner}, {&smtp.Error{Kind: smtp.KindXOAuth2NotOffered}, owner},
			{&smtp.Error{Kind: smtp.KindRejected, Code: 552}, refused}, {&smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550}, refused},
			{&smtp.Error{Kind: smtp.KindNoRecipients}, refused}, {&smtp.Error{Kind: smtp.KindInvalidRecipient}, refused},
			{&smtp.Error{Kind: smtp.KindSMTPUTF8NotOffered}, refused},

			{graph.ErrNet, passing}, {graph.ErrThrottled, passing}, {graph.ErrDeltaExpired, passing},
			{&graph.Error{Kind: graph.KindStatus, Status: 500}, passing}, {&graph.Error{Kind: graph.KindStatus, Status: 408}, passing},
			{&graph.Error{Kind: graph.KindToken}, passing}, {&graph.Error{Kind: graph.KindToken, Err: accounts.ErrNeedsSignIn}, signIn},
			{graph.ErrUnauthorized, signIn}, {graph.ErrForbidden, owner}, {graph.ErrOffHost, owner}, {graph.ErrPlainRefused, owner},
			{graph.ErrNotFound, refused}, {graph.ErrConflict, refused}, {graph.ErrPreconditionFailed, refused},
			{graph.ErrMalformed, refused}, {graph.ErrTooLarge, refused}, {graph.ErrLoop, refused}, {graph.ErrTooLargeForMIME, refused},
			{&graph.Error{Kind: graph.KindStatus, Status: 400}, refused},

			{dav.ErrNet, passing}, {dav.ErrTokenInvalid, passing}, {&dav.Error{Kind: dav.KindStatus, Status: 503}, passing},
			{dav.ErrUnauthorized, signIn}, {dav.ErrPlainRefused, owner}, {dav.ErrOffDomainRedirect, owner},
			{dav.ErrNotFound, refused}, {dav.ErrPreconditionFailed, refused}, {dav.ErrAttendeeChangeRefused, refused},
			{dav.ErrMalformed, refused}, {dav.ErrTooLarge, refused}, {&dav.Error{Kind: dav.KindStatus, Status: 403}, refused},

			{jmap.ErrTransport, passing}, {jmap.ErrTimeout, passing}, {jmap.ErrCannotCalculate, passing},
			{&jmap.HTTPError{Status: 503}, passing}, {&jmap.MethodError{Type: "serverFail"}, passing},
			{jmap.ErrAuth, signIn}, {jmap.ErrMalformed, refused}, {jmap.ErrRefused, refused}, {jmap.ErrNotFound, refused},
			{&jmap.HTTPError{Status: 400}, refused}, {&jmap.MethodError{Type: "forbidden"}, refused},

			// A certificate that does not verify is the setup in every HTTP adapter; a name that does not
			// exist is the network's, as a refused port is: a device with no network answers so too.
			{jmap.ErrCertificate, owner}, {jmap.ErrUnknownHost, passing}, {graph.ErrCertificate, owner}, {graph.ErrUnknownHost, passing},
			{dav.ErrCertificate, owner}, {dav.ErrUnknownHost, passing}, {oauth.ErrCertificate, owner}, {oauth.ErrUnknownHost, passing},
			{oauth.ErrTransport, passing},

			{accounts.ErrNoPassword, signIn}, {accounts.ErrNeedsSignIn, signIn}, {context.Canceled, passing},
			{store.ErrNoSuchFolder, refused}, {errors.New("the store failing"), passing},
		} {
			if got := Of(c.err); got != c.want {
				t.Errorf("%v: %q, want %q", c.err, got, c.want)
			}
			// Wrapped, the protocol's error still settles it.
			if got := Of(fmt.Errorf("syncing: %w", c.err)); got != c.want {
				t.Errorf("wrapped %v: %q, want %q", c.err, got, c.want)
			}
		}
		if Of(nil) != model.FailureNone {
			t.Error("a success is classed")
		}
	}) {
		return
	}
	if !t.Run("the outermost class settles it", func(t *testing.T) {
		if got := Of(&owned{class: model.FailureOwner, err: imap.ErrNet}); got != model.FailureOwner {
			t.Errorf("own kind: %q", got)
		}
		if got := Of(&owned{err: imap.ErrAuthenticationFailed}); got != model.FailureSignIn {
			t.Errorf("left to the protocol: %q", got)
		}
		if got := Of(errors.Join(errors.New("first"), dav.ErrUnauthorized)); got != model.FailureSignIn {
			t.Errorf("joined: %q", got)
		}
	}) {
		return
	}
	if !t.Run("a 503 to a call not safe to repeat is no ask to wait", func(t *testing.T) {
		for _, c := range []struct {
			err                error
			repeatable, unsafe bool
		}{
			{&jmap.HTTPError{Status: 429}, true, true}, {&jmap.HTTPError{Status: 503}, true, false},
			{&jmap.HTTPError{Status: 500}, false, false},
			{&graph.Error{Kind: graph.KindThrottled, Status: 429}, true, true},
			{&graph.Error{Kind: graph.KindThrottled, Status: 503}, true, false},
			{&dav.Error{Kind: dav.KindStatus, Status: 503}, true, false}, {dav.ErrNet, false, false},
			{&imap.Error{Kind: imap.KindNo, Code: "UNAVAILABLE"}, true, true},
			// An SMTP server's 421 or 451 says nothing was taken, whatever the command.
			{&smtp.Error{Kind: smtp.KindRejected, Code: 451}, true, true}, {&smtp.Error{Kind: smtp.KindSessionRefused, Code: 421}, true, true},
			{&smtp.Error{Kind: smtp.KindRecipientRejected, Code: 450}, false, false}, {&smtp.Error{Kind: smtp.KindNet}, false, false},
		} {
			if got := AsksToWait(c.err, true); got != c.repeatable {
				t.Errorf("%v to a call safe to repeat: %v", c.err, got)
			}
			if got := AsksToWait(c.err, false); got != c.unsafe {
				t.Errorf("%v to a call not safe to repeat: %v", c.err, got)
			}
		}
	}) {
		return
	}
	if !t.Run("a Graph failure has one name", func(t *testing.T) {
		for err, want := range map[error]string{
			graph.ErrLoop: "loop", graph.ErrDeltaExpired: "delta_expired", graph.ErrTooLargeForMIME: "too_large_for_mime",
			graph.ErrCertificate: "certificate", graph.ErrUnknownHost: "unknown_host",
			&graph.Error{Kind: graph.KindStatus, Status: 502}: "status.502", errors.New("not graph's"): "malformed",
		} {
			if got := GraphCode(err); got != want {
				t.Errorf("%v: %q, want %q", err, got, want)
			}
		}
	}) {
		return
	}
}
