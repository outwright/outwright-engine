// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/client"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
)

// closedSource is a composition's source of attention items, as the full build registers its keys'
// and certificates'.
type closedSource struct{}

func (closedSource) Attention(context.Context, model.AccountID) ([]model.AttentionItem, error) {
	return []model.AttentionItem{{ID: "test.item"}}, nil
}

// attentionOf is the account's attention items as accounts.list gives them.
func (r *rig) attentionOf(t *testing.T) []accountscmd.AttentionItem {
	t.Helper()
	end, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "accounts.list"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var list accountscmd.ListAnswer
	if err := json.Unmarshal(end.Payload, &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list.Accounts {
		if a.ID == string(r.account.ID) {
			return a.Attention
		}
	}
	t.Fatalf("the account is not listed: %s", end.Payload)
	return nil
}

// send sends a message to bo@example.org as mail.write does, once the account's folders are in
// (a write before the first sync has no Drafts to keep it in), and fails on a refusal.
func (r *rig) send(t *testing.T) {
	t.Helper()
	r.refresh(t)
	end, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "mail.write",
		Params: map[string]string{"to": "bo@example.org", "subject": "Hi", "send": "yes"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if end.Type == protocol.TypeError {
		t.Fatalf("the send was refused: %s %s", end.Code, end.Msg)
	}
}

func ids(items []accountscmd.AttentionItem) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.ID)
	}
	return out
}

// What needs the owner's attention is in accounts.list, from every source registered (a
// composition's too), and a change of it is told as the attention broadcast: a send refused for
// good is an item, told to the clients without their asking.
func TestAttentionPushed(t *testing.T) {
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Attention = func(compose.Pieces) []accounts.AttentionSource { return []accounts.AttentionSource{closedSource{}} }
	})
	if got := ids(r.attentionOf(t)); !slices.Equal(got, []string{"test.item"}) {
		t.Fatalf("attention %v, want the composition's item", got)
	}
	listener, err := client.Dial(context.Background(), r.home, client.NoStart(), client.WithBroadcasts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	told := make(chan string, 64)
	listener.OnBroadcast(func(e protocol.Event) {
		if e.Type != protocol.TypeAttention {
			return
		}
		var p struct {
			Account string `json:"account"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		select {
		case told <- p.Account:
		default:
		}
	})
	r.smtp.RefuseRecipientOnce("bo@example.org", 550)
	r.send(t)
	// As a client does, the attention is read again at each broadcast for the account, until a read
	// after one shows the refused send: other changes of the account's attention may be told first.
	var items []accountscmd.AttentionItem
	i := -1
	for range 100 {
		if wait.Recv(t, "the refused send told as an attention broadcast", told) != string(r.account.ID) {
			continue
		}
		items = r.attentionOf(t)
		if i = slices.IndexFunc(items, func(i accountscmd.AttentionItem) bool { return i.ID == "send.failed" }); i >= 0 {
			break
		}
	}
	if i < 0 || items[i].Code == "" || items[i].Retryable {
		t.Fatalf("attention %+v, want the send refused for good", items)
	}
	if !slices.Contains(ids(items), "test.item") {
		t.Errorf("attention %v lost the composition's item", ids(items))
	}
}

// A send the server refused for now, waiting in the queue to be tried again, is an item too, said
// to be tried again.
func TestAttentionOfASendTriedAgain(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	// Refused for as long as the test looks: a send refused once is tried again at once, and gone
	// from the queue before a look could find it waiting.
	r.smtp.RefuseRecipient("bo@example.org", 450)
	t.Cleanup(r.smtp.AcceptAllRecipients)
	r.send(t)
	var items []accountscmd.AttentionItem
	i := -1
	wait.Until(t, "the send waiting to be tried again among what needs attention", func() bool {
		items = r.attentionOf(t)
		i = slices.IndexFunc(items, func(i accountscmd.AttentionItem) bool { return i.ID == "send.failed" })
		return i >= 0
	})
	if !items[i].Retryable || items[i].Code == "" {
		t.Fatalf("attention %+v, want a send to be tried again", items)
	}
}
