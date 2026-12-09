// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

type nobody struct{}

func (nobody) Progress(string) {}
func (nobody) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, nil
}

// accounts.list gives each account's id, name, address, provider and how its sync stands, and
// never a secret.
func TestListGivesEachAccountAndItsSync(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	env := mailtest.New(t)
	a := env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))

	reg := commands.NewRegistry()
	for _, s := range accountscmd.Read(env.Coordinator, nil) {
		reg.Add(s)
	}
	spec, params, err := reg.Resolve("accounts.list", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := spec.Run(context.Background(), commands.Request{Params: params}, nobody{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Payload)
	var got accountscmd.ListAnswer
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := accountscmd.Account{ID: string(a.ID), Name: "Example", DefaultName: "Example", SenderName: "Göran", Address: imapserver.User, Provider: string(model.Standard),
		Sync: accountscmd.Sync{State: "synced", Pending: 0, Work: []accountscmd.Work{}}, Attention: []accountscmd.AttentionItem{}}
	if len(got.Accounts) == 1 {
		if _, err := time.Parse(time.RFC3339, got.Accounts[0].Sync.SyncedAt); err != nil {
			t.Errorf("synced at %q", got.Accounts[0].Sync.SyncedAt)
		}
		got.Accounts[0].Sync.SyncedAt = ""
	}
	if len(got.Accounts) != 1 || !reflect.DeepEqual(got.Accounts[0], want) {
		t.Errorf("got %+v, want %+v", got.Accounts, want)
	}
	if strings.Contains(string(b), imapserver.Password) {
		t.Error("the answer carries the password")
	}
}

// An account whose sync failed says beside its state which part failed and the failure's code.
func TestListNamesThePartAnAccountFailedInAndItsCode(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	env := mailtest.New(t)
	env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))
	imap.Stop()
	// An unreachable server is the account's failure from the second sync that cannot reach it.
	env.Coordinator.RefreshAll(context.Background())
	env.Coordinator.RefreshAll(context.Background())
	reg := commands.NewRegistry()
	for _, s := range accountscmd.Read(env.Coordinator, nil) {
		reg.Add(s)
	}
	spec, params, err := reg.Resolve("accounts.list", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := spec.Run(context.Background(), commands.Request{Params: params}, nobody{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Payload)
	var got accountscmd.ListAnswer
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Accounts) != 1 {
		t.Fatalf("got %+v", got.Accounts)
	}
	if s := got.Accounts[0].Sync; s.State != "offline" || s.Area != "mail" || !strings.HasPrefix(s.Code, "imap.net") {
		t.Errorf("sync %+v", s)
	}
}

// An account's name and address are the owner's, given or confirmed by them: accounts.list marks
// every string of its answer trusted, so an agent is not taught to read past the frame.
func TestListTrustsTheOwnersOwnValues(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	env := mailtest.New(t)
	env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))
	reg := commands.NewRegistry()
	for _, s := range accountscmd.Read(env.Coordinator, nil) {
		reg.Add(s)
	}
	spec, params, err := reg.Resolve("accounts.list", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := spec.Run(context.Background(), commands.Request{Params: params}, nobody{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Payload)
	var payload any
	_ = json.Unmarshal(b, &payload)
	var untrusted []string
	var walk func(v any, under bool)
	walk = func(v any, under bool) {
		switch v := v.(type) {
		case string:
			if !under {
				untrusted = append(untrusted, v)
			}
		case []any:
			for _, x := range v {
				walk(x, under)
			}
		case map[string]any:
			for k, x := range v {
				walk(x, under || slices.Contains(spec.Trusted, k))
			}
		}
	}
	walk(payload, false)
	if len(untrusted) != 0 {
		t.Errorf("not trusted: %q", untrusted)
	}
}

// accounts.list gives each account's work now, as the activity broadcast tells it.
func TestListGivesEachAccountsWork(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	board := activity.New(time.Now, nil, nil)
	env := mailtest.NewWith(t, mailtest.Options{Board: board})
	a := env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))
	search := board.Start(a.ID, activity.KindSearch, 0)
	search.Wait(activity.WaitServer)
	board.Start(a.ID, activity.KindFetchAhead, 7)

	reg := commands.NewRegistry()
	for _, s := range accountscmd.Read(env.Coordinator, nil) {
		reg.Add(s)
	}
	spec, params, err := reg.Resolve("accounts.list", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := spec.Run(context.Background(), commands.Request{Params: params}, nobody{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Payload)
	var got struct {
		Accounts []struct {
			Sync struct {
				Work []map[string]any `json:"work"`
			} `json:"sync"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(b, &got); err != nil || len(got.Accounts) != 1 {
		t.Fatalf("%s: %v", b, err)
	}
	want := []map[string]any{{"kind": "search", "waiting": "server"}, {"kind": "fetch_ahead", "folder": "f7"}}
	if !reflect.DeepEqual(got.Accounts[0].Sync.Work, want) {
		t.Errorf("work %v, want %v", got.Accounts[0].Sync.Work, want)
	}
}
