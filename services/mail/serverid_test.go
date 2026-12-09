// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"maps"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// SyncCoordinator+Usage on main: the IMAP server names itself (RFC 2971 ID) on the account's own
// connection when asked, and a server without ID is asked nothing.
func TestTheServerNamesItselfOnTheAccountsConnection(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	got, err := s.ServerID(ctx())
	if err != nil || len(got) != 0 || h.imap.IDRequests() != 0 {
		t.Fatalf("without ID: %v, %v, %d asked", got, err, h.imap.IDRequests())
	}
	h.imap.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
	s = h.synced()
	got, err = s.ServerID(ctx())
	must(t, err)
	if !maps.Equal(got, map[string]string{"name": "Dovecot", "version": "2.4.1"}) {
		t.Errorf("got %v", got)
	}
}

// #228: an account whose mail comes over JMAP keeps no IMAP connection, so its IMAP server is
// asked its ID on a connection of its own, before any sign-in, and the connection is let go.
func TestAJMAPAccountsIMAPServerNamesItselfBeforeSignIn(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.imap.Identify(map[string]string{"name": "Stalwart", "version": "1.0.0"})
	logins := j.imap.LoginAttempts()
	got, err := j.own().ServerID(ctx())
	must(t, err)
	if !maps.Equal(got, map[string]string{"name": "Stalwart", "version": "1.0.0"}) {
		t.Errorf("got %v", got)
	}
	if j.imap.LoginAttempts() != logins {
		t.Errorf("signed in to ask the ID: %d attempts, %d before", j.imap.LoginAttempts(), logins)
	}
	waitForNoSessions(t, j.imap)
}

// #228: a JMAP account's IMAP server that offers no ID before sign-in names nothing, and its
// connection is let go all the same.
func TestAJMAPAccountsIMAPServerWithoutIDNamesNothing(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	got, err := j.own().ServerID(ctx())
	if err != nil || len(got) != 0 || j.imap.IDRequests() != 0 {
		t.Fatalf("without ID: %v, %v, %d asked", got, err, j.imap.IDRequests())
	}
	waitForNoSessions(t, j.imap)
}

// waitForNoSessions waits until every connection to the server is closed.
func waitForNoSessions(t *testing.T, srv interface{ OpenSessions() int }) {
	t.Helper()
	wait.Until(t, "every connection to the server closed", func() bool { return srv.OpenSessions() == 0 })
}
