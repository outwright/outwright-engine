// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/transport"
)

var hello = []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Hi\r\nMessage-ID: <hi@example.org>\r\n" +
	"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n")

// A one-shot engine serves commands without syncing: the server sees no session until the
// account is refreshed, and the refresh brings the mail in.
func TestOpenServesWithoutSync(t *testing.T) {
	r := startRig(t, &fake.Alert{}, nil, compose.OpenOnce)
	owner, err := client.Over(context.Background(), r.engine.OwnerPipe(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	r.imap.Deliver(hello, "INBOX")
	end, err := owner.Run(context.Background(), protocol.CommandRequest{Command: "accounts.list"}, nil)
	if err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("accounts.list: %+v %v", end, err)
	}
	// Nothing syncs on a one-shot engine: its sync is paused (the refresh below is refused on one
	// that runs), so no session is opened before the refresh.
	if n := r.imap.OpenSessions(); n != 0 || len(r.imap.SessionStarts()) != 0 {
		t.Fatalf("%d sessions before a refresh", n)
	}
	got, err := r.engine.RefreshAccount(context.Background(), r.account.ID, wait.Deadline())
	if err != nil || got.NewMail != 1 {
		t.Fatalf("refresh %+v %v", got, err)
	}
}

// A one-shot refresh ends when its ctx is cancelled (iOS ending the app's background refresh),
// not at its deadline, so the files close before the app is suspended (#247).
func TestARefreshEndsAtItsCancel(t *testing.T) {
	r := startRig(t, &fake.Alert{}, nil, compose.OpenOnce)
	// The server never answers, and the refresh's deadline is far past the test's wait: it ends at
	// its cancel, once it is at work on the server, or the wait runs out.
	r.imap.StopAnswering()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = r.engine.RefreshAccount(ctx, r.account.ID, time.Now().Add(time.Hour))
	}()
	wait.Until(t, "the refresh at work on the server", func() bool { return r.imap.OpenSessions() > 0 })
	cancel()
	wait.Recv(t, "the refresh to end at its cancel", ended)
}

// The one-shot engine and a running one never share a home: the second is ErrRunning.
func TestOpenOnceOnHeldHome(t *testing.T) {
	r := startEngine(t, &fake.Alert{})
	if _, err := compose.OpenOnce(context.Background(), compose.Options{Plan: "open", Platform: fake.Services()}, r.home); !errors.Is(err, transport.ErrRunning) {
		t.Fatalf("err %v, want ErrRunning", err)
	}
}

// Closing a one-shot engine lets its lock go: an engine starts on the home at once.
func TestOpenCloseLetsLockGo(t *testing.T) {
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	home := dir + "/home"
	o := compose.Options{Plan: "open", Platform: fake.Services()}
	e, err := compose.OpenOnce(context.Background(), o, home)
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	again, err := compose.Start(ctx, o, home)
	if err != nil {
		t.Fatalf("after Close: %v", err)
	}
	again.Close()
}
