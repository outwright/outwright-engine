// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/logs"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
)

// composedPart is a composition's own setup part, holding one item.
type composedPart struct{}

func (composedPart) Name() string                           { return "composed" }
func (composedPart) Title() string                          { return "Composed" }
func (composedPart) Version() int                           { return 1 }
func (composedPart) Export(context.Context) ([]byte, error) { return []byte(`{}`), nil }
func (p composedPart) Summary([]byte) ([]setup.Item, error) {
	return p.Items(context.Background()), nil
}
func (composedPart) Differences(context.Context, []byte) []setup.Difference { return nil }
func (composedPart) Import(context.Context, []byte, int, setup.Choices) setup.Report {
	return setup.Report{}
}
func (composedPart) Items(context.Context) []setup.Item {
	return []setup.Item{{Kind: setup.ItemOwnKey, Label: "composed-item"}}
}

// graphProvider is a composition's OAuth provider whose accounts keep calendars on Graph.
type graphProvider struct{ base string }

func (graphProvider) ID() model.ProviderID              { return "graph-test" }
func (graphProvider) Tokens() accounts.TokenSource      { return nil }
func (graphProvider) OAuth() oauth.Client               { return oauth.Client{ClientID: "test-client"} }
func (graphProvider) Scopes(accounts.Resource) []string { return nil }
func (p graphProvider) Servers() accounts.Servers       { return accounts.Servers{Graph: p.base} }

type tenantProvider struct{ tokens *accounts.Tokens }

func (tenantProvider) ID() model.ProviderID           { return "tenant-test" }
func (p tenantProvider) Tokens() accounts.TokenSource { return p.tokens }

// handClock is a clock the pauses' timers move: a timer fires at once, the clock moved to its end.
type handClock struct {
	mu     sync.Mutex
	at     time.Time
	waited []time.Duration
}

func (c *handClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *handClock) after(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.waited = append(c.waited, d)
	c.mu.Unlock()
	f()
	return func() bool { return false }
}

// proxiedChild is set in the test binary run again with a proxy in its environment from its start
// (the system reads it once per process): it makes the requests whose way is checked.
const proxiedChild = "OUTWRIGHT_TEST_PROXIED_CHILD"

// What the composition builds from the options it is given: the providers and push methods of the
// open build and a closed one's, the commands, settings and setup parts a composition adds, the
// hooks that keep a tenant, the zone, the ways to the relay, and a read that is cancelled.
func TestTheCompositionBuildsWhatItIsGiven(t *testing.T) {
	if os.Getenv(proxiedChild) != "" {
		base, _ := url.Parse("https://relay.invalid/v1")
		c := &relay.Client{Base: base, HTTP: relayHTTP(nil)}
		_, _ = c.Subscribe(context.Background(), relay.Device{})
		if resp, err := dohHTTP().Get("https://doh.invalid/dns-query"); err == nil {
			_ = resp.Body.Close()
		}
		return
	}
	ctx := context.Background()

	if !t.Run("the open build carries the own server and Gmail, pushes through JMAP, and finds an outlook.com address as any own server", func(t *testing.T) {
		accts := newAccounts(Open(fake.Services()), nil, &fake.Secrets{}, nil)
		if ids := accts.Providers.IDs(); !slices.Equal(ids, []model.ProviderID{model.Standard, gmail.ID}) {
			t.Errorf("providers %v", ids)
		}
		if bases := graphBases(accts.Providers); len(bases) != 0 {
			t.Errorf("Graph bases %v", bases)
		}
		if accts.Browser == nil {
			t.Error("the platform's browser is not given to the accounts")
		}
		o := Open(fake.Services())
		var kinds []string
		for _, m := range o.PushMethods(Pieces{Accounts: newAccounts(o, nil, &fake.Secrets{}, nil)}) {
			kinds = append(kinds, m.Kind())
		}
		if !slices.Equal(kinds, []string{push.KindJMAP}) {
			t.Errorf("push methods %v", kinds)
		}
		resolver := &fakes.DoH{}
		accts.DoH = resolver
		if got := accts.ProviderFor(ctx, "jk@outlook.com"); got != model.Standard {
			t.Errorf("provider %q", got)
		}
		d, err := accounts.Discover(ctx, accts.DoH, "jk@outlook.com")
		if err != nil || d.IMAP.Host != "imap.outlook.com" || d.SMTP.Host != "smtp.outlook.com" || !d.Guessed {
			t.Errorf("discovered %+v, %v", d, err)
		}
		for _, name := range resolver.Asked() {
			if !strings.HasPrefix(name, "_") && name != "outlook.com" {
				t.Errorf("looked up %q", name)
			}
		}
	}) {
		return
	}

	if !t.Run("a composition's providers join the own server on the daemon's secrets, and Graph sync is told where each has its Graph", func(t *testing.T) {
		secrets := &fake.Secrets{}
		var given platform.Secrets
		o := Options{Plan: "full", Platform: fake.Services(), Providers: func(s platform.Secrets) []accounts.Provider {
			given = s
			return []accounts.Provider{graphProvider{base: "https://graph.example.org/v1.0/"}}
		}}
		accts := newAccounts(o, nil, secrets, nil)
		if ids := accts.Providers.IDs(); !slices.Equal(ids, []model.ProviderID{model.Standard, "graph-test", gmail.ID}) {
			t.Errorf("providers %v", ids)
		}
		if given != secrets {
			t.Error("the providers are not made on the daemon's secret store")
		}
		if bases := graphBases(accts.Providers); !maps.Equal(bases, map[model.ProviderID]string{"graph-test": "https://graph.example.org/v1.0/"}) {
			t.Errorf("Graph bases %v", bases)
		}
	}) {
		return
	}

	if !t.Run("the daemon serves a composition's commands, settings and setup parts, made on its own pieces", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "ow")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		home := dir + "/home"
		services := fake.Services()
		services.Alert = &fake.Alert{Allow: true}
		var given, settled, reserving, hooking Pieces
		o := Options{Plan: "full", Platform: services,
			Extra: func(r *commands.Registry, p Pieces) {
				given = p
				r.Add(commands.Spec{Command: protocol.Command{Name: "composed.hello", Title: "Hello", Group: "Test",
					Class: protocol.ClassRead, Read: true},
					Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
						return commands.Result{Answer: "hello"}, nil
					}})
			},
			SetupParts: func(Pieces) []setup.Part { return []setup.Part{composedPart{}} },
			Settings:   func(_ *settings.Registry, p Pieces) { settled = p },
			ReservedFolders: func(p Pieces) []string {
				reserving = p
				return []string{"Outwright Vault"}
			},
			AfterRefresh: func(p Pieces) []func(context.Context, model.AccountID) {
				hooking = p
				return nil
			},
		}
		sctx, cancel := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- Serve(sctx, o, home) }()
		t.Cleanup(func() {
			cancel()
			wait.Recv(t, "the daemon to stop", stopped)
		})
		var c *client.Client
		wait.Until(t, "the daemon to answer", func() bool {
			var err error
			if c, err = client.Dial(ctx, home, client.NoStart()); err != nil {
				return false
			}
			t.Cleanup(func() { _ = c.Close() })
			return true
		})
		// Pieces holds a func, so it is compared field by field.
		same := func(p Pieces) bool {
			return p.Store == given.Store && p.Accounts == given.Accounts && p.Mail == given.Mail && p.Attention == given.Attention &&
				p.Behind == given.Behind && p.Fault == given.Fault && p.Log == given.Log && p.Home == given.Home
		}
		if given.Store == nil || given.Accounts == nil || given.Mail == nil || !same(settled) || !same(reserving) || !same(hooking) {
			t.Errorf("the composition's hooks were not all made on the one set of pieces: %+v", given)
		}
		end, err := c.Run(sctx, protocol.CommandRequest{Command: "composed.hello"}, nil)
		if err != nil || end.Type != protocol.TypeResult || end.Answer != "hello" {
			t.Fatalf("composed.hello: %+v, %v", end, err)
		}
		end, err = c.Run(sctx, protocol.CommandRequest{Command: "setup.export",
			Params: map[string]string{"passphrase": "my sister bakes bread every sunday in Lund"}}, nil)
		if err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("setup.export: %+v, %v", end, err)
		}
		var made struct {
			Items []setup.Item `json:"items"`
		}
		if err := json.Unmarshal(end.Payload, &made); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(made.Items, func(i setup.Item) bool { return i.Label == "composed-item" }) {
			t.Errorf("the setup carries %+v", made.Items)
		}
	}) {
		return
	}

	if !t.Run("the tenant a renewal names is kept on the stored account alone; one the store could not keep is logged, one removed meanwhile is no failure", func(t *testing.T) {
		db, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
		if err != nil {
			t.Fatal(err)
		}
		e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
		a := model.NewAccount(model.NewAccountID(), "a@example.org", e, e)
		if err := db.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		tokens := &accounts.Tokens{}
		failures := logs.New()
		keepTenants(accounts.NewRegistry(tenantProvider{tokens: tokens}), db, failures.Logger())
		if tokens.KeepTenant == nil {
			t.Fatal("no hook set")
		}
		renamed := a
		renamed.Label = "Work"
		if err := db.SaveAccount(ctx, renamed); err != nil {
			t.Fatal(err)
		}
		tokens.KeepTenant(ctx, a.ID, "t-1")
		if got, err := db.Account(ctx, a.ID); err != nil || got.Tenant != "t-1" || got.Label != "Work" {
			t.Errorf("account = %+v, %v", got, err)
		}
		if err := db.RemoveAccount(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		tokens.KeepTenant(ctx, a.ID, "t-2")
		if _, err := db.Account(ctx, a.ID); err == nil {
			t.Error("the removed account came back")
		}
		if n := failures.Count(); n != 0 {
			t.Errorf("%d failures logged for an account removed meanwhile", n)
		}
		_ = db.Close()
		tokens.KeepTenant(ctx, model.NewAccountID(), "t-1")
		if n := failures.Count(); n != 1 {
			t.Errorf("%d failures logged for a tenant not kept", n)
		}
	}) {
		return
	}

	if !t.Run("a held body's files without a name are named by what the sender gave, by section; the zone is read as the system has it now", func(t *testing.T) {
		raw := strings.Join([]string{
			"From: bo@example.org", "To: jk@example.org", "Subject: Programme", "MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="b1"`, "",
			"--b1", "Content-Type: text/plain; charset=utf-8", "", "See the file.",
			"--b1", "Content-Type: application/pdf", "Content-Disposition: attachment; filename*=utf-8''%C3%85rsprogram.pdf", "",
			"%PDF-1.4",
			"--b1", "Content-Type: application/octet-stream", "", "bytes",
			"--b1--", "",
		}, "\r\n")
		if got := namesFromBody([]byte(raw)); len(got) != 1 || got["2"] != "Årsprogram.pdf" {
			t.Errorf("names %v", got)
		}
		if got := namesFromBody([]byte{0xff}); len(got) != 0 {
			t.Errorf("names of no message %v", got)
		}
		t.Setenv("TZ", "America/New_York")
		if z := systemZone(); z.String() != "America/New_York" {
			t.Errorf("zone %s", z)
		}
		t.Setenv("TZ", "Asia/Tokyo")
		if z := systemZone(); z.String() != "Asia/Tokyo" {
			t.Errorf("zone %s", z)
		}
		t.Setenv("TZ", "Not/AZone")
		if systemZone() == nil {
			t.Error("no zone")
		}
	}) {
		return
	}

	if !t.Run("outwrightd --version prints the build's version and starts nothing; any other arguments start the daemon", func(t *testing.T) {
		was := Version
		Version = "9.8.7"
		defer func() { Version = was }()
		var out bytes.Buffer
		if !printedVersion([]string{"--version"}, &out) || strings.TrimSpace(out.String()) != "outwrightd 9.8.7" {
			t.Errorf("printed %q", out.String())
		}
		if printedVersion(nil, &out) || printedVersion([]string{"--login-item", "status"}, &out) {
			t.Error("the daemon would not start")
		}
	}) {
		return
	}

	if !t.Run("every command the command line offers says what it does and what to write", func(t *testing.T) {
		cat := Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
		for _, fault := range cli.Unexplained(cat) {
			t.Error(fault)
		}
	}) {
		return
	}

	if !t.Run("a proxy in the environment never sees the relay's requests nor DNS over HTTPS's, and the relay's 429 is waited out", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		var reached atomic.Int32
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				reached.Add(1)
				_ = c.Close()
			}
		}()
		proxy := "http://" + l.Addr().String()
		child := exec.Command(os.Args[0], "-test.run=^TestTheCompositionBuildsWhatItIsGiven$")
		child.Env = append(os.Environ(), proxiedChild+"=1", "HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy, "NO_PROXY=")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if n := reached.Load(); n != 0 {
			t.Errorf("the proxy had %d connections", n)
		}
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`{"body":"YzE="}`))
		}))
		t.Cleanup(srv.Close)
		clock := &handClock{at: time.Now()}
		waits := &retry.Waits{Now: clock.now, After: clock.after}
		base, _ := url.Parse(srv.URL + "/v1")
		got, err := (&relay.Client{Base: base, HTTP: relayHTTP(waits)}).PendingBody(ctx, relay.Subscription{ID: "s1"}, relay.Device{})
		if err != nil || string(got) != "c1" {
			t.Fatalf("pending body %q, %v", got, err)
		}
		clock.mu.Lock()
		defer clock.mu.Unlock()
		if len(clock.waited) == 0 || clock.waited[0] != 7*time.Second {
			t.Errorf("waited %v", clock.waited)
		}
	}) {
		return
	}

	t.Run("a read the client cancels stops inside the store", cancelStopsARead)
}
