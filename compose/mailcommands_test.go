// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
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
	return newDaemonOnFakesAs(t, &fake.Alert{Allow: allow}, nil, configure...)
}

// newDaemonOnFakesAs is newDaemonOnFakes with the alert given, answering through as when it is set
// (a wrapper that records its calls on alert).
func newDaemonOnFakesAs(t *testing.T, alert *fake.Alert, as platform.Alerter, configure ...func(*transport.Config, *mailtest.Env)) *daemonOnFakes {
	t.Helper()
	if as == nil {
		as = alert
	}
	d := &daemonOnFakes{alert: alert, imap: imapserver.Start(t, imapserver.Options{})}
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
		Registry: Registry(home, "open", env.Accounts, env.Coordinator, env.DAV, nil, nil, nil), Platform: platform.Services{Alert: as}}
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
