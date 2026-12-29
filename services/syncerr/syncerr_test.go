// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package syncerr

import (
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
)

type testSync struct{}

func (testSync) SyncOf() string { return "test" }

// A DAV server, or the sign-in server a token is renewed at, whose certificate does not verify is
// the owner's to settle, with a code of its own, and ends the round: every other collection would
// meet it too. A name that does not exist keeps its code but is passing, as the network (a
// refused port) is: a device with no network answers so too.
func TestSyncFailureNames(t *testing.T) {
	t.Run("a certificate is the owner's, an unknown host the network's", func(t *testing.T) {
		renewal := func(err error) error { return fmt.Errorf("accounts: renewing the sign-in: %w", err) }
		for _, c := range []struct {
			name  string
			err   error
			class model.FailureClass
			code  string
			stops bool
		}{
			{"dav certificate", &Error[testSync]{Kind: KindDAV, Err: dav.ErrCertificate}, model.FailureOwner, "dav.certificate", true},
			{"dav unknown host", &Error[testSync]{Kind: KindDAV, Err: dav.ErrUnknownHost}, model.FailurePassing, "dav.unknown_host", true},
			{"dav network", &Error[testSync]{Kind: KindDAV, Err: dav.ErrNet}, model.FailurePassing, "dav.net", true},
			{"sign-in server's certificate", Credential[testSync](renewal(oauth.ErrCertificate)), model.FailureOwner, "oauth.certificate", true},
			{"sign-in server unknown", Credential[testSync](renewal(oauth.ErrUnknownHost)), model.FailurePassing, "oauth.unknown_host", true},
			{"Graph's token at a sign-in server not verified", Graph[testSync](&graph.Error{Kind: graph.KindToken, Err: renewal(oauth.ErrCertificate)}),
				model.FailureOwner, "oauth.certificate", true},
			{"graph certificate", Graph[testSync](graph.ErrCertificate), model.FailureOwner, "graph.certificate", false},
		} {
			if got := failure.Of(c.err); got != c.class {
				t.Errorf("%s: class %q, want %q", c.name, got, c.class)
			}
			var e *Error[testSync]
			if e, _ = c.err.(*Error[testSync]); e == nil || e.Code() != c.code {
				t.Errorf("%s: code of %v, want %q", c.name, c.err, c.code)
			}
			if got := StopsTheRound[testSync](c.err); got != c.stops {
				t.Errorf("%s: stops the round %v, want %v", c.name, got, c.stops)
			}
		}
	})
}
