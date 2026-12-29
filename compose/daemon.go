// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package compose holds what every composition of the daemon shares: the open registry and
// running the daemon. A composition (cmd/outwrightd, the closed build's) chooses its platform
// services, plan and extra commands and calls Daemon. Like cmd/, it may import every layer.
package compose

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	contactscmd "github.com/outwright/outwright-engine/commands/contacts"
	diagnosticscmd "github.com/outwright/outwright-engine/commands/diagnostics"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	pushcmd "github.com/outwright/outwright-engine/commands/push"
	"github.com/outwright/outwright-engine/commands/settings"
	setupcmd "github.com/outwright/outwright-engine/commands/setup"
	synccmd "github.com/outwright/outwright-engine/commands/sync"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// Version is the build's version, set by the release with -ldflags; a local build is a dev build.
var Version = "dev-local"

// Options is one composition's choice.
type Options struct {
	Plan string
	// Connections is how many connections each IMAP account may have open: mail.PhoneBudget for
	// an engine linked in a phone app, zero mail.DaemonBudget.
	Connections mail.Budget
	// Store is how the store holds its database open: PhoneStore for an engine linked in a phone
	// app, zero DaemonStore.
	Store store.OpenOptions
	// JMAPHost is where an account's JMAP server is (host[:port], or with its scheme); nil is its
	// IMAP host.
	JMAPHost func(model.Account) string
	// JMAPHTTP is the client JMAP servers are asked with; nil is each one's own.
	JMAPHTTP *http.Client
	// SievePort is where an account's ManageSieve listens on its IMAP host, for its blocked
	// senders; nil is mail.ManageSievePort (4190).
	SievePort func(model.Account) uint16
	// Version is the build's version when the app gives it (the phone's, from its build values);
	// empty is Version, the one the binary is stamped with.
	Version  string
	Platform platform.Services
	// Providers is the composition's providers beside the owner's own server, made on the
	// daemon's secret store; nil adds none.
	Providers func(platform.Secrets) []accounts.Provider
	// Protections makes the composition's ways of protecting mail (encrypting, signing) on the
	// daemon's store file and secret store, and the stores they keep open (Stores); nil makes
	// none, as the open build has.
	Protections func(storePath string, secrets platform.Secrets) ([]mail.Protection, Stores, error)
	// Sealer makes, on the daemon's secret store, what keeps the mail the protections decrypt
	// encrypted in the store; nil makes none, as the open build, which decrypts nothing, has.
	Sealer func(secrets platform.Secrets) store.Sealer
	// Extra adds the composition's own commands to the open registry, made on the daemon's
	// pieces; nil adds none.
	Extra func(r *commands.Registry, p Pieces)
	// SetupParts are the composition's own parts of a setup (the closed build's keys and
	// certificates) beside the open ones, made on the daemon's pieces; nil adds none.
	SetupParts func(p Pieces) []setup.Part
	// Settings adds the composition's own settings to the open ones (the closed build's OpenPGP
	// and S/MIME per account), made on the daemon's pieces; nil adds none.
	Settings func(r *settings.Registry, p Pieces)
	// DoH is where addresses' servers and mail exchangers are looked up; nil is Cloudflare's DNS
	// over HTTPS.
	DoH doh.Resolver
	// Relay is the push relay's base (its …/v1) and APNs the environment of the device's token,
	// from the build's values. Push is offered only with a relay and RelayAuth; without
	// either the push commands say push is not offered.
	Relay *url.URL
	APNs  relay.Environment
	// RelayAuth is the transport that proves the app to the relay with each request, over the one
	// given; nil in a build that has none, as the open build.
	RelayAuth func(http.RoundTripper) http.RoundTripper
	// ClientDocument is the https URL of the build's OAuth Client ID Metadata Document, the client
	// id an own server that offers no dynamic registration may know Outwright by; "" is none, as the
	// open build has.
	ClientDocument string
	// PushMethods are the composition's push methods, in the order they are tried, made on the
	// daemon's pieces; nil adds none.
	PushMethods func(p Pieces) []push.Method
	// AddressSources are where the composition learns an account's addresses from its server, in
	// the order asked, made on the daemon's pieces.
	AddressSources func(p Pieces) []accounts.AddressSource
	// Attention are the composition's sources of what needs the owner's attention beside the open
	// build's, asked after it, made on the daemon's pieces; nil adds none. A source's Changed cue
	// (Pieces.Attention's Look) has the account looked at again.
	Attention func(p Pieces) []accounts.AttentionSource
	// Now is the engine's clock, which the calendar's windows and the reminders are planned on;
	// nil is time.Now. Only an e2e build sets it (its clock offset).
	Now func() time.Time
	// ReservedFolders are the names of folders the composition keeps for itself at the top of a
	// mailbox, never listed over any protocol, made on the daemon's pieces; nil reserves none.
	ReservedFolders func(p Pieces) []string
	// AfterRefresh are the composition's hooks run for each account a refresh brought in step,
	// once it is done, made on the daemon's pieces; nil adds none.
	AfterRefresh func(p Pieces) []func(context.Context, model.AccountID)
	// CloseGrace bounds each wait of the engine's close (the reminder being handed over, the
	// journal's flush): nil is cancelGrace on the system's clock. A test's ends when it says.
	CloseGrace func(context.Context) (context.Context, context.CancelFunc)
	// PipeGrace bounds the time a linked engine that closes itself (Pieces.Close) gives its app
	// to take the last answers before its pipes end: nil is pipeGrace (500 ms) on the system's
	// clock. A test's ends when it says.
	PipeGrace func(context.Context) (context.Context, context.CancelFunc)
	// CloseFloor is the least a suspension keeps, past a deadline already reached, for what it
	// cancelled to end and the files to close in; nil is closeFloor (1 s). A test sets it to 0.
	CloseFloor *time.Duration
	// LogLimit is the size at which the daemon's log is turned over; 0 is logLimit (10 MiB).
	LogLimit int
	// MailAfter starts the mail coordinator's waits (a queued change's delay before its queue is
	// sent, the polls, the clock) in place of time.After: nil is the real clock, a test fires them
	// by hand.
	MailAfter func(kind mail.Pace, d time.Duration) <-chan time.Time
	// OwnerSign makes, on the owner of a command's sink, what a setup part signs with in a
	// pairing; nil gives none.
	OwnerSign func(commands.Owner) setup.SignFunc
	// BeforeOpen runs before anything in the home opens, in every process that opens it; its
	// error stops the start. nil runs nothing.
	BeforeOpen func(home string, secrets platform.Secrets) error
	// PairingOnly is setups moving by pairing alone: no setup file is made or read.
	PairingOnly bool
}

// version is the build's version: the app's when it gave one, else the binary's.
func (o Options) version() string {
	if o.Version != "" {
		return o.Version
	}
	return Version
}

// OnPhone is o for an engine linked in a phone app: it keeps to fewer connections per account
// than the daemon (mail.PhoneBudget), as it shares the server's allowance with the owner's other
// clients and works in the background and on metered networks.
func (o Options) OnPhone() Options {
	o.Connections = mail.PhoneBudget
	o.Store = PhoneStore
	return o
}

// storeOptions is how the engine's store holds its database open: o.Store, else DaemonStore.
func (o Options) storeOptions() store.OpenOptions {
	if o.Store.IsZero() {
		return DaemonStore
	}
	return o.Store
}

// WithRelay is o with the build's push relay, base (an https URL with a host; anything else is
// none), and environment the APNs environment of the device's token (development, else
// production).
func (o Options) WithRelay(base, environment string) Options {
	o.Relay = nil
	if u, err := url.Parse(base); err == nil && u.Scheme == "https" && u.Host != "" {
		o.Relay = u
	}
	o.APNs = relay.Production
	if environment == string(relay.Development) {
		o.APNs = relay.Development
	}
	return o
}

// Stores is what a composition's protections keep open beside the daemon's store: Close when the
// daemon stops, and Suspend and Resume around a suspension (Engine.Suspend), so no file stays
// open while suspended. A nil func has nothing to do.
type Stores struct {
	Close   func()
	Suspend func(context.Context) error
	Resume  func() error
	// Secrets names the secrets the composition keeps for this home (its keys, the sealer's), so
	// a home kept before it had a secret service of its own moves them there; nil names none.
	Secrets func(ctx context.Context) (SecretNames, error)
}

// SecretNames are the keys of secrets a home keeps. Own name what only this home holds (an
// account's, a subscription's, a key of its own); Shared are one name every home keeps (the
// sealer's key), which another home may need too.
type SecretNames struct {
	Own, Shared []string
}

func (s Stores) close() {
	if s.Close != nil {
		s.Close()
	}
}

// Pieces are the daemon's own, which a composition's commands and setup parts work on: its store,
// its accounts and its mail.
type Pieces struct {
	Store    *store.Store
	Accounts *accounts.Service
	Mail     *mail.Coordinator
	// Attention is what needs the owner's attention: a part that changes it other than through
	// the mail sync (a key, a certificate) has the account looked at again (Look). Nil in a
	// composition without an engine.
	Attention *accounts.Attention
	// Behind runs the work a part starts behind a command's answer (a check of a server), ended
	// and waited for at Suspend and Close, before the store closes.
	Behind *model.Behind
	// Fault reports a fault of ours (the fault broadcast); nil in a composition without an engine.
	Fault *fault.Reporter
	// Log is the daemon's log; nil in a composition without an engine.
	Log *slog.Logger
	// Home is the engine's home.
	Home string
	// Version is the build's version, as the engine says it in its handshake.
	Version string
	// Transfers holds the uploads of transfer.upload, for a command that takes one.
	Transfers *transfer.Transfers
	// Close has the engine close: the daemon exits to be started again, a linked engine's app
	// starts it again. nil in a composition without an engine.
	Close func()
}

// Open is the open build's composition on the platform's services: the owner's own server and
// the open providers, pushing through JMAP.
func Open(p platform.Services) Options {
	return Options{Plan: "open", Platform: p, PushMethods: OpenPushMethods, AddressSources: OpenAddressSources}
}

// OpenProviders are the providers in the open code, which every build carries beside the owner's
// own server: Gmail with an app password.
func OpenProviders() []accounts.Provider { return []accounts.Provider{gmail.Provider{}} }

// OpenPushMethods is the open build's push methods on the daemon's pieces: JMAP, on the accounts'
// passwords, at the account's IMAP host.
func OpenPushMethods(p Pieces) []push.Method {
	if p.Accounts == nil {
		return nil
	}
	return []push.Method{&push.JMAPMethod{Secrets: p.Accounts.Secrets, HTTP: jmapClient(p.Accounts),
		Host: p.Accounts.JMAPHost}}
}

// OpenAddressSources is the open build's address sources: the JMAP server's identities, on the
// accounts' passwords, at the account's IMAP host.
func OpenAddressSources(p Pieces) []accounts.AddressSource {
	if p.Accounts == nil {
		return nil
	}
	return []accounts.AddressSource{&accounts.JMAPSource{Secrets: p.Accounts.Secrets, HTTP: jmapClient(p.Accounts),
		Host: p.Accounts.JMAPHost}}
}

// OpenAttention is what needs the owner's attention, from the sources registered on r: the open
// build's (each account's newest mail sync and send in journal) first, then the given sources (the
// offer to switch a password account to OAuth, the composition's). changed is told each account
// whose items changed (nil tells no one).
func OpenAttention(r *accounts.Registry, journal *diagnostics.Journal, changed func(model.AccountID), sources ...accounts.AttentionSource) *accounts.Attention {
	r.RegisterAttention(journal)
	for _, src := range sources {
		r.RegisterAttention(src)
	}
	return accounts.NewAttention(r, changed)
}

// jmapClient is the client JMAP servers are asked with: the composition's, else JMAP's own that
// gives up on a silent server after 30 seconds.
func jmapClient(a *accounts.Service) *http.Client {
	if a.JMAPHTTP != nil {
		return a.JMAPHTTP
	}
	h := jmap.NewHTTPClient()
	h.Timeout = 30 * time.Second
	return h
}

// newAccounts is the composition's accounts service on db and secrets: the owner's own server,
// the composition's providers, then the open providers every build carries (one the composition
// registered under the same id, as a test's stand-in, is kept), signing in in the platform's
// browser.
func newAccounts(o Options, db *store.Store, secrets platform.Secrets, log *slog.Logger) *accounts.Service {
	providers := accounts.NewRegistry(accounts.NewStandard(secrets, db))
	if o.Providers != nil {
		for _, p := range o.Providers(secrets) {
			providers.Register(p)
		}
	}
	for _, p := range OpenProviders() {
		providers.Register(p)
	}
	keepTenants(providers, db, log)
	a := &accounts.Service{
		Store: db, Secrets: secrets, Providers: providers, Browser: o.Platform.Browser, DoH: o.DoH,
		JMAPHost: o.JMAPHost, JMAPHTTP: o.JMAPHTTP, ClientDocument: o.ClientDocument,
	}
	if a.DoH == nil {
		a.DoH = doh.Cloudflare(dohHTTP())
	}
	return a
}

// keepTenants has each provider's token source keep the tenant a renewal's id token names on the
// stored account, when it differs. A tenant not kept is logged (an account removed meanwhile is
// none); nil logs nowhere.
func keepTenants(r *accounts.Registry, db *store.Store, log *slog.Logger) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	keep := func(ctx context.Context, id model.AccountID, tenant string) {
		if err := db.SetAccountTenant(ctx, id, tenant); err != nil && !errors.Is(err, store.ErrNoSuchAccount) {
			log.Warn("tenant not kept", "account", string(id), "error", err.Error())
		}
	}
	for _, id := range r.IDs() {
		p, _ := r.Provider(id)
		if t, ok := p.Tokens().(*accounts.Tokens); ok && t != nil && t.KeepTenant == nil {
			t.KeepTenant = keep
		}
	}
}

// graphBases is where each registered OAuth provider has its Graph, for Graph sync of calendars, contacts and mail.
func graphBases(r *accounts.Registry) map[model.ProviderID]string {
	bases := map[model.ProviderID]string{}
	for _, id := range r.IDs() {
		p, _ := r.Provider(id)
		if op, ok := p.(accounts.OAuthProvider); ok && op.Servers().Graph != "" {
			bases[id] = op.Servers().Graph
		}
	}
	return bases
}

// daemonPlatform is the system the daemon runs on, as the default signature names it.
const daemonPlatform = "macOS"

// Registry is the open build's catalog, its commands working on the accounts service, the mail
// coordinator and the calendars and contacts beside it (dav), mail written in the locale (nil:
// English), a setup brought here and made through setups (nil: the commands, with no setup to
// work on), the diagnostics journal and export on the accounts' store, the push commands (push not
// offered), plus the composition's extra commands.
func Registry(home, plan string, accts *accounts.Service, coordinator *mail.Coordinator, dav *davsync.Service,
	extra func(*commands.Registry), locale platform.Locale, setups *setupcmd.Deps) *commands.Registry {
	var set *settings.Registry
	if accts != nil && accts.Store != nil && coordinator != nil {
		set = OpenSettings(accts, coordinator, dav, nil)
	}
	return registry(home, plan, Version, accts, coordinator, dav, extra, locale, setups, nil, nil, set, nil, nil, nil)
}

// registry is Registry with the phone's push working on pushes (nil: push not offered), whether
// the daemon's own notices are allowed asked of allowed (nil: it shows none), and what needs the
// owner's attention read from attention (nil: from the journal on the accounts' store alone), and
// the engine's journal (nil: none here) writing the work it summed before an export reads it, and
// the engine's work not ended for the export (nil: none).
func registry(home, plan, version string, accts *accounts.Service, coordinator *mail.Coordinator, dav *davsync.Service,
	extra func(*commands.Registry), locale platform.Locale, setups *setupcmd.Deps, pushes *push.Service,
	allowed func() bool, set *settings.Registry, attention *accounts.Attention, noting *diagnostics.Journal,
	running func() []diagnostics.RunningWork) *commands.Registry {
	r := commands.NewRegistry()
	r.Add(commands.About(version, plan, home))
	r.Add(commands.NotificationsStatus(allowed))
	deps := mailcmd.Deps{Mail: coordinator, Locale: locale, Platform: daemonPlatform}
	if accts != nil && accts.Store != nil {
		deps.Notices = accts.Store
	}
	if pushes != nil {
		deps.Push = pushes
	}
	calendars := calendarcmd.Deps{DAV: dav}
	contacts := contactscmd.Deps{DAV: dav}
	if coordinator != nil {
		// A change to a calendar or a contact is sent through the account's queue.
		calendars.Mail, contacts.Mail = coordinator, coordinator
		calendars.Invitations = coordinator
	}
	accountDeps := accountscmd.Deps{Accounts: accts, Mail: coordinator}
	// A part may need the owner's signature to let an account go (accounts.remove).
	if setups != nil {
		accountDeps.OwnerSign = setups.OwnerSign
	}
	// accounts.forget (daemon forget) removes the secrets where the store can remove them all; else
	// it refuses.
	if accts != nil {
		if f, ok := accts.Secrets.(platform.SecretsForgetter); ok {
			accountDeps.Forget = f
		}
	}
	if dav != nil {
		accountDeps.DAV = dav
	}
	if pushes != nil {
		accountDeps.Push = pushes
	}
	// One set of transfers carries every file too large for a message, whichever command it
	// is for.
	setupDeps := setupcmd.Deps{}
	if setups != nil {
		setupDeps = *setups
	}
	if setupDeps.Transfers == nil {
		setupDeps.Transfers = transfer.New()
	}
	deps.Transfers = setupDeps.Transfers
	// The journal the coordinator writes, read on the same store.
	var journal diagnosticscmd.Source
	if accts != nil && accts.Store != nil {
		cfg := diagnostics.Config{Store: accts.Store, Version: version, Running: running}
		if noting != nil {
			cfg.Flush = noting.FlushWork
		}
		if coordinator != nil {
			cfg.LastError = coordinator.LastError
		}
		read := diagnostics.New(cfg)
		journal = read
		if attention == nil {
			// No engine notes in it here: what it holds is read from the store.
			var sources []accounts.AttentionSource
			if coordinator != nil {
				sources = append(sources, coordinator.AutoReplies())
			}
			attention = OpenAttention(accounts.NewRegistry(), read, nil, sources...)
		}
	}
	pushDeps := pushcmd.Deps{Transfers: setupDeps.Transfers}
	if accts != nil && accts.Store != nil {
		pushDeps.Accounts = accts.Store
	}
	if pushes != nil {
		pushDeps.Push = pushes
	}
	for _, s := range slices.Concat(accountscmd.Read(coordinator, attention), accountscmd.Change(accountDeps), accountscmd.SignIn(accountDeps), accountscmd.Settings(accountDeps), accountscmd.Addresses(accountDeps), accountscmd.AutoReplies(accountDeps), accountscmd.Forget(accountDeps),
		mailcmd.Read(deps), mailcmd.Lists(deps), mailcmd.Change(deps), mailcmd.Write(deps), mailcmd.Outbox(deps), mailcmd.Notifications(deps), mailcmd.Pictures(deps), mailcmd.Blocks(deps),
		calendarcmd.Read(calendars), calendarcmd.Change(calendars), calendarcmd.Invitations(calendars), contactscmd.Read(contacts), contactscmd.Change(contacts), contactscmd.App(contacts),
		setupcmd.Commands(setupDeps), transfer.Commands(setupDeps.Transfers), diagnosticscmd.Commands(journal), pushcmd.Commands(pushDeps)) {
		r.Add(s)
	}
	// A connection that went lets go of its uploads under way.
	r.OnConnEnded(setupDeps.Transfers.ConnEnded)
	for _, s := range synccmd.Commands(synccmd.Deps{Mail: coordinator, DAV: dav}) {
		r.Add(s)
	}
	if extra != nil {
		extra(r)
	}
	// Last, so it finds every command it makes a change through.
	r.Add(settings.Configure(set, r.Resolve))
	return r
}

// Daemon runs outwrightd until it is signalled, and answers the process's exit code. Another
// daemon already serving the home is success: the client that started this one reaches that one.
func Daemon(o Options) int {
	if printedVersion(os.Args[1:], os.Stdout) {
		return 0
	}
	home, err := transport.DefaultHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, "outwrightd:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch err := Serve(ctx, o, home); {
	case errors.Is(err, transport.ErrRunning):
		return 0
	case err != nil:
		fmt.Fprintln(os.Stderr, "outwrightd:", err)
		return 1
	}
	return 0
}

// printedVersion is whether the arguments ask only for the build's version (--version), which it
// then printed.
func printedVersion(args []string, out io.Writer) bool {
	if len(args) != 1 || args[0] != "--version" {
		return false
	}
	fmt.Fprintln(out, "outwrightd", Version)
	return true
}

// Serve is the daemon of home, composed as o says, until ctx ends: its store, log and socket in
// home. Another daemon already serving the home is transport.ErrRunning.
func Serve(ctx context.Context, o Options, home string) error {
	e, err := Start(ctx, o, home)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.Listen(ctx)
}

// OpenSettings is the daemon's settings: the open ones, acted on by the accounts service, the mail
// coordinator (told when an account's calendars or contacts change, so their sync stops or starts
// at once) and the calendars and contacts beside it (dav, nil for none), plus the composition's
// own (extra, nil for none). The gate's rules are shown beside them.
func OpenSettings(accts *accounts.Service, coordinator *mail.Coordinator, dav *davsync.Service,
	extra func(*settings.Registry)) *settings.Registry {
	d := settings.Deps{Store: accts.Store, Accounts: accts, Rules: accts.Store, Changed: coordinator.AccountsChanged}
	if dav != nil {
		d.DAV = dav
	}
	r := settings.New(d)
	if extra != nil {
		extra(r)
	}
	return r
}

// setups is Setups with what o sets of the setup commands.
func (o Options) setups(accts *accounts.Service, coordinator *mail.Coordinator, neighbours platform.Neighbours, device string, extra ...setup.Part) *setupcmd.Deps {
	d := Setups(accts, coordinator, neighbours, device, extra...)
	d.OwnerSign, d.PairingOnly = o.OwnerSign, o.PairingOnly
	return d
}

// Setups is the setup commands' work on this daemon: the open parts (accounts with their
// Notifications switches, and subscribed calendars) over the accounts service's store and
// secrets, then the composition's own parts (extra), remembered in that secret store, moved
// through the system's neighbours, naming this device device. The accounts a setup brings here are synced at once; its
// calendars at the next refresh of the subscribed ones.
func Setups(accts *accounts.Service, coordinator *mail.Coordinator, neighbours platform.Neighbours, device string, extra ...setup.Part) *setupcmd.Deps {
	db, secrets := accts.Store, accts.Secrets
	parts := &setup.Registry{}
	parts.Register(setup.NewAccountsPart(setup.AccountsConfig{Store: db, Secrets: secrets, Providers: accts.Providers,
		LastError: coordinator.LastError, Notifications: db,
		// The daemon's own default signature: never moved by a setup, given in place of another's.
		Signatures: setup.NewSignatureRule(func() string {
			read, cancel := context.WithTimeout(context.Background(), readTime)
			defer cancel()
			own, _ := accts.DefaultSignature(read)
			return own
		})}))
	parts.Register(setup.NewSubscriptionsPart(setup.SubscriptionsConfig{Store: db, Secrets: secrets}))
	for _, p := range extra {
		parts.Register(p)
	}
	exchange := &setup.Exchange{Parts: parts, Device: device, Secrets: secrets, SignIn: deviceSignIn(accts)}
	return &setupcmd.Deps{
		Exchange: exchange,
		Pairing:  setup.Pairing{Exchange: exchange, Neighbours: neighbours},
		// A setup brought here may carry keys and certificates: what was opened is opened again.
		Changed: func(ctx context.Context) error {
			coordinator.ProtectionsChanged()
			return coordinator.AccountsChanged(ctx)
		},
	}
}

// deviceSignIn is the setup's sign-in approved on the other device (setup.Exchange.SignIn): an own
// server's OAuth account brought here without its refresh token signs in by the device grant.
func deviceSignIn(accts *accounts.Service) func(context.Context, string, func(setup.Approval) error) error {
	return func(ctx context.Context, address string, approve func(setup.Approval) error) error {
		all, err := accts.Store.Accounts(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(a model.Account) bool { return strings.EqualFold(a.Email, address) })
		if i < 0 {
			// Not brought here: none of this move's to sign in to.
			return setup.ErrNoDeviceSignIn
		}
		if all[i].Auth != model.AuthOAuth {
			return setup.ErrSignInNotNeeded
		}
		if held, ok, err := accounts.ReadSecret(accts.Secrets, accounts.RefreshKey(all[i].ID), all[i]); err == nil && ok && !held.IsZero() {
			return setup.ErrSignInNotNeeded
		}
		// Only an own server's sign-in is approved elsewhere; the rest the owner signs in to here.
		if !accounts.UsesOAuthBearer(all[i]) {
			return setup.ErrNoDeviceSignIn
		}
		_, err = accts.SignInOwnByDevice(ctx, all[i], func(dc oauth.DeviceCode) error {
			return approve(setup.Approval{URI: cmp.Or(dc.VerificationURIComplete, dc.VerificationURI), UserCode: dc.UserCode,
				ExpiresIn: dc.ExpiresIn})
		}, nil)
		if errors.Is(err, accounts.ErrNoDeviceGrant) {
			return setup.ErrNoDeviceSignIn
		}
		return err
	}
}

// mailEvents tells the clients what the mail sync says, as protocol.md's mail and sync
// broadcasts: ids as opaque wire text, counts and states, never content.
type mailEvents struct {
	to transport.Broadcaster
	// added is told when a change brought mail in, nil for nobody.
	added func()
	// mailAdded is told which folder of which account a change brought how much mail into (push,
	// which checks itself on mail that came without one), nil for nobody.
	mailAdded func(account model.AccountID, folder model.FolderID, added int)
	// attention is what needs the owner's attention, looked at again whenever an account's sync
	// state or queue changes; nil for none.
	attention *accounts.Attention

	// ahead is what fetching ahead changed per folder and is not yet told: told joined, at most
	// once a joinAhead, so a fast pass does not flood the clients.
	aheadMu sync.Mutex
	ahead   map[aheadKey]*aheadChange
	// join starts a change's joinAhead and answers its stop; nil is time.AfterFunc. A test sets it
	// to end the join by hand.
	join func(d time.Duration, tell func()) (stop func() bool)
}

// joinAhead is how long fetching ahead's changes in a folder are gathered before they are told.
const joinAhead = time.Second

type aheadKey struct {
	account model.AccountID
	folder  model.FolderID
}

type aheadChange struct {
	changed, threads []model.MessageID
	unread           int
	// stop stops the join that tells this change at its end, when it is told before.
	stop func() bool
}

// MailAhead gathers what fetching ahead changed in the folder, told joined within joinAhead.
func (e *mailEvents) MailAhead(account model.AccountID, folder model.FolderID, changed, threads []model.MessageID, unread int) {
	k := aheadKey{account, folder}
	e.aheadMu.Lock()
	defer e.aheadMu.Unlock()
	if e.ahead == nil {
		e.ahead = map[aheadKey]*aheadChange{}
	}
	pending, waiting := e.ahead[k]
	if !waiting {
		pending = &aheadChange{}
		e.ahead[k] = pending
		join := e.join
		if join == nil {
			join = func(d time.Duration, tell func()) func() bool { return time.AfterFunc(d, tell).Stop }
		}
		pending.stop = join(joinAhead, func() { e.tellAheadOf(k, pending) })
	}
	pending.changed = append(pending.changed, changed...)
	pending.threads = append(pending.threads, threads...)
	pending.unread = unread
}

// tellAhead tells what fetching ahead changed in the folder since it was last told.
func (e *mailEvents) tellAhead(k aheadKey) { e.tellAheadOf(k, nil) }

// tellAheadOf is tellAhead of the change gathered as only (its timer's own), any for nil: a timer
// never tells a change gathered after the one it was set for was told.
func (e *mailEvents) tellAheadOf(k aheadKey, only *aheadChange) {
	e.aheadMu.Lock()
	pending := e.ahead[k]
	if pending == nil || only != nil && pending != only {
		e.aheadMu.Unlock()
		return
	}
	delete(e.ahead, k)
	e.aheadMu.Unlock()
	pending.stop()
	slices.Sort(pending.changed)
	slices.Sort(pending.threads)
	e.Mail(k.account, k.folder, nil, slices.Compact(pending.changed), nil, slices.Compact(pending.threads), pending.unread)
}

type mailPayload struct {
	Account model.AccountID `json:"account"`
	Folder  string          `json:"folder"`
	Added   []string        `json:"added"`
	Changed []string        `json:"changed"`
	Removed []string        `json:"removed"`
	Threads []string        `json:"threads"`
	Unread  int             `json:"unread"`
}

type syncPayload struct {
	Account  model.AccountID `json:"account"`
	State    string          `json:"state"`
	Pending  int             `json:"pending"`
	SyncedAt string          `json:"synced_at,omitempty"`
}

func (e *mailEvents) Mail(account model.AccountID, folder model.FolderID, added, changed, removed, threads []model.MessageID, unread int) {
	// What fetching ahead gathered in the folder goes first: the clients hear the changes in order,
	// and the last unread count is this one.
	e.tellAhead(aheadKey{account, folder})
	if len(added) > 0 && e.added != nil {
		e.added()
	}
	if len(added) > 0 && e.mailAdded != nil {
		e.mailAdded(account, folder, len(added))
	}
	threadIDs := make([]string, 0, len(threads))
	for _, first := range threads {
		threadIDs = append(threadIDs, first.ThreadWire())
	}
	b, err := json.Marshal(mailPayload{Account: account, Folder: folder.Wire(), Added: wire(added),
		Changed: wire(changed), Removed: wire(removed), Threads: threadIDs, Unread: unread})
	if err != nil || e.to == nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: b})
}

type foldersPayload struct {
	Account model.AccountID `json:"account"`
	Added   []string        `json:"added"`
	Changed []string        `json:"changed"`
	Removed []string        `json:"removed"`
}

func (e *mailEvents) Folders(account model.AccountID, added, changed, removed []model.FolderID) {
	b, err := json.Marshal(foldersPayload{Account: account, Added: wireOf(added), Changed: wireOf(changed), Removed: wireOf(removed)})
	if err != nil || e.to == nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: protocol.TypeFolders, Payload: b})
}

// Sync is kept per account, for the clients that subscribe later.
func (e *mailEvents) Sync(account model.AccountID, state string, pending int, syncedAt time.Time) {
	// A send tried, refused or gone from the queue changes what needs attention.
	e.attention.Look(account)
	p := syncPayload{Account: account, State: state, Pending: pending}
	if !syncedAt.IsZero() {
		p.SyncedAt = syncedAt.UTC().Format(time.RFC3339)
	}
	b, err := json.Marshal(p)
	if err != nil || e.to == nil {
		return
	}
	e.to.BroadcastSticky(string(account), protocol.Event{Type: protocol.TypeSync, Payload: b})
}

type activityPayload struct {
	Account model.AccountID    `json:"account"`
	Work    []accountscmd.Work `json:"work"`
}

// workBoard is the engine's board of background work: each account's work is told as the
// activity broadcast, and each piece's end is logged (msg "work") with its figures, ids and counts
// only, so a slowness is read from what was measured.
func workBoard(now func() time.Time, events *mailEvents, log *slog.Logger, journal *diagnostics.Journal) *activity.Board {
	if now == nil {
		now = time.Now
	}
	return activity.New(now, events.Activity, func(e activity.End) {
		fields := []any{"account", string(e.Account), "kind", string(e.Kind)}
		if e.Folder != 0 {
			fields = append(fields, "folder", e.Folder.Wire())
		}
		if e.Area != "" {
			fields = append(fields, "area", string(e.Area))
		}
		fields = append(fields, "count", e.Count, "bytes", e.Bytes, "ms", e.Took.Milliseconds(), "reason", e.Reason)
		if e.Cause != "" {
			fields = append(fields, "cause", e.Cause)
		}
		log.Info("work", fields...)
		// Summed for the diagnostics report, which a slowness is read from.
		journal.NoteWork(e.Account, string(e.Kind), string(e.Area), e.Count, e.Bytes, e.Took, e.Reason)
	})
}

// activityKey is the key an account's last activity is kept under, apart from its sync state.
func activityKey(account model.AccountID) string { return "activity:" + string(account) }

// Activity is the account's work as protocol.md's activity broadcast, kept per account for the
// clients that subscribe later.
func (e *mailEvents) Activity(account model.AccountID, work []activity.Work) {
	b, err := json.Marshal(activityPayload{Account: account, Work: accountscmd.WorkOf(work)})
	if err != nil || e.to == nil {
		return
	}
	e.to.BroadcastSticky(activityKey(account), protocol.Event{Type: protocol.TypeActivity, Payload: b})
}

type attentionPayload struct {
	Account model.AccountID `json:"account"`
}

// Attention tells the clients that what needs the owner's attention about the account changed:
// they read accounts.list's attention again.
func (e *mailEvents) Attention(account model.AccountID) {
	b, err := json.Marshal(attentionPayload{Account: account})
	if err != nil || e.to == nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: protocol.TypeAttention, Payload: b})
}

// Blocked tells the clients that the account's blocked senders changed behind the owner: they
// read mail.blocked again.
func (e *mailEvents) Blocked(account model.AccountID) {
	b, err := json.Marshal(attentionPayload{Account: account})
	if err != nil || e.to == nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: protocol.TypeBlocked, Payload: b})
}

// Fault tells the Outwright apps a fault of ours was found (protocol.md's fault broadcast), and
// answers whether one received it: the command line and the MCP server do not count, and a fault
// no app received is held by the fault service for the next that connects.
func (e *mailEvents) Fault(kind, detail string) bool {
	b, err := json.Marshal(protocol.Fault{Kind: kind, Detail: detail})
	if err != nil || e.to == nil {
		return false
	}
	return e.to.BroadcastToApps(protocol.Event{Type: protocol.TypeFault, Payload: b})
}

// pushPayload is the push broadcast's payload: accounts' push, ids and states only.
type pushPayload struct {
	Accounts []pushState `json:"accounts"`
}

type pushState struct {
	ID    model.AccountID `json:"id"`
	State push.State      `json:"state"`
	Code  string          `json:"code,omitempty"`
}

// Push tells the clients that an account's push changed (on its way, on, off, or failed).
func (e *mailEvents) Push(c push.StateChange) {
	b, err := json.Marshal(pushPayload{Accounts: []pushState{{ID: c.Account, State: c.State, Code: c.Code}}})
	if err != nil || e.to == nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: protocol.TypePush, Payload: b})
}

func (e *mailEvents) Gone(account model.AccountID) {
	e.attention.Forget(account)
	e.aheadMu.Lock()
	for k := range e.ahead {
		if k.account == account {
			delete(e.ahead, k)
		}
	}
	e.aheadMu.Unlock()
	if e.to != nil {
		e.to.DropSticky(string(account))
		e.to.DropSticky(activityKey(account))
	}
}

// wire is message ids as the protocol carries them; never null.
func wire(ids []model.MessageID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.Wire())
	}
	return out
}

// runningWork is the board's work not ended, as the diagnostics export lists it.
func runningWork(board *activity.Board) func() []diagnostics.RunningWork {
	return func() []diagnostics.RunningWork {
		pieces := board.Running()
		work := make([]diagnostics.RunningWork, 0, len(pieces))
		for _, p := range pieces {
			work = append(work, diagnostics.RunningWork{Account: p.Account, Kind: string(p.Kind), Area: string(p.Area),
				Waiting: string(p.Waiting), Folder: int64(p.Folder), Done: p.Done, Total: p.Total,
				PerMinute: p.PerMinute, For: p.For})
		}
		return work
	}
}

// dohHTTP is the client DNS over HTTPS asks with: httpx's, so no proxy named in the environment
// sees what is looked up, its waits bounded.
func dohHTTP() *http.Client {
	return httpx.New(httpx.Config{Dial: 5 * time.Second, Header: 10 * time.Second, Total: 10 * time.Second, Protocol: "doh"})
}
