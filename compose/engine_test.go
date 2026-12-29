// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/accounts/accountstest"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// heldByThisProcess is whether this process has the file at path open, by device and inode.
func heldByThisProcess(t *testing.T, path string) bool {
	t.Helper()
	var want syscall.Stat_t
	if err := syscall.Stat(path, &want); err != nil {
		return false
	}
	for fd := range 4096 {
		var got syscall.Stat_t
		if syscall.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			return true
		}
	}
	return false
}

// sending is a send-class command for an account, which the gate asks the owner about by
// default; it does nothing more.
var sending = commands.Spec{
	Command: protocol.Command{Name: "test.send", Title: "Send", Group: "Test", Class: protocol.ClassSend,
		Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
	Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
		return commands.Result{Answer: "Sent."}, nil
	},
}

// gated is a command of the test's that runs until released: one that obeys its cancel ends at it
// (told on ended), one that does not outlives it.
type gated struct {
	name    string
	read    bool
	obeys   bool
	started chan struct{}
	ended   chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGated(name string, read, obeys bool) *gated {
	return &gated{name: name, read: read, obeys: obeys, started: make(chan struct{}, 8), ended: make(chan struct{}, 8),
		release: make(chan struct{})}
}

// Release lets the command go; safe to call again.
func (g *gated) Release() { g.once.Do(func() { close(g.release) }) }

func (g *gated) spec() commands.Spec {
	class := protocol.ClassChange
	if g.read {
		class = protocol.ClassRead
	}
	return commands.Spec{
		Command: protocol.Command{Name: g.name, Title: "Gated", Group: "Test", Class: class, Read: g.read},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			g.started <- struct{}{}
			if !g.obeys {
				<-g.release
				return commands.Result{Answer: "done"}, nil
			}
			select {
			case <-ctx.Done():
				g.ended <- struct{}{}
				return commands.Result{}, ctx.Err()
			case <-g.release:
				return commands.Result{Answer: "done"}, nil
			}
		},
	}
}

// start runs the command on the client, the answer unread.
func (g *gated) start(t *testing.T, c *client.Client) {
	t.Helper()
	go func() { _, _ = c.Run(context.Background(), protocol.CommandRequest{Command: g.name}, nil) }()
	wait.Recv(t, g.name+" to start", g.started)
}

// blockingAlert is the system's alert that, once told, stays up until its context ends: an owner
// who never answers.
type blockingAlert struct {
	platform.Alerter
	block atomic.Bool
}

func (a *blockingAlert) Confirm(ctx context.Context, title, text string, report []string) (bool, error) {
	if a.block.Load() {
		<-ctx.Done()
		return false, nil
	}
	return a.Alerter.Confirm(ctx, title, text, report)
}

// closedStores are a composition's closed stores whose suspend and resume the test steers.
type closedStores struct {
	failResume atomic.Bool
	holdClose  atomic.Bool
	closing    chan struct{}
}

func (c *closedStores) shape(o *compose.Options) {
	o.Protections = func(string, platform.Secrets) ([]mail.Protection, compose.Stores, error) {
		return nil, compose.Stores{Close: func() {},
			Suspend: func(ctx context.Context) error {
				if c.holdClose.Load() {
					select {
					case c.closing <- struct{}{}:
					default:
					}
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			},
			Resume: func() error {
				if c.failResume.Load() {
					return errors.New("the closed store won't open")
				}
				return nil
			}}, nil
	}
}

// closedSource is a composition's source of attention items, as the full build registers its keys'
// and certificates'.
type closedSource struct{}

func (closedSource) Attention(context.Context, model.AccountID) ([]model.AttentionItem, error) {
	return []model.AttentionItem{{ID: "test.item"}}, nil
}

// behindWork is work behind an answer that runs until its ctx ends.
type behindWork struct {
	armed   atomic.Bool
	started chan struct{}
	ended   atomic.Int32
}

func newBehindWork() *behindWork { return &behindWork{started: make(chan struct{}, 4)} }

func (w *behindWork) run(ctx context.Context) error {
	select {
	case w.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	w.ended.Add(1)
	return ctx.Err()
}

func (w *behindWork) Attention(ctx context.Context, _ model.AccountID) ([]model.AttentionItem, error) {
	if !w.armed.Load() {
		return nil, nil
	}
	return nil, w.run(ctx)
}

type rig struct {
	home    string
	engine  *compose.Engine
	client  *client.Client
	imap    *imapserver.Server
	smtp    *smtpserver.Server
	alert   platform.Alerter
	account model.Account
}

// startRig starts an engine on the fake servers, one account kept, shape changing the composition's
// options, opened with open (compose.Start or compose.OpenOnce), served on its socket.
func startRig(t *testing.T, alert platform.Alerter, shape func(*compose.Options),
	open func(context.Context, compose.Options, string) (*compose.Engine, error), extra ...commands.Spec) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &rig{home: dir + "/home", imap: imapserver.Start(t, imapserver.Options{}), alert: alert}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	r.smtp = smtp
	if err := os.MkdirAll(r.home, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(r.home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), "jk@example.org",
		model.Endpoint{Host: r.imap.Host(), Port: r.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	a.User = imapserver.User
	r.account = a
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	secrets := &fake.Secrets{}
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	services := fake.Services()
	services.Alert, services.Secrets = alert, secrets
	ctx, cancel := context.WithCancel(context.Background())
	o := compose.Options{Plan: "open", Platform: services}
	if len(extra) > 0 {
		o.Extra = func(reg *commands.Registry, _ compose.Pieces) {
			for _, s := range extra {
				reg.Add(s)
			}
		}
	}
	if shape != nil {
		shape(&o)
	}
	r.engine, err = open(ctx, o, r.home)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { _ = r.engine.Listen(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		wait.Recv(t, "the engine to stop listening", stopped)
		r.engine.Close()
	})
	wait.Until(t, "the engine to answer", func() bool {
		c, err := client.Dial(context.Background(), r.home, client.NoStart())
		if err != nil {
			return false
		}
		r.client = c
		t.Cleanup(func() { _ = c.Close() })
		return true
	})
	return r
}

func (r *rig) suspend(t *testing.T) {
	t.Helper()
	if err := r.engine.Suspend(wait.Context(t)); err != nil {
		_, ended := suspendRecords(t, r.home)
		t.Fatalf("%v: %v", err, ended)
	}
}

func (r *rig) resume(t *testing.T) {
	t.Helper()
	if err := r.engine.Resume(wait.Context(t)); err != nil {
		t.Fatal(err)
	}
}

// run runs a command on the engine's socket and answers its end.
func (r *rig) run(t *testing.T, name string, params map[string]string) protocol.Event {
	t.Helper()
	ev, err := r.client.Run(wait.Context(t), protocol.CommandRequest{Command: name, Params: params}, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return ev
}

// refresh brings the account in step now, as a pull to refresh does.
func (r *rig) refresh(t *testing.T) {
	t.Helper()
	if ev := r.run(t, "sync.refresh", nil); ev.Type == protocol.TypeError {
		t.Fatalf("sync.refresh: %+v", ev)
	}
}

// filesHeld is the engine's files this process still holds: the store and the home's lock.
func (r *rig) filesHeld(t *testing.T) []string {
	t.Helper()
	var held []string
	for _, name := range []string{"outwright.db", "outwright.db-wal", "outwright.db-shm", "daemon.lock"} {
		if heldByThisProcess(t, filepath.Join(r.home, name)) {
			held = append(held, name)
		}
	}
	return held
}

// noFilesHeld fails unless the engine holds no file and its home's lock is free.
func (r *rig) noFilesHeld(t *testing.T) {
	t.Helper()
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("suspended, still held: %v", held)
	}
	lock, err := transport.LockHome(r.home)
	if err != nil {
		t.Fatalf("suspended, the home's lock is still taken: %v", err)
	}
	lock.Release()
}

// logRecords is every record of the home's log (its turned-over files too, oldest first), as the
// JSON objects it writes.
func logRecords(t *testing.T, home string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, name := range []string{".3", ".2", ".1", ""} {
		f, err := os.Open(filepath.Join(home, "daemon.log"+name))
		if err != nil {
			continue
		}
		lines := bufio.NewScanner(f)
		lines.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for lines.Scan() {
			var rec map[string]any
			if err := json.Unmarshal(lines.Bytes(), &rec); err != nil {
				t.Fatalf("a log line that is no JSON: %v", err)
			}
			records = append(records, rec)
		}
		_ = f.Close()
	}
	return records
}

// suspendRecords are the log's records of the last suspension: the one as it began and the one it
// ended with (nil when missing).
func suspendRecords(t *testing.T, home string) (began, ended map[string]any) {
	t.Helper()
	for _, r := range logRecords(t, home) {
		if r["msg"] != "suspend" {
			continue
		}
		if r["stage"] == "begin" {
			began, ended = r, nil
		} else if _, ok := r["ms"]; ok {
			ended = r
		}
	}
	return began, ended
}

// suspensionsBegun is how many suspensions the log says began.
func suspensionsBegun(t *testing.T, home string) int {
	t.Helper()
	n := 0
	for _, r := range logRecords(t, home) {
		if r["msg"] == "suspend" && r["stage"] == "begin" {
			n++
		}
	}
	return n
}

// attentionOf is the account's attention items as accounts.list gives them.
func (r *rig) attentionOf(t *testing.T) []accountscmd.AttentionItem {
	t.Helper()
	end := r.run(t, "accounts.list", nil)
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

func attentionIDs(items []accountscmd.AttentionItem) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.ID)
	}
	return out
}

// syncRuns is how many sync runs the store's work sums hold for the account.
func syncRuns(t *testing.T, home string, account model.AccountID) int {
	t.Helper()
	st, err := store.Open(filepath.Join(home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	sums, err := diagnostics.New(diagnostics.Config{Store: st}).Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	for _, s := range sums {
		if s.Account == account && strings.HasPrefix(s.Kind, "sync") {
			runs += s.Runs
		}
	}
	return runs
}

// The engine of one home, served on its socket, through what an app and a daemon do to it: it
// starts, takes mail in, tells the clients, suspends and resumes as iOS does it, keeps its upkeep,
// attention and sign-ins through that, and logs what it does.
func TestAnEnginesSession(t *testing.T) {
	zero := time.Duration(0)
	actions := newActionWaits()
	owner := &idleClock{}
	var pieces compose.Pieces
	shows := &fake.Announcer{}
	alert := &blockingAlert{Alerter: &fake.Alert{Allow: true}}
	stores := &closedStores{closing: make(chan struct{}, 1)}
	stubborn := newGated("test.stubborn", true, false)
	stubborn2 := newGated("test.stubborn_late", true, false)
	look, software, key := newBehindWork(), newBehindWork(), newBehindWork()
	oauth := oauthserver.Start(t, oauthserver.Config{Address: "bo@example.net"})
	opened := make(chan string, 1)
	var held *accounts.Service
	r := startRig(t, alert, func(o *compose.Options) {
		o.CloseFloor = &zero
		o.MailAfter = actions.after
		o.Store = store.OpenOptions{Conns: 3, OwnerClock: owner}
		o.Platform.Announce = shows
		o.Platform.Browser = &fake.Browser{OnOpen: func(url string) { opened <- url }}
		o.Attention = func(p compose.Pieces) []accounts.AttentionSource {
			held = p.Accounts
			return []accounts.AttentionSource{closedSource{}, look}
		}
		o.Providers = func(secrets platform.Secrets) []accounts.Provider {
			return []accounts.Provider{accountstest.New(secrets, accountstest.Options{
				ID: "browser-test", Authorize: oauth.Authorize, Token: oauth.Token, ClientID: oauth.ClientID(),
				IMAP:   model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"},
				SMTP:   model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"},
				Domain: "example.net"})}
		}
		stores.shape(o)
		prior := o.Extra
		o.Extra = func(reg *commands.Registry, p compose.Pieces) {
			pieces = p
			prior(reg, p)
		}
	}, compose.Start, sending, stubborn.spec(), stubborn2.spec())
	t.Cleanup(func() {
		stubborn.Release()
		stubborn2.Release()
		r.imap.ReleaseSearches()
	})
	ctx := context.Background()

	if !t.Run("a suspension's time is split from its deadline, and a reached one keeps the floor the engine is given", func(t *testing.T) {
		begun := time.Now()
		ample, cancel := context.WithDeadline(ctx, begun.Add(25*time.Second))
		defer cancel()
		work, final := r.engine.SuspendTimes(ample, begun)
		if !final.Equal(begun.Add(25*time.Second)) || !work.Before(final) {
			t.Errorf("an ample deadline: work %v, final %v", work.Sub(begun), final.Sub(begun))
		}
		reached, cancelReached := context.WithDeadline(ctx, begun.Add(-time.Second))
		defer cancelReached()
		if _, final := r.engine.SuspendTimes(reached, begun); !final.Equal(begun) {
			t.Errorf("a deadline reached ends the close %v after the suspension began, want at once with a floor of 0", final.Sub(begun))
		}
		work, final = r.engine.SuspendTimes(ctx, begun)
		if !final.After(work) || !work.After(begun) {
			t.Errorf("no deadline: work %v, final %v", work.Sub(begun), final.Sub(begun))
		}
	}) {
		return
	}

	if !t.Run("it starts: the version and the diagnostics answer, the first sync is in the report", func(t *testing.T) {
		if ev := r.run(t, "about", nil); ev.Type != protocol.TypeResult {
			t.Fatalf("about: %+v", ev)
		}
		var text string
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("the last report:\n%s", text)
			}
		})
		wait.Until(t, "the work in the report", func() bool {
			end := r.run(t, "diagnostics.export", nil)
			var answer struct {
				Archive []byte `json:"archive"`
			}
			if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &answer) != nil {
				t.Fatalf("export: %+v", end)
			}
			text = string(answer.Archive)
			work, journal := strings.Index(text, "Work:"), strings.Index(text, "Journal:")
			return work >= 0 && journal > work && strings.Contains(text[work:journal], " account 1 sync")
		})
	}) {
		return
	}

	if !t.Run("mail that arrives is synced, and announced once with notifications on", func(t *testing.T) {
		r.imap.Deliver(hello, "INBOX")
		wait.Until(t, "the Inbox synced", func() bool {
			r.refresh(t)
			end := r.run(t, "mail.search", map[string]string{"query": "folder:inbox"})
			var page struct {
				Messages []json.RawMessage `json:"messages"`
			}
			return json.Unmarshal(end.Payload, &page) == nil && len(page.Messages) > 0
		})
		if _, err := r.client.Settings(ctx, protocol.SettingsRequest{Operation: protocol.SettingsSet,
			Key: "notifications." + string(r.account.ID), Value: json.RawMessage("true")}); err != nil {
			t.Fatal(err)
		}
		mailAt := func(from, subject string) []byte {
			return []byte("From: " + from + "\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nMessage-ID: <" + subject + "@example.org>\r\n" +
				"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n\r\nHello\r\n")
		}
		r.imap.Deliver(mailAt("Bo Ek <bo@example.org>", "Lunch"), "INBOX")
		r.refresh(t)
		wait.Until(t, "the new mail shown", func() bool { return len(shows.Shown()) > 0 })
		if shown := shows.Shown(); len(shown) != 1 || len(shown[0]) != 1 || shown[0][0].Title != "Bo Ek" || shown[0][0].Body != "Lunch" {
			t.Fatalf("shown %+v", shown)
		}
		r.imap.Deliver(mailAt("Cy Ek <cy@example.org>", "Dinner"), "INBOX")
		r.refresh(t)
		wait.Until(t, "the next new mail shown", func() bool { return len(shows.Shown()) > 1 })
		if again := shows.Shown(); len(again) != 2 || len(again[1]) != 1 || again[1][0].Body != "Dinner" {
			t.Fatalf("announced again: %+v", again)
		}
	}) {
		return
	}

	if !t.Run("what needs attention is listed and pushed: a send refused for good, one to be tried again", func(t *testing.T) {
		if got := attentionIDs(r.attentionOf(t)); !slices.Contains(got, "test.item") {
			t.Fatalf("attention %v, want the composition's item", got)
		}
		listener, err := client.Dial(ctx, r.home, client.NoStart(), client.WithBroadcasts())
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
		// The account's servers found to offer their sign-in page, or no longer, is told, so an
		// open settings page shows its switch or hides it: no attention item changes with it.
		held.OAuthOfferChanged(r.account.ID)
		offerTold := false
		for range 100 {
			if offerTold = wait.Recv(t, "the servers' offer told as an attention broadcast", told) == string(r.account.ID); offerTold {
				break
			}
		}
		if !offerTold {
			t.Fatal("the servers' offer was not told for the account")
		}
		send := func() {
			if end := r.run(t, "mail.write", map[string]string{"to": "bo@example.org", "subject": "Hi", "send": "yes"}); end.Type == protocol.TypeError {
				t.Fatalf("the send was refused: %s %s", end.Code, end.Msg)
			}
			actions.fire(t)
		}
		failed := func(items []accountscmd.AttentionItem) int {
			return slices.IndexFunc(items, func(i accountscmd.AttentionItem) bool { return i.ID == "send.failed" })
		}
		r.smtp.RefuseRecipientOnce("bo@example.org", 550)
		send()
		var items []accountscmd.AttentionItem
		i := -1
		for range 100 {
			if wait.Recv(t, "the refused send told as an attention broadcast", told) != string(r.account.ID) {
				continue
			}
			if items = r.attentionOf(t); failed(items) >= 0 {
				i = failed(items)
				break
			}
		}
		if i < 0 || items[i].Code == "" || items[i].Class != string(model.FailureRefused) {
			t.Fatalf("attention %+v, want the send refused for good", items)
		}
		// Refused for now, for as long as the test looks: waiting in the queue to be tried again.
		r.smtp.RefuseRecipient("bo@example.org", 450)
		t.Cleanup(r.smtp.AcceptAllRecipients)
		send()
		wait.Until(t, "the send waiting to be tried again among what needs attention", func() bool {
			items = r.attentionOf(t)
			for _, it := range items {
				if it.ID == "send.failed" && it.Class == string(model.FailurePassing) {
					return it.Code != ""
				}
			}
			return false
		})
	}) {
		return
	}

	if !t.Run("a suspended engine holds no file, a command waits for the resume, a refresh runs on the suspended one", func(t *testing.T) {
		if len(r.filesHeld(t)) == 0 {
			t.Fatal("the running engine holds no file: the test can't see what it looks for")
		}
		r.suspend(t)
		r.noFilesHeld(t)
		answered := make(chan protocol.Event, 1)
		go func() {
			ev, _ := r.client.Run(ctx, protocol.CommandRequest{Command: "mail.folders"}, nil)
			answered <- ev
		}()
		wait.Until(t, "the command to wait for the resume", func() bool { return r.engine.WaitingRelease() == 1 })
		select {
		case ev := <-answered:
			t.Fatalf("answered while suspended: %+v", ev)
		default:
		}
		// A background refresh on the suspended engine writes the work it summed before its files close.
		before := syncRuns(t, r.home, r.account.ID)
		r.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Later\r\nMessage-ID: <later@example.org>\r\n"+
			"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n"), "INBOX")
		got, err := r.engine.RefreshOnce(ctx, wait.Deadline())
		if err != nil {
			t.Fatal(err)
		}
		var total int
		for _, a := range got.Accounts {
			total += a.NewMail
		}
		if total != 1 {
			t.Fatalf("refresh %+v", got)
		}
		r.noFilesHeld(t)
		if after := syncRuns(t, r.home, r.account.ID); after <= before {
			t.Fatalf("sync runs %d after the refresh, %d before", after, before)
		}
		r.resume(t)
		if ev := wait.Recv(t, "the answer after resume", answered); ev.Type != protocol.TypeResult {
			t.Fatalf("after resume: %+v", ev)
		}
		// A refresh of a running engine is refused.
		if _, err := r.engine.RefreshOnce(ctx, wait.Deadline()); !errors.Is(err, mail.ErrRunning) {
			t.Fatalf("a refresh of a running engine: %v, want mail.ErrRunning", err)
		}
	}) {
		return
	}

	if !t.Run("a suspension ends by its deadline: what ignores its cancel is busy, what obeys it ends, a read and a job alike", func(t *testing.T) {
		stubborn.start(t, r.client)
		reached, cancel := context.WithDeadline(ctx, time.Now())
		defer cancel()
		var err error
		wait.Returns(t, "the suspension, past its deadline", func() { err = r.engine.Suspend(reached) })
		if !errors.Is(err, compose.ErrStillBusy) {
			t.Fatalf("suspend: %v, want ErrStillBusy", err)
		}
		// Busy: a connection still in use closes its files when that use ends, which the cancel
		// brings about.
		wait.Until(t, "the files let go once the cancelled work ends", func() bool { return len(r.filesHeld(t)) == 0 })
		r.noFilesHeld(t)
		stubborn.Release()
		r.resume(t)
		// With the floor the engine is given by default, work that ends at its cancel still gets a
		// moment to, though no grace is left: the suspension says nothing is busy.
		reads, jobs := newGated("test.stall_read", true, true), newGated("test.stall_job", false, true)
		slow := startRig(t, &fake.Alert{Allow: true}, nil, compose.Start, reads.spec(), jobs.spec())
		for _, g := range []*gated{reads, jobs} {
			g.start(t, slow.client)
			past, cancel := context.WithDeadline(ctx, time.Now())
			err := slow.engine.Suspend(past)
			cancel()
			if err != nil {
				t.Fatalf("%s: suspend with no grace: %v", g.name, err)
			}
			wait.Recv(t, g.name+" to end at its cancel", g.ended)
			slow.noFilesHeld(t)
			slow.resume(t)
		}
	}) {
		return
	}

	if !t.Run("the work behind answers ends at the suspension, a sign-in waiting on the browser and a job waiting on the owner stay", func(t *testing.T) {
		look.armed.Store(true)
		pieces.Attention.Look(r.account.ID)
		pieces.Accounts.Software(ctx, r.account, func(ctx context.Context) (map[string]string, error) {
			return nil, software.run(ctx)
		})
		pieces.Behind.Go(ctx, func(ctx context.Context) { _ = key.run(ctx) })
		for _, w := range []*behindWork{look, software, key} {
			wait.Recv(t, "the work behind an answer to start", w.started)
		}
		answered := make(chan protocol.Event, 1)
		go func() {
			ev, _ := r.client.Run(ctx, protocol.CommandRequest{Command: "accounts.signin",
				Params: map[string]string{"email": "bo@example.net"}}, nil)
			answered <- ev
		}()
		page := wait.Recv(t, "the browser to open", opened)
		waitingOn := func(command string) (protocol.JobSnapshot, bool) {
			jobs, err := r.client.Jobs(ctx)
			if err != nil {
				return protocol.JobSnapshot{}, false
			}
			for _, j := range jobs {
				if j.Command == command && j.State == protocol.JobWaiting {
					return j, true
				}
			}
			return protocol.JobSnapshot{}, false
		}
		waiting := func() bool { _, ok := waitingOn("accounts.signin"); return ok }
		wait.Until(t, "the sign-in to wait on the owner", waiting)
		// The suspension's deadline is far past the test's wait: one that waited for the sign-in
		// would run the wait out.
		far, cancel := context.WithDeadline(ctx, time.Now().Add(2*wait.Limit))
		defer cancel()
		wait.Returns(t, "the suspension", func() {
			if err := r.engine.Suspend(far); err != nil {
				t.Errorf("suspend: %v", err)
			}
		})
		for name, w := range map[string]*behindWork{"attention": look, "software": software, "key": key} {
			if w.ended.Load() == 0 {
				t.Errorf("the %s check still runs after the suspension", name)
			}
		}
		select {
		case ev := <-answered:
			t.Fatalf("the sign-in ended at the suspension: %+v", ev)
		default:
		}
		r.resume(t)
		if !waiting() {
			t.Fatal("after the suspension, the sign-in no longer waits on the owner")
		}
		resp, err := http.Get(page)
		if err != nil {
			t.Fatalf("the redirect after the resume: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if ev := wait.Recv(t, "the sign-in's answer after the resume", answered); ev.Type != protocol.TypeResult {
			t.Fatalf("after the resume: %+v", ev)
		}

		// A job waiting on the owner survives a suspension.
		alert.block.Store(true)
		go func() {
			_, _ = r.client.Run(ctx, protocol.CommandRequest{Command: "test.send",
				Params: map[string]string{"account": string(r.account.ID)}}, nil)
		}()
		wait.Until(t, "the job to wait on the owner", func() bool { _, ok := waitingOn("test.send"); return ok })
		r.suspend(t)
		r.resume(t)
		job, ok := waitingOn("test.send")
		if !ok {
			t.Fatal("after suspend and resume, the job no longer waits on the owner")
		}
		if _, err := r.client.Cancel(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		alert.block.Store(false)
		wait.Until(t, "the cancelled job to stop waiting", func() bool { _, ok := waitingOn("test.send"); return !ok })
	}) {
		return
	}

	if !t.Run("a suspension logs its beginning before it waits, its stages, the sync still running; none given says so", func(t *testing.T) {
		if err := r.engine.Suspend(ctx); err != nil {
			t.Fatal(err)
		}
		if began, _ := suspendRecords(t, r.home); began == nil || began["given"] != "none" || began["given_ms"] != nil {
			t.Errorf("a suspension with no deadline logged %v, want given none and no given_ms", began)
		}
		r.resume(t)
		beforeSuspension := suspensionsBegun(t, r.home)
		release, holding := make(chan struct{}), make(chan struct{})
		released := sync.OnceFunc(func() { close(release) })
		t.Cleanup(released)
		// A piece of sync that outlives its cancel until released, on the coordinator's run and board.
		if !pieces.Mail.Later(ctx, func(context.Context) {
			piece := pieces.Mail.Board().Start(r.account.ID, activity.KindSync, 0)
			close(holding)
			<-release
			piece.End("released", 0, 0)
		}) {
			t.Fatal("the held sync was not begun")
		}
		wait.Recv(t, "the held sync to start", holding)
		given, cancel := context.WithDeadline(ctx, wait.Deadline())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.engine.Suspend(given) }()
		wait.Until(t, "the suspension's beginning in the log", func() bool { return suspensionsBegun(t, r.home) > beforeSuspension })
		select {
		case <-done:
			t.Fatal("the suspension ended before the held sync let it")
		default:
		}
		began, ended := suspendRecords(t, r.home)
		if ended != nil {
			t.Fatal("the suspension's end was logged while sync still held it")
		}
		if ms, ok := began["given_ms"].(float64); !ok || ms <= 0 || ms > float64(wait.Limit/time.Millisecond) {
			t.Errorf("the beginning's given_ms %v, want the time to the deadline", began["given_ms"])
		}
		// Its deadline is reached by now for the work's part: let sync go and see the end line name it.
		released()
		wait.Recv(t, "the suspension to end", done)
		_, ended = suspendRecords(t, r.home)
		if ended == nil {
			t.Fatal("no record of the suspension's end")
		}
		for _, stage := range []string{"commands_ms", "sync_ms", "reminders_ms", "behind_ms", "stores_ms"} {
			if _, ok := ended[stage].(float64); !ok {
				t.Errorf("the end's %s is %v, want a number", stage, ended[stage])
			}
		}
		r.resume(t)
		// With a reached deadline the sync that outlives its cancel is named.
		hold := make(chan struct{})
		stillRunning := make(chan struct{})
		letGo := sync.OnceFunc(func() { close(hold) })
		t.Cleanup(letGo)
		if !pieces.Mail.Later(ctx, func(context.Context) {
			piece := pieces.Mail.Board().Start(r.account.ID, activity.KindSync, 0)
			close(stillRunning)
			<-hold
			piece.End("released", 0, 0)
		}) {
			t.Fatal("the second held sync was not begun")
		}
		wait.Recv(t, "the second held sync to start", stillRunning)
		past, cancelPast := context.WithDeadline(ctx, time.Now())
		defer cancelPast()
		wait.Returns(t, "the suspension, past its deadline", func() { _ = r.engine.Suspend(past) })
		letGo()
		_, ended = suspendRecords(t, r.home)
		running, _ := ended["sync_running"].([]any)
		named := false
		for _, w := range running {
			if m, ok := w.(map[string]any); ok && m["account"] == string(r.account.ID) && m["kind"] == string(activity.KindSync) {
				named = true
			}
		}
		if !named {
			t.Errorf("the end's sync_running %v, want account %s's sync", ended["sync_running"], r.account.ID)
		}
		r.resume(t)
	}) {
		return
	}

	if !t.Run("upkeep stops on suspend before the store closes, goes on at the resume, and runs again when wanted", func(t *testing.T) {
		r.suspend(t)
		st, err := store.Open(filepath.Join(r.home, "outwright.db"))
		if err != nil {
			t.Fatal(err)
		}
		own := model.NewAccount(model.NewAccountID(), "eva@example.org",
			model.Endpoint{Host: "127.0.0.1", Port: 1, Security: string(lineconn.PlainLoopbackOnly)},
			model.Endpoint{Host: "127.0.0.1", Port: 1, Security: string(lineconn.PlainLoopbackOnly)})
		if err := st.SaveAccount(ctx, own); err != nil {
			t.Fatal(err)
		}
		kept := func(db *store.Store, kind model.FolderKind) {
			t.Helper()
			if err := db.ReplaceFolders(ctx, own.ID, []model.Folder{{Account: own.ID, Path: "Kept", Name: "Kept", Kind: kind, UIDValidity: 1}}); err != nil {
				t.Fatal(err)
			}
		}
		kept(st, model.FolderOther)
		folders, err := st.Folders(ctx, own.ID)
		if err != nil || len(folders) == 0 {
			t.Fatalf("folders %v %v", folders, err)
		}
		rows := make([]model.MessageRow, 20)
		for i := range rows {
			rows[i] = model.MessageRow{UID: uint32(i + 1), Thread: model.ThreadID("t" + string(rune('a'+i))),
				From: model.Address{Email: "bo@example.org"}, Subject: "Hej", Date: time.Unix(int64(i), 0), InboxClass: model.InboxFocused}
		}
		if _, err := st.UpsertMessages(ctx, folders[0].ID, rows); err != nil {
			t.Fatal(err)
		}
		// Kept becomes a Sent folder: the people are filled again.
		kept(st, model.FolderSent)
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var first sync.Once
		var suspended atomic.Bool
		var whileSuspended, afterResume atomic.Int64
		r.engine.Store().WatchGate(func(e store.GateEvent) {
			if e.Op != "fill people" || e.Leave {
				return
			}
			if suspended.Load() {
				whileSuspended.Add(1)
			} else {
				afterResume.Add(1)
			}
			first.Do(func() {
				close(entered)
				<-release
			})
		})
		letGo := sync.OnceFunc(func() { close(release) })
		t.Cleanup(func() {
			letGo()
			r.engine.Store().WatchGate(nil)
		})
		r.resume(t)
		wait.Recv(t, "upkeep to start on Resume", entered)
		if owner.reads.Load() == 0 {
			t.Fatal("the upkeep did not wait on the owner by the clock the store was given")
		}
		done := make(chan error, 1)
		go func() { done <- r.engine.Suspend(wait.Context(t)) }()
		wait.Until(t, "the suspension to halt the upkeep", r.engine.HaltingUpkeep)
		letGo()
		if err := wait.Recv(t, "the suspension", done); err != nil {
			_, ended := suspendRecords(t, r.home)
			t.Fatalf("suspended during upkeep: %v (%v)", err, ended)
		}
		suspended.Store(true)
		if n := whileSuspended.Load(); n > 0 {
			t.Fatalf("%d groups of upkeep ran while suspended", n)
		}
		r.noFilesHeld(t)
		from := afterResume.Load()
		suspended.Store(false)
		r.resume(t)
		wait.Until(t, "upkeep to go on after the next Resume", func() bool { return afterResume.Load() != from })
		// Upkeep at rest runs again when the store wants it: a folder whose kind changed is filled again.
		live := r.engine.Store()
		wait.Until(t, "the upkeep to be at rest", live.UpkeepIdle)
		var groups atomic.Int64
		live.WatchGate(func(e store.GateEvent) {
			if e.Op == "fill people" && !e.Leave {
				groups.Add(1)
			}
		})
		kept(live, model.FolderOther)
		wait.Until(t, "the people's fill to run again after the kind changed", func() bool { return groups.Load() > 0 })
		// An upkeep that fails is tried again after a growing wait, never left until the engine restarts.
		var runs atomic.Int32
		waits := make(chan struct {
			d   time.Duration
			end chan time.Time
		}, 8)
		after := func(d time.Duration) <-chan time.Time {
			w := struct {
				d   time.Duration
				end chan time.Time
			}{d, make(chan time.Time, 1)}
			waits <- w
			return w.end
		}
		wanted := make(chan struct{})
		kctx, stop := context.WithCancel(ctx)
		kdone := make(chan struct{})
		go func() {
			defer close(kdone)
			compose.KeepUpkeep(kctx, wanted, compose.Backoff{First: 10 * time.Millisecond, Most: 40 * time.Millisecond, After: after},
				func(context.Context) error {
					if runs.Add(1) < 4 {
						return errors.New("disk full")
					}
					return nil
				})
		}()
		t.Cleanup(func() {
			stop()
			wait.Recv(t, "the upkeep to end", kdone)
		})
		for i, want := range []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond} {
			w := wait.Recv(t, "a wait after a failure: a failure stopped the upkeep", waits)
			if w.d != want || runs.Load() != int32(i+1) {
				t.Fatalf("after %d runs, waited %v, want %v", runs.Load(), w.d, want)
			}
			w.end <- time.Now()
		}
		wait.Until(t, "the run after the last wait", func() bool { return runs.Load() == 4 })
		// Done, it waits for the store to want it, and has run no more meanwhile.
		select {
		case wanted <- struct{}{}:
		case w := <-waits:
			t.Fatalf("done, it waits %v to run again unwanted", w.d)
		case <-wait.Timeout():
			t.Fatal("done, the upkeep never waited for the store to want it")
		}
		wait.Until(t, "the run the store wanted", func() bool { return runs.Load() == 5 })
	}) {
		return
	}

	if !t.Run("a resume ends a suspension at once: under way, during the close, and when the files will not open", func(t *testing.T) {
		// Under way: sync sits in a held search and a command outlives its cancel; the resume does not wait for them.
		// Mail waiting on the server, so the pass has a folder to look into.
		r.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Held\r\nMessage-ID: <held@example.org>\r\n"+
			"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n"), "INBOX")
		r.imap.HoldSearches()
		go func() { _, _ = r.client.Run(ctx, protocol.CommandRequest{Command: "sync.refresh"}, nil) }()
		wait.Until(t, "sync to sit in the held search", func() bool { return r.imap.Held() > 0 })
		stubborn2.start(t, r.client)
		beforeSuspension := suspensionsBegun(t, r.home)
		far, cancel := context.WithDeadline(ctx, time.Now().Add(2*wait.Limit))
		defer cancel()
		suspended := make(chan error, 1)
		go func() { suspended <- r.engine.Suspend(far) }()
		wait.Until(t, "the suspension to begin", func() bool { return suspensionsBegun(t, r.home) > beforeSuspension })
		var err error
		wait.Returns(t, "the resume during the suspension", func() { err = r.engine.Resume(wait.Context(t)) })
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if ev := r.run(t, "mail.folders", nil); ev.Type != protocol.TypeResult {
			t.Fatalf("a command after the resume: %+v", ev)
		}
		if r.imap.Held() == 0 {
			t.Fatal("the server no longer holds the search: the answer may have waited for it")
		}
		wait.Recv(t, "the suspension to end", suspended)
		stubborn2.Release()
		r.imap.ReleaseSearches()

		// During the close: the store closing is held, the resume comes, and the files open again.
		entered, release := make(chan struct{}), make(chan struct{})
		r.engine.HoldClosing(func() {
			close(entered)
			<-release
		})
		var lateRelease sync.Once
		t.Cleanup(func() { lateRelease.Do(func() { close(release) }) })
		closed := make(chan error, 1)
		go func() { closed <- r.engine.Suspend(wait.Context(t)) }()
		wait.Recv(t, "the suspension to begin closing the files", entered)
		// A second suspension whose own time ends while it waits for this one says it did not suspend.
		cctx, ccancel := context.WithCancel(wait.Context(t))
		second := make(chan error, 1)
		go func() { second <- r.engine.Suspend(cctx) }()
		ccancel()
		if err := wait.Recv(t, "the second suspension", second); !errors.Is(err, compose.ErrStillBusy) {
			t.Fatalf("a suspension that never began answered %v, want ErrStillBusy", err)
		}
		resumed := make(chan error, 1)
		go func() { resumed <- r.engine.Resume(wait.Context(t)) }()
		lateRelease.Do(func() { close(release) })
		if err := wait.Recv(t, "the resume during the close", resumed); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if ev := r.run(t, "mail.list", nil); ev.Type != protocol.TypeResult {
			t.Fatalf("a read after the resume: %+v", ev)
		}
		wait.Recv(t, "the suspension to end", closed)
		r.engine.HoldClosing(nil)

		// A closed store that holds its close until its context ends: the resume ends it, commands answer at once.
		stores.holdClose.Store(true)
		deadline, cancelFar := context.WithDeadline(ctx, time.Now().Add(10*wait.Limit))
		defer cancelFar()
		holding := make(chan error, 1)
		go func() { holding <- r.engine.Suspend(deadline) }()
		wait.Recv(t, "the close to begin", stores.closing)
		go func() { _ = r.engine.Resume(wait.Context(t)) }()
		wait.Returns(t, "a command after the resume", func() {
			if ev := r.run(t, "mail.folders", nil); ev.Type != protocol.TypeResult {
				t.Errorf("a command after the resume: %+v", ev)
			}
		})
		wait.Recv(t, "the suspension to end", holding)
		stores.holdClose.Store(false)

		// Files that will not open again: the resume that ends a suspension says so, and holds no file.
		stores.failResume.Store(true)
		stores.holdClose.Store(false)
		r.suspend(t)
		if err := r.engine.Resume(wait.Context(t)); err == nil {
			t.Fatal("the resume did not fail")
		}
		r.noFilesHeld(t)
		stores.failResume.Store(false)
		r.resume(t)
	}) {
		return
	}

	if !t.Run("the list is answered on the owner's pipe while every reader the engine's own work may use is busy", func(t *testing.T) {
		release, err := r.engine.Store().HoldReadsForTest(wait.Context(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		owner, err := client.Over(wait.Context(t), r.engine.OwnerPipe(wait.Context(t)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = owner.Close() })
		wait.Returns(t, "the list on the owner's pipe", func() {
			ev, err := owner.Run(wait.Context(t), protocol.CommandRequest{Command: "mail.list"}, nil)
			if err != nil || ev.Type != protocol.TypeResult {
				t.Errorf("the list: %+v %v", ev, err)
			}
		})
		release()
	}) {
		return
	}

	if !t.Run("an account's password is in no broadcast, log line or answer, refused or kept", func(t *testing.T) {
		const password = "Pw-7f3aé☃-distinctive"
		watcher, err := client.Dial(ctx, r.home, client.NoStart(), client.WithBroadcasts())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = watcher.Close() })
		var mu sync.Mutex
		var heard [][]byte
		watcher.OnBroadcast(func(e protocol.Event) {
			b, _ := json.Marshal(e)
			mu.Lock()
			heard = append(heard, b)
			mu.Unlock()
		})
		params := map[string]string{"email": "cy@example.org", "password": password, "sender_name": "Cy",
			"imap": r.imap.Host() + ":" + itoa(int(r.imap.Port())) + "/plain-loopback",
			"smtp": r.smtp.Host() + ":" + itoa(int(r.smtp.Port())) + "/plain-loopback"}
		end := r.run(t, "accounts.add", params)
		if end.Type != protocol.TypeError || end.Code != protocol.CodeSignInNeeded {
			t.Fatalf("a refused password: %+v", end)
		}
		answer, _ := json.Marshal(end)
		params["email"], params["password"] = imapserver.User, imapserver.Password
		if end := r.run(t, "accounts.add", params); end.Type != protocol.TypeResult {
			t.Fatalf("an add: %+v", end)
		}
		wait.Until(t, "both jobs heard ending", func() bool {
			mu.Lock()
			defer mu.Unlock()
			ended := 0
			for _, b := range heard {
				ended += strings.Count(string(b), `"event":"ended"`)
			}
			return ended >= 2
		})
		logged, err := os.ReadFile(filepath.Join(r.home, "daemon.log"))
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, text := range append(append(heard, answer), logged) {
			if strings.Contains(string(text), "distinctive") {
				t.Errorf("the password is in %.200s", text)
			}
		}
	}) {
		return
	}

	if !t.Run("the log tells each request to a server, its protocol, verb, server and time", func(t *testing.T) {
		server := r.imap.Host() + ":" + itoa(int(r.imap.Port()))
		var line map[string]any
		wait.Until(t, "a wire line for the account's IMAP server in the log", func() bool {
			for _, l := range logRecords(t, r.home) {
				if l["msg"] == "wire" && l["proto"] == "imap" && l["server"] == server && l["op"] != "" {
					line = l
					return true
				}
			}
			return false
		})
		if _, ok := line["us"].(float64); !ok {
			t.Fatalf("a wire line without its time: %v", line)
		}
	}) {
		return
	}

	if !t.Run("a resume does not wait for the queues' replay: a command is answered while a queued change waits on a server that never answers", func(t *testing.T) {
		// The change is queued and its queue not yet sent when the engine is suspended, so the
		// suspension ends at once; the server stops answering before the resume replays the queue.
		if ev := r.run(t, "mail.folder_create", map[string]string{"account": string(r.account.ID), "name": "Queued"}); ev.Type != protocol.TypeResult {
			t.Fatalf("queueing a change: %+v", ev)
		}
		wait.Recv(t, "the queued change's delay to begin", actions.armed)
		r.suspend(t)
		r.imap.StopAnswering()
		resumed := make(chan error, 1)
		go func() { resumed <- r.engine.Resume(wait.Context(t)) }()
		if ev := r.run(t, "mail.folders", nil); ev.Type != protocol.TypeResult {
			t.Fatalf("a command while resuming: %+v", ev)
		}
		r.imap.Stop()
		wait.Recv(t, "the resume", resumed)
	}) {
		return
	}

	t.Run("the log is turned over at its limit, keeps writing after a failed turn-over, every file the owner's alone", func(t *testing.T) {
		small := startRig(t, &fake.Alert{}, func(o *compose.Options) { o.LogLimit = 4096 }, compose.Start)
		line := strings.Repeat("x", 2000)
		for range 3 {
			small.engine.Log().Info("filler", "text", line)
		}
		matches, _ := filepath.Glob(filepath.Join(small.home, "daemon.log*"))
		if len(matches) < 2 {
			t.Fatalf("the log was not turned over at 4 KiB: %v", matches)
		}
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() > 4096 || info.Mode().Perm() != 0o600 {
				t.Errorf("%s is %d octets, %v", m, info.Size(), info.Mode().Perm())
			}
		}
		path := filepath.Join(t.TempDir(), "daemon.log")
		first, last := []byte(strings.Repeat("x", 59)+"\n"), []byte(strings.Repeat("y", 59)+"\n")
		if err := compose.TurnedOverLog(path, 100, 2, [][]byte{first, first, last}, func(i int) bool { return i == 1 }); err != nil {
			t.Fatalf("a write after a failed turn-over: %v", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != string(last) {
			t.Errorf("the new log holds %q, want only the last line (%v)", got, err)
		}
		if old, err := os.ReadFile(path + ".1"); err != nil || !strings.Contains(string(old), string(first)) {
			t.Errorf("the older log: %q %v", old, err)
		}
	})
}

func itoa(n int) string { return strconv.Itoa(n) }

// idleClock is the clock the upkeep's wait on the owner goes by in a test: every look at it is an
// hour later than the one before, so the owner has always been idle for long, and its sleeps end
// at once. reads counts the looks, which is how a test sees the upkeep went by it.
type idleClock struct{ reads atomic.Int64 }

func (c *idleClock) Now() time.Time {
	return time.Unix(1_900_000_000, 0).Add(time.Duration(c.reads.Add(1)) * time.Hour)
}

func (c *idleClock) After(time.Duration) <-chan time.Time {
	end := make(chan time.Time, 1)
	end <- time.Time{}
	return end
}

// actionWaits stands in for the mail coordinator's waits (Options.MailAfter): the delay between a
// change queued and its queue sent ends when the test fires it, and no other wait of the
// coordinator ends.
type actionWaits struct {
	armed chan chan time.Time
}

func newActionWaits() *actionWaits { return &actionWaits{armed: make(chan chan time.Time, 64)} }

func (a *actionWaits) after(kind mail.Pace, _ time.Duration) <-chan time.Time {
	if kind != mail.PaceAction {
		return nil
	}
	end := make(chan time.Time, 1)
	select {
	case a.armed <- end:
	default:
	}
	return end
}

// fire ends the next delay begun.
func (a *actionWaits) fire(t *testing.T) {
	t.Helper()
	wait.Recv(t, "a queued change's delay to begin", a.armed) <- time.Time{}
}
