// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/transport"
)

// daemonOnFakes is the open registry served over a socket, its mail on fake servers holding ten
// messages, and the owner's answer to every confirm from a system alert.
type daemonOnFakes struct {
	alert  *fake.Alert
	client *client.Client
	imap   *imapserver.Server
	smtp   *smtpserver.Server
	env    *mailtest.Env
	home   string
}

func newDaemonOnFakes(t *testing.T, allow bool, configure ...func(*transport.Config, *mailtest.Env)) *daemonOnFakes {
	t.Helper()
	d := &daemonOnFakes{alert: &fake.Alert{Allow: allow}, imap: imapserver.Start(t, imapserver.Options{})}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	d.smtp = smtp
	for _, folder := range [][2]string{{"Trash", `\Trash`}, {"Drafts", `\Drafts`}, {"Sent", `\Sent`}} {
		d.imap.AddFolder(folder[0], folder[1])
	}
	for i := range 10 {
		d.imap.Deliver([]byte(fmt.Sprintf("From: bo@example.org\r\nTo: %s\r\nSubject: Message %d\r\nDate: Mon, 02 Nov 2026 09:%02d:00 +0000\r\n\r\nHello\r\n",
			imapserver.User, i, i)), "INBOX")
	}
	env := mailtest.New(t)
	d.env = env
	env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(d.imap.Host(), d.imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))

	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	home := dir + "/home"
	cfg := transport.Config{Home: home, Version: Version, Plan: "open",
		Registry: Registry(home, "open", env.Accounts, env.Coordinator, env.DAV, nil, nil, nil), Platform: platform.Services{Alert: d.alert}}
	for _, c := range configure {
		c(&cfg, env)
	}
	d.home = home
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		_ = transport.Serve(ctx, cfg)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	wait.Until(t, "the daemon to answer", func() bool {
		c, err := client.Dial(context.Background(), home, client.NoStart())
		if err != nil {
			return false
		}
		d.client = c
		t.Cleanup(func() { _ = c.Close() })
		return true
	})
	return d
}

func (d *daemonOnFakes) run(t *testing.T, command string, params map[string]string) protocol.Event {
	t.Helper()
	end, err := d.client.Run(context.Background(), protocol.CommandRequest{Command: command, Params: params}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return end
}

// inbox is the wire ids of the Inbox's messages.
func (d *daemonOnFakes) inbox(t *testing.T) []string {
	t.Helper()
	end := d.run(t, "mail.search", map[string]string{"query": "folder:inbox", "limit": "100"})
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &page) != nil {
		t.Fatalf("search: %+v", end)
	}
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

// mail.delete asks the owner once for the whole call, not once per id; a no deletes nothing,
// and a yes deletes every one.
func TestDeleteAsksOnceForTheCall(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow %v", allow), func(t *testing.T) {
			d := newDaemonOnFakes(t, allow)
			ids := d.inbox(t)
			if len(ids) != 10 {
				t.Fatalf("%d messages", len(ids))
			}
			end := d.run(t, "mail.delete", map[string]string{"ids": strings.Join(ids, ",")})
			if n := len(d.alert.Calls()); n != 1 {
				t.Errorf("the owner was asked %d times", n)
			}
			left := len(d.inbox(t))
			switch {
			case !allow && (end.Code != protocol.CodeDeclined || left != 10):
				t.Errorf("declined: %+v, %d left", end, left)
			case allow && (end.Type != protocol.TypeResult || left != 0):
				t.Errorf("allowed: %+v, %d left", end, left)
			}
		})
	}
}

// rulesOf is the owner's standing rules in memory, ask where none is set.
type rulesOf struct {
	mu    sync.Mutex
	rules map[string]string
}

func (r *rulesOf) Rule(account, class string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rule, ok := r.rules[account+"/"+class]; ok {
		return rule, nil
	}
	return "ask", nil
}

func (r *rulesOf) SetRule(account, class, rule string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rules == nil {
		r.rules = map[string]string{}
	}
	r.rules[account+"/"+class] = rule
	return nil
}

// A message that can't be composed fails, and the owner is asked nothing.
func TestAWriteThatCannotBeComposedAsksNothing(t *testing.T) {
	d := newDaemonOnFakes(t, true)
	end := d.run(t, "mail.write", map[string]string{"to": "nobody at all", "subject": "Hi", "send": "yes"})
	if end.Code != protocol.CodeResolveFailed || len(d.alert.Calls()) != 0 {
		t.Fatalf("got %+v, %d alerts", end, len(d.alert.Calls()))
	}
}

// A draft written again from another account touches the account it leaves too: a never rule
// there refuses it, and the draft stays where it was.
func TestANeverRuleOnTheAccountADraftLeavesRefusesIt(t *testing.T) {
	rules := &rulesOf{}
	var first, second model.AccountID
	d := newDaemonOnFakes(t, true, func(cfg *transport.Config, env *mailtest.Env) {
		cfg.Rules = rules
		list, err := env.Coordinator.Accounts(context.Background())
		if err != nil || len(list) != 1 {
			t.Fatalf("accounts %v, %v", list, err)
		}
		first = list[0].ID
		other := imapserver.Start(t, imapserver.Options{})
		other.AddFolder("Drafts", `\Drafts`)
		other.AddFolder("Trash", `\Trash`)
		smtp := smtpserver.Start(t, smtpserver.Options{})
		second = env.AddAccount(t, "B", imapserver.User, imapserver.Password,
			mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(smtp.Host(), smtp.Port())).ID
	})
	d.imap.AddFolder("Drafts", `\Drafts`)
	_ = rules.SetRule(string(first), "send", "always")
	_ = rules.SetRule(string(second), "send", "always")
	end := d.run(t, "mail.write", map[string]string{"account": string(first), "to": "bo@example.org", "subject": "Stays"})
	var kept struct {
		Draft string `json:"draft"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &kept) != nil {
		t.Fatalf("the draft: %+v", end)
	}
	_ = rules.SetRule(string(first), "send", "never")
	end = d.run(t, "mail.write", map[string]string{"kind": "draft", "id": kept.Draft, "account": string(second)})
	if end.Code != protocol.CodeRefused {
		t.Fatalf("got %+v", end)
	}
	end = d.run(t, "mail.search", map[string]string{"query": "folder:drafts"})
	var page struct {
		Messages []struct {
			ID      string `json:"id"`
			Account string `json:"account"`
		} `json:"messages"`
	}
	if json.Unmarshal(end.Payload, &page) != nil || len(page.Messages) != 1 || page.Messages[0].ID != kept.Draft ||
		page.Messages[0].Account != string(first) {
		t.Errorf("drafts %+v", page.Messages)
	}
}
