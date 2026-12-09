// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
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
)

// pushStatus is push.status on the owner's own connection, and on an ordinary one, of an engine
// composed as o says.
func pushStatus(t *testing.T, o compose.Options) (owned, other protocol.Event) {
	t.Helper()
	home, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	e, err := compose.OpenOnce(context.Background(), o, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	req := protocol.CommandRequest{Command: "push.status"}
	owner, err := client.Over(context.Background(), e.OwnerPipe(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if owned, err = owner.Run(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	c, err := client.Over(context.Background(), e.Pipe(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if other, err = c.Run(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	return owned, other
}

func offered(t *testing.T, end protocol.Event) bool {
	t.Helper()
	if end.Type != protocol.TypeResult {
		t.Fatalf("push.status: %+v", end)
	}
	var got struct {
		Offered bool `json:"offered"`
	}
	if err := json.Unmarshal(end.Payload, &got); err != nil {
		t.Fatal(err)
	}
	return got.Offered
}

// Push is offered with a relay and the system's attestation; the open build, without them, says
// it is not. Either way only the owner's own connection is answered.
func TestPushIsOfferedOnlyWithARelayAndAnAttester(t *testing.T) {
	services := fake.Services()
	owned, other := pushStatus(t, compose.Options{Plan: "open", Platform: services})
	if offered(t, owned) || other.Code != protocol.CodeRefused {
		t.Fatalf("without a relay: %+v, other %+v", owned, other)
	}
	base, _ := url.Parse("https://push.example.org/v1")
	services.Attest = &fake.Attester{}
	owned, other = pushStatus(t, compose.Options{Plan: "open", Platform: services, Relay: base, APNs: relay.Development})
	if !offered(t, owned) || other.Code != protocol.CodeRefused {
		t.Fatalf("with a relay: %+v, other %+v", owned, other)
	}
}

// pushReceived is push.received of payload on the engine's owner connection, and its answer.
func pushReceived(t *testing.T, e *compose.Engine, payload []byte) pushcmd.ReceivedAnswer {
	t.Helper()
	owner, err := client.Over(context.Background(), e.OwnerPipe(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	end, err := owner.Run(context.Background(), protocol.CommandRequest{Command: "push.received",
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

// On the one-shot engine the notification extension opens, a push fetches its account's mail from
// the server and answers the new mail's notices, once.
func TestPushReceivedOnTheOneShotEngine(t *testing.T) {
	base, _ := url.Parse("https://push.example.org/v1")
	r := startRig(t, &fake.Alert{}, func(o *compose.Options) {
		o.Relay, o.APNs, o.Platform.Attest = base, relay.Development, &fake.Attester{}
	}, compose.OpenOnce)
	db, err := store.Open(filepath.Join(r.home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = db.SavePushRegistration(context.Background(), store.PushRegistration{Subscription: "sub-1",
		PushURL: "https://push.example.org/v1/push/sub-1", Account: r.account, Method: push.KindJMAP, Handle: "ps1"})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	r.imap.Deliver(hello, "INBOX")
	if _, err := r.engine.RefreshAccount(context.Background(), r.account.ID, wait.Deadline()); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"aps":{"alert":{"loc-key":"push.newMail"},"mutable-content":1,"sound":"default"},"s":"sub-1"}`)
	if got := pushReceived(t, r.engine, payload); !got.Known || got.Account != string(r.account.ID) || got.Why != "nothingNew" {
		t.Fatalf("the first push %+v", got)
	}
	r.imap.Deliver([]byte("From: Eva <eva@example.org>\r\nTo: jk@example.org\r\nSubject: Pushed\r\nMessage-ID: <pushed@example.org>\r\n"+
		"Date: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n\r\nHello\r\n"), "INBOX")
	got := pushReceived(t, r.engine, payload)
	if got.Why != "found" || len(got.Notices) != 1 || got.Notices[0].Subject != "Pushed" || got.Notices[0].From.Email != "eva@example.org" {
		t.Fatalf("the push for new mail %+v", got)
	}
	if got := pushReceived(t, r.engine, []byte(`{"s":"sub-gone"}`)); got.Known || got.Why != "unknownSubscription" {
		t.Fatalf("an unknown subscription %+v", got)
	}
	// What the extension then showed is in the journal by the push's account.
	owner, err := client.Over(context.Background(), r.engine.OwnerPipe(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	end, err := owner.Run(context.Background(), protocol.CommandRequest{Command: "push.shown", Params: map[string]string{
		"payload": base64.StdEncoding.EncodeToString(payload), "why": "found", "shown": "details"}}, nil)
	if err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("push.shown: %+v %v", end, err)
	}
	end, err = owner.Run(context.Background(), protocol.CommandRequest{Command: "diagnostics.journal"}, nil)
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
}
