// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package mailtest builds the mail service on a store of its own, for the tests of the layers
// above it (the commands), which may not open the store themselves. Nothing in the product
// imports it.
package mailtest

import (
	"context"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// Env is a store in the test's temporary directory, the accounts service on it with secrets in
// memory, and a mail coordinator not started: its queue is sent when a test runs it.
type Env struct {
	Coordinator *mail.Coordinator
	Accounts    *accounts.Service
	// DAV is the calendars and contacts beside the mail, nil unless asked for (Options.DAV).
	DAV      *davsync.Service
	Notifier *fake.Notifier
	store    *store.Store
	secrets  *fake.Secrets
	// kept are the folders Sync has kept up to date, each once when first seen.
	kept map[model.FolderID]bool
}

// Options shapes an Env.
type Options struct {
	// DAV syncs each account's calendars and contacts beside its mail (davsync), with reminders
	// handed to a fake notifier. Nothing is looked for on the network: an account's DAV servers
	// are the ones AddAccount is given.
	DAV bool
	// Now and Zone are the calendars' clock and zone; nil is the system's.
	Now  func() time.Time
	Zone func() *time.Location
	// Protections are the build's ways of protecting mail; none is the open build's.
	Protections []mail.Protection
	// Events is told what changes, as the daemon's broadcasts are; nil tells no one.
	Events mail.Events
	// SearchLimit is how long each account is given to answer a search on the servers; zero is
	// the coordinator's own.
	SearchLimit time.Duration
	// SearchWithin, when set, bounds each account's part of a search on the servers in place of
	// SearchLimit, ended by the test by hand (mail.CoordinatorConfig.SearchWithin).
	SearchWithin func(context.Context) (context.Context, context.CancelFunc)
	// Board is where the coordinator puts its work; nil is a board of its own.
	Board *activity.Board
	// FetchAhead leaves fetching ahead on. The Env's coordinator is never started, so no pass
	// fetches a body ahead: by default fetching ahead is off, as nothing would fetch the bodies its
	// syncs leave waiting, so its mail is searchable by what is stored at once.
	FetchAhead bool
}

// New is an empty Env, closed when the test ends.
func New(t testing.TB) *Env { return NewWith(t, Options{}) }

// NewWith is an empty Env shaped by o.
func NewWith(t testing.TB, o Options) *Env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if !o.FetchAhead {
		if err := st.SetDeviceFetchAheadOn(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	}
	e := &Env{store: st, secrets: &fake.Secrets{}}
	e.Accounts = &accounts.Service{Store: st, Secrets: e.secrets, Providers: accounts.NewRegistry(accounts.Standard{}),
		TLS: lineconn.Options{Dial: dialNoNames}}
	cfg := mail.CoordinatorConfig{Store: st, Accounts: e.Accounts, ActionDelay: time.Hour, PollInterval: time.Hour,
		Protections: mail.NewProtections(o.Protections...), Events: o.Events, SearchLimit: o.SearchLimit,
		SearchWithin: o.SearchWithin, Board: o.Board}
	if o.DAV {
		e.NoDAV()
		e.Notifier = &fake.Notifier{}
		locks := &accounts.Locks{}
		// The calendars and contacts go to the fakes on loopback, and a server named answers no
		// such host without a name looked up.
		e.DAV = davsync.New(davsync.Config{Store: st, Accounts: e.Accounts, Locks: locks, Notifier: e.Notifier, Now: o.Now, Zone: o.Zone,
			HTTP: dav.NewHTTPClient(lineconn.Options{Dial: dialNoNames})})
		cfg.Locks, cfg.Companion, cfg.ClockInterval, cfg.Now = locks, e.DAV, time.Hour, o.Now
		// After the coordinator stops, before the store closes.
		t.Cleanup(func() { _ = e.DAV.PauseReminders(context.Background()) })
	}
	e.Coordinator = mail.NewCoordinator(cfg)
	t.Cleanup(e.Coordinator.Stop)
	return e
}

// Secrets is the secrets the Env keeps, in memory.
func (e *Env) Secrets() *fake.Secrets { return e.secrets }

// Store is the store the env's coordinator keeps.
func (e *Env) Store() *store.Store { return e.store }

// Loopback is a plain endpoint on the loopback, as the fake servers listen.
func Loopback(host string, port uint16) model.Endpoint {
	return model.Endpoint{Host: host, Port: port, Security: string(lineconn.PlainLoopbackOnly)}
}

// AddAccount keeps an account on the owner's own server, its password in the secrets, and
// brings its folders and mail in (and its calendars and contacts, with Options.DAV). Each shape
// changes the account before it is kept: its CalDAV and CardDAV addresses, say.
func (e *Env) AddAccount(t testing.TB, name, email, password string, imap, smtp model.Endpoint, shape ...func(*model.Account)) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), email, imap, smtp)
	a.DisplayName = name
	for _, f := range shape {
		f(&a)
	}
	if err := e.store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := accounts.KeepSecret(e.secrets, accounts.PasswordKey(a.ID), a, model.NewSecret(password)); err != nil {
		t.Fatal(err)
	}
	if err := e.Coordinator.AccountsChanged(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Sync(t)
	return a
}

// SendChanges sends what every account's queue holds now, as its delay passing would: the mail's
// queue, the calendars' and contacts' changes, then the mail those brought (a meeting's reply).
func (e *Env) SendChanges(t testing.TB) {
	t.Helper()
	ctx := context.Background()
	list, err := e.store.Accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if err := e.Coordinator.Queue().Run(ctx, a.ID); err != nil {
			t.Fatalf("the queue: %v", err)
		}
		if e.DAV == nil {
			continue
		}
		e.DAV.Queued(ctx, a)
		if err := e.DAV.Changes(ctx, a); err != nil {
			t.Fatalf("the calendar and contact changes: %v", err)
		}
		if err := e.Coordinator.Queue().Run(ctx, a.ID); err != nil {
			t.Fatalf("the queue: %v", err)
		}
	}
	e.Settle(t)
}

// Settle waits until the reminders asked for are handed to the notifier (they are planned beside
// what asked for them); without DAV it does nothing.
func (e *Env) Settle(t testing.TB) {
	t.Helper()
	if e.DAV == nil {
		return
	}
	if err := e.DAV.SettleReminders(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Sync brings every account in step with its server, and fails the test on a failure.
// Every folder the commands' tests see is kept up to date (store.ModeKept), as each was before
// folders had sync modes: a refresh then brings in every folder, Junk, Trash, Drafts and the
// owner's own among them. A mode set afterwards stays.
func (e *Env) Sync(t testing.TB) {
	t.Helper()
	e.Coordinator.RefreshAll(context.Background())
	for _, f := range e.keepEveryFolder(t) {
		e.Coordinator.RefreshShown(context.Background(), mail.InFolder(f))
	}
	// As the pass of fetching ahead after a sync ends (the coordinator is never started here).
	e.Coordinator.SettleSearch(context.Background())
	e.Settle(t)
	list, err := e.store.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if err := e.Coordinator.LastError(a.ID); err != nil {
			t.Fatalf("syncing %s: %v", a.Email, err)
		}
	}
}

// keepEveryFolder keeps every folder not seen before up to date; the folders it kept.
func (e *Env) keepEveryFolder(t testing.TB) []model.FolderID {
	t.Helper()
	ctx := context.Background()
	list, err := e.store.Accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.kept == nil {
		e.kept = map[model.FolderID]bool{}
	}
	var out []model.FolderID
	for _, a := range list {
		folders, err := e.store.Folders(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range folders {
			if e.kept[f.ID] {
				continue
			}
			e.kept[f.ID] = true
			if mode, err := e.store.FolderSyncMode(ctx, f.ID); err == nil && mode == store.ModeOnOpen {
				if err := e.store.SetFolderSyncMode(ctx, f.ID, store.ModeKept); err != nil {
					t.Fatal(err)
				}
				out = append(out, f.ID)
			}
		}
	}
	return out
}

// Folder is the account's folder of a kind.
func (e *Env) Folder(t testing.TB, account model.AccountID, kind model.FolderKind) model.Folder {
	t.Helper()
	f, ok := e.FolderOf(t, account, kind)
	if !ok {
		t.Fatalf("no %s folder", kind)
	}
	return f
}

// FolderOf is the account's folder of kind, false when it has none.
func (e *Env) FolderOf(t testing.TB, account model.AccountID, kind model.FolderKind) (model.Folder, bool) {
	t.Helper()
	folders, err := e.store.Folders(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		if f.Kind == kind {
			return f, true
		}
	}
	return model.Folder{}, false
}

// Messages are the held messages of a folder, by uid.
func (e *Env) Messages(t testing.TB, folder model.FolderID) map[uint32]model.MessageID {
	t.Helper()
	index, err := e.store.FolderIndexRange(context.Background(), folder, 1, math.MaxUint32, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

// Forget removes a message from the store, as one gone from the server.
func (e *Env) Forget(t testing.TB, id model.MessageID) {
	t.Helper()
	if err := e.store.RemoveMessage(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// DropsABody lets go of one body of the account's to make room, as fetching ahead does, sparing
// what was opened since spared; whether one went.
func (e *Env) DropsABody(t testing.TB, account model.AccountID, spared time.Time) bool {
	t.Helper()
	far := time.Now().AddDate(1, 0, 0)
	_, dropped, err := e.store.DropOldestBody(context.Background(), store.DropRule{Before: far, Now: far,
		Accounts: []model.AccountID{account}, Spared: spared})
	if err != nil {
		t.Fatal(err)
	}
	return dropped
}

// HasBody is whether the message's body is held.
func (e *Env) HasBody(t testing.TB, id model.MessageID) bool {
	t.Helper()
	row, err := e.store.Message(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row.HasBody
}

// DropFolders forgets the account's folders of these kinds here, as an account whose folders are
// not all known yet.
func (e *Env) DropFolders(t testing.TB, account model.AccountID, kinds ...model.FolderKind) {
	t.Helper()
	folders, err := e.store.Folders(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	kept := folders[:0]
	for _, f := range folders {
		if !slices.Contains(kinds, f.Kind) {
			kept = append(kept, f)
		}
	}
	if err := e.store.ReplaceFolders(context.Background(), account, kept); err != nil {
		t.Fatal(err)
	}
}

// dns answers the service records it holds, and nothing else.
type dns map[string][]doh.SRV

func (d dns) SRV(_ context.Context, name string) ([]doh.SRV, error) { return d[name], nil }
func (d dns) MX(context.Context, string) ([]doh.MX, error)          { return nil, nil }

// Discover makes the accounts service find a domain's servers at these hosts and ports (DNS SRV
// records for IMAP and submission, both over TLS), and look for no calendars or contacts on the
// network.
func (e *Env) Discover(domain, imapHost string, imapPort uint16, smtpHost string, smtpPort uint16) {
	e.Accounts.DoH = dns{
		"_imaps._tcp." + domain:       {{Target: imapHost, Port: imapPort}},
		"_submissions._tcp." + domain: {{Target: smtpHost, Port: smtpPort}},
	}
	e.NoDAV()
}

// NoDAV makes the accounts service find no calendars or contacts, and no offer of a sign-in by
// OAuth: every lookup is answered with none.
func (e *Env) NoDAV() {
	if e.Accounts.DoH == nil {
		e.Accounts.DoH = dns{}
	}
	e.Accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) { return nil, false, true }
	e.Accounts.LookupOAuth = func(context.Context, string, accounts.Discovery, string, string, string, bool) (accounts.OAuthOffer, bool) {
		return accounts.OAuthOffer{}, false
	}
}

// dialNoNames connects to an address whose host is an IP address or localhost (a fake on
// loopback), as a net.Dialer does, and answers any other host with no such host, as a resolver
// does for a name that does not exist: no test looks a name up (fakes.Dial, which services may not
// import).
func dialNoNames(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "localhost" {
		host, address = "127.0.0.1", net.JoinHostPort("127.0.0.1", port)
	}
	if net.ParseIP(host) == nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}
