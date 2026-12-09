// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package composetest runs the open daemon on the fake servers, for the end-to-end tests of the
// clients, which may not compose a daemon themselves. Nothing in the product imports it.
package composetest

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// Daemon is the open registry served over a socket in a home of its own, its one account on the
// test's IMAP and SMTP servers, the owner's answer to every confirm from a fake system alert, and
// the owner's standing rules in a store of their own, ask until a test sets one.
type Daemon struct {
	Home    string
	Client  *client.Client
	server  *transport.Server
	ctx     context.Context
	Alert   *fake.Alert
	Account model.Account
	env     *mailtest.Env
	rules   *store.Store
}

// Server is a server on the loopback, as the fake servers are.
type Server interface {
	Host() string
	Port() uint16
}

// Options is the account the daemon keeps, on the test's servers.
type Options struct {
	IMAP, SMTP     Server
	User, Password string
	// Allow is the owner's answer to every confirm.
	Allow bool
	// CalDAV and CardDAV are the account's calendar and contacts servers, synced beside its mail;
	// none is looked for when both are empty.
	CalDAV, CardDAV string
	// DefaultSignature has the account carry the default signature, as one added through the
	// daemon does (SignatureIsDefault, empty).
	DefaultSignature bool
	// JMAP is the account's server's JMAP (the fake JMAP server), nil for none: the daemon finds it
	// offered as at a start, and the account's mail comes over it.
	JMAP Server
}

// Start serves the daemon until the test ends, with the account added and its mail brought in,
// and answers it once a client reaches it.
func Start(t *testing.T, o Options) *Daemon {
	t.Helper()
	dav := o.CalDAV != "" || o.CardDAV != ""
	d := &Daemon{Alert: &fake.Alert{Allow: o.Allow}, env: mailtest.NewWith(t, mailtest.Options{DAV: dav})}
	if o.JMAP != nil {
		at := "http://" + net.JoinHostPort(o.JMAP.Host(), strconv.Itoa(int(o.JMAP.Port())))
		d.env.Accounts.JMAPHost = func(model.Account) string { return at }
	}
	d.Account = d.env.AddAccount(t, "Göran", o.User, o.Password,
		mailtest.Loopback(o.IMAP.Host(), o.IMAP.Port()), mailtest.Loopback(o.SMTP.Host(), o.SMTP.Port()),
		func(a *model.Account) {
			a.SignatureIsDefault = o.DefaultSignature
			if dav {
				a.CalDAV, a.CardDAV = o.CalDAV, o.CardDAV
				a.CalDAVOff, a.CardDAVOff = o.CalDAV == "", o.CardDAV == ""
			}
		})
	if o.JMAP != nil {
		// As the engine decides at each start: the server offers JMAP, and the account moves to it.
		if err := d.env.Coordinator.DecideProtocols(context.Background()); err != nil {
			t.Fatal(err)
		}
		d.env.Sync(t)
	}

	// A short home: a socket's path has a small limit on some systems.
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d.Home = dir + "/home"
	d.rules, err = store.Open(filepath.Join(t.TempDir(), "rules.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.rules.Close() })
	set := compose.OpenSettings(d.env.Accounts, d.env.Coordinator, d.env.DAV, nil)
	cfg := transport.Config{Home: d.Home, Version: compose.Version, Plan: "open",
		Registry: compose.Registry(d.Home, "open", d.env.Accounts, d.env.Coordinator, d.env.DAV, nil, nil, nil),
		Settings: set, Grants: set.Grants(),
		Platform: platform.Services{Alert: d.Alert}, Rules: d.rules}
	ctx, cancel := context.WithCancel(context.Background())
	server, err := transport.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		_ = server.Listen(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	wait.Until(t, "the daemon to answer", func() bool {
		c, err := client.Dial(context.Background(), d.Home, client.NoStart())
		if err != nil {
			return false
		}
		d.Client = c
		return true
	})
	t.Cleanup(func() { _ = d.Client.Close() })
	d.server, d.ctx = server, ctx
	return d
}

// Flush sends what the account's queue holds now, as its delay passing would: its mail, and its
// calendars' and contacts' changes and the mail they bring.
func (d *Daemon) Flush(t *testing.T) {
	t.Helper()
	d.env.SendChanges(t)
}

// SetRule sets the owner's standing rule for a class (send or delete) of the daemon's account, as
// the gate reads it for the next command.
func (d *Daemon) SetRule(t *testing.T, class, rule string) {
	t.Helper()
	if err := d.rules.SetRule(string(d.Account.ID), class, rule); err != nil {
		t.Fatal(err)
	}
}

// Owner opens the owner's own connection, as an app that links the engine has it. Opened only by a
// test that wants it: a connected owner is where the gate's confirms go.
func (d *Daemon) Owner(t *testing.T) *client.Client {
	t.Helper()
	owner, err := client.Over(context.Background(), d.server.OwnerPipe(d.ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	return owner
}
