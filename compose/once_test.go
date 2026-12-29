// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/client"
	pushcmd "github.com/outwright/outwright-engine/commands/push"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

var hello = []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Hi\r\nMessage-ID: <hi@example.org>\r\n" +
	"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n")

// pushStatusOf is push.status on the owner's own connection and on an ordinary one.
func pushStatusOf(t *testing.T, e *compose.Engine) (owned, other protocol.Event) {
	t.Helper()
	ctx := wait.Context(t)
	req := protocol.CommandRequest{Command: "push.status"}
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	if owned, err = owner.Run(ctx, req, nil); err != nil {
		t.Fatal(err)
	}
	c, err := client.Over(ctx, e.Pipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if other, err = c.Run(ctx, req, nil); err != nil {
		t.Fatal(err)
	}
	return owned, other
}

func pushOffered(t *testing.T, end protocol.Event) bool {
	t.Helper()
	var got struct {
		Offered bool `json:"offered"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &got) != nil {
		t.Fatalf("push.status: %+v", end)
	}
	return got.Offered
}

// pushReceived is push.received of payload on the engine's owner connection, and its answer.
func pushReceived(t *testing.T, owner *client.Client, payload []byte) pushcmd.ReceivedAnswer {
	t.Helper()
	end, err := owner.Run(wait.Context(t), protocol.CommandRequest{Command: "push.received",
		Params: map[string]string{"payload": base64.StdEncoding.EncodeToString(payload), "budget_ms": "10000"}}, nil)
	if err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("push.received: %+v %v", end, err)
	}
	var got pushcmd.ReceivedAnswer
	if err := json.Unmarshal(end.Payload, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// The one-shot engine a notification extension or background work opens: it serves commands
// without syncing, brings an account in step when asked, answers a push, and never shares its home.
func TestAnEngineOpenedOnce(t *testing.T) {
	base, _ := url.Parse("https://push.example.org/v1")
	r := startRig(t, &fake.Alert{}, func(o *compose.Options) {
		o.Relay, o.APNs, o.RelayAuth = base, relay.Development, unproved
	}, compose.OpenOnce)
	ctx := wait.Context(t)
	owner, err := client.Over(ctx, r.engine.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })

	if !t.Run("it serves without syncing: no session until the account is refreshed, and the refresh brings the mail in", func(t *testing.T) {
		r.imap.Deliver(hello, "INBOX")
		if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "accounts.list"}, nil); err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("accounts.list: %+v %v", end, err)
		}
		if n := r.imap.OpenSessions(); n != 0 || len(r.imap.SessionStarts()) != 0 {
			t.Fatalf("%d sessions before a refresh", n)
		}
		got, err := r.engine.RefreshAccount(ctx, r.account.ID, wait.Deadline())
		if err != nil || got.NewMail != 1 {
			t.Fatalf("refresh %+v %v", got, err)
		}
	}) {
		return
	}

	if !t.Run("push is offered with a relay and the app's token, to the owner's own connection only", func(t *testing.T) {
		owned, other := pushStatusOf(t, r.engine)
		if !pushOffered(t, owned) || other.Code != protocol.CodeRefused {
			t.Fatalf("with a relay: %+v, other %+v", owned, other)
		}
		bare, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: fake.Services()}, filepath.Join(t.TempDir(), "home"))
		if err != nil {
			t.Fatal(err)
		}
		defer bare.Close()
		owned, other = pushStatusOf(t, bare)
		if pushOffered(t, owned) || other.Code != protocol.CodeRefused {
			t.Fatalf("without a relay: %+v, other %+v", owned, other)
		}
	}) {
		return
	}

	if !t.Run("a push fetches its account's mail and answers the new mail's notices once; an unknown subscription is told so", func(t *testing.T) {
		db, err := store.Open(filepath.Join(r.home, "outwright.db"))
		if err != nil {
			t.Fatal(err)
		}
		err = db.SavePushRegistration(ctx, store.PushRegistration{Subscription: "sub-1",
			PushURL: "https://push.example.org/v1/push/sub-1", Account: r.account, Method: push.KindJMAP, Handle: "ps1"})
		_ = db.Close()
		if err != nil {
			t.Fatal(err)
		}
		payload := []byte(`{"aps":{"alert":{"loc-key":"push.newMail"},"mutable-content":1,"sound":"default"},"s":"sub-1"}`)
		if got := pushReceived(t, owner, payload); !got.Known || got.Account != string(r.account.ID) || got.Why != "nothingNew" {
			t.Fatalf("the first push %+v", got)
		}
		r.imap.Deliver([]byte("From: Eva <eva@example.org>\r\nTo: jk@example.org\r\nSubject: Pushed\r\nMessage-ID: <pushed@example.org>\r\n"+
			"Date: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n\r\nHello\r\n"), "INBOX")
		got := pushReceived(t, owner, payload)
		if got.Why != "found" || len(got.Notices) != 1 || got.Notices[0].Subject != "Pushed" || got.Notices[0].From.Email != "eva@example.org" {
			t.Fatalf("the push for new mail %+v", got)
		}
		if got := pushReceived(t, owner, []byte(`{"s":"sub-gone"}`)); got.Known || got.Why != "unknownSubscription" {
			t.Fatalf("an unknown subscription %+v", got)
		}
		// What the extension then showed is in the journal by the push's account.
		end, err := owner.Run(ctx, protocol.CommandRequest{Command: "push.shown", Params: map[string]string{
			"payload": base64.StdEncoding.EncodeToString(payload), "why": "found", "shown": "details"}}, nil)
		if err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("push.shown: %+v %v", end, err)
		}
		end, err = owner.Run(ctx, protocol.CommandRequest{Command: "diagnostics.journal"}, nil)
		if err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("diagnostics.journal: %+v %v", end, err)
		}
		var journal struct {
			Entries []struct{ Account, Area, Code string } `json:"entries"`
		}
		if err := json.Unmarshal(end.Payload, &journal); err != nil {
			t.Fatal(err)
		}
		noted := false
		for _, e := range journal.Entries {
			noted = noted || e.Area == "push" && e.Account == string(r.account.ID) && e.Code == "found.details"
		}
		if !noted {
			t.Fatalf("the journal %+v", journal.Entries)
		}
	}) {
		return
	}

	if !t.Run("a refresh ends at its cancel, not at its deadline, so the files close before the app is suspended", func(t *testing.T) {
		// The server never answers, and the refresh's deadline is far past the test's wait.
		r.imap.StopAnswering()
		rctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, _ = r.engine.RefreshAccount(rctx, r.account.ID, time.Now().Add(time.Hour))
		}()
		wait.Until(t, "the refresh at work on the server", func() bool { return r.imap.OpenSessions() > 0 })
		cancel()
		wait.Recv(t, "the refresh to end at its cancel", ended)
	}) {
		return
	}

	t.Run("it never shares a home with another engine, and closing lets the lock go", func(t *testing.T) {
		if _, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: fake.Services()}, r.home); !errors.Is(err, transport.ErrRunning) {
			t.Fatalf("err %v, want ErrRunning", err)
		}
		_ = owner.Close()
		r.engine.Close()
		again, err := compose.Start(context.Background(), compose.Options{Plan: "open", Platform: fake.Services()}, r.home)
		if err != nil {
			t.Fatalf("after Close: %v", err)
		}
		again.Close()
	})
}
