// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/store"
)

// heldRelay is a push relay that takes every request and answers none, until the test ends or the
// request's own context does.
type heldRelay struct {
	srv  *httptest.Server
	mu   sync.Mutex
	held int
	// ended is how many of the held requests have ended, by the client giving up or the test's end.
	ended int
	done  chan struct{}
}

func startHeldRelay(t *testing.T) *heldRelay {
	t.Helper()
	r := &heldRelay{done: make(chan struct{})}
	r.srv = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.held++
		r.mu.Unlock()
		// The body is read first: the server notices the client leaving only once it has.
		_, _ = io.Copy(io.Discard, req.Body)
		defer func() {
			r.mu.Lock()
			r.ended++
			r.mu.Unlock()
		}()
		select {
		case <-req.Context().Done():
		case <-r.done:
		}
	}))
	t.Cleanup(func() {
		close(r.done)
		r.srv.CloseClientConnections()
		r.srv.Close()
	})
	return r
}

// Ended is how many held requests ended: one that did was waited out by its caller, which gives
// up only after seconds, so an action answered before that did not wait for the relay.
func (r *heldRelay) Ended() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ended
}

// Held is how many requests the relay is holding now or has held.
func (r *heldRelay) Held() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

// blackhole is a mail server that accepts a connection and never says a word: the slowest network.
func blackhole(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return l
}

// world is an engine with everything it could wait for held: the mail servers of the generated
// mailbox never answer, an IMAP and a JMAP account sit in held searches, selects and fetches, the
// relay holds a renewal, and the owner's connection is open.
type world struct {
	*rig
	owner *client.Client
	jmap  *jmapserver.Server
	relay *heldRelay
	// gen is the generated mailbox's first account, with its Inbox and two of the Inbox's
	// messages: one held with its body, one not.
	gen            model.AccountID
	inbox          model.FolderID
	held, notHeld  model.MessageID
	pushed, pushOn model.AccountID
}

// heldWorld is a world on a small generated mailbox.
func heldWorld(t *testing.T) *world {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := storegen.Generate(context.Background(), st, storegen.Options{Seed: 7, Messages: 60, Accounts: 1, BodiesShare: 0.5}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return heldWorldOn(t, path)
}

// copyStoreFiles copies the store at from (with its log) to to.
func copyStoreFiles(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(from + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// heldWorldOn is a world on a copy of the generated mailbox at path.
func heldWorldOn(t *testing.T, path string) *world {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	w := &world{rig: &rig{home: dir + "/home", imap: imapserver.Start(t, imapserver.Options{}), alert: &fake.Alert{Allow: true}}}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	w.smtp = smtp
	w.jmap = jmapserver.New(t)
	w.relay = startHeldRelay(t)
	if err := os.MkdirAll(w.home, 0o700); err != nil {
		t.Fatal(err)
	}
	copyStoreFiles(t, path, filepath.Join(w.home, "outwright.db"))
	st, err := store.Open(filepath.Join(w.home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	secrets := &fake.Secrets{}
	plain := string(lineconn.PlainLoopbackOnly)
	silent := blackhole(t).Addr().(*net.TCPAddr)
	generated, err := st.Accounts(ctx)
	if err != nil || len(generated) == 0 {
		t.Fatalf("the generated accounts: %v", err)
	}
	for _, a := range generated {
		a.IMAP = model.Endpoint{Host: "127.0.0.1", Port: uint16(silent.Port), Security: plain}
		a.SMTP = a.IMAP
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("x")); err != nil {
			t.Fatal(err)
		}
	}
	w.gen = generated[0].ID
	imapAccount := model.NewAccount(model.NewAccountID(), "held@example.org",
		model.Endpoint{Host: w.imap.Host(), Port: w.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	imapAccount.User = imapserver.User
	w.account = imapAccount
	jmapAccount := model.NewAccount(model.NewAccountID(), "jmap@example.org",
		model.Endpoint{Host: w.imap.Host(), Port: w.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	jmapAccount.User, jmapAccount.MailVia = jmapserver.User, model.MailViaJMAP
	for _, a := range []model.Account{imapAccount, jmapAccount} {
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	for id, pw := range map[model.AccountID]string{imapAccount.ID: imapserver.Password, jmapAccount.ID: jmapserver.Password} {
		if err := secrets.Set(accounts.PasswordKey(id), model.NewSecret(pw)); err != nil {
			t.Fatal(err)
		}
	}
	if err := secrets.Set(push.DeviceKey, model.NewSecret("device-secret")); err != nil {
		t.Fatal(err)
	}
	// A device and a subscription the relay has to be asked about, so a renewal holds push's slot.
	if err := st.SetPushDevice(ctx, store.PushDevice{ID: "device-1", Token: []byte("token-1")}); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePushRegistration(ctx, store.PushRegistration{Subscription: "sub-1",
		PushURL: w.relay.srv.URL + "/push/sub-1", Account: imapAccount, Method: "jmap", Handle: "ps1"}); err != nil {
		t.Fatal(err)
	}
	w.pushed = imapAccount.ID
	w.pushOn = jmapAccount.ID
	w.pickMessages(t, st, generated[0].ID)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// The world is held before the engine starts: nothing it asks of a server is ever answered.
	w.imap.Deliver(hello, "INBOX")
	w.imap.HoldSearches()
	w.imap.HoldFetches()
	w.imap.HoldBodies()
	w.imap.HoldSelects("INBOX")
	w.jmap.AcceptPassword(jmapserver.User, jmapserver.Password)
	w.jmap.Deliver("Inbox", hello)
	w.jmap.Hold()
	t.Cleanup(func() {
		w.imap.ReleaseSearches()
		w.imap.ReleaseFetches()
		w.imap.ReleaseBodies()
		w.imap.ReleaseSelects()
		w.jmap.Release()
	})

	services := fake.Services()
	services.Alert, services.Secrets = w.alert, secrets
	relayURL, err := url.Parse(w.relay.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	jmapAt := w.jmap.URL()
	o := compose.Options{Plan: "open", Platform: services, Relay: relayURL, APNs: relay.Development, RelayAuth: unproved,
		JMAPHost: func(a model.Account) string {
			if a.ID == jmapAccount.ID {
				return jmapAt
			}
			return ""
		}}
	ctx, cancel := context.WithCancel(context.Background())
	w.engine, err = compose.Start(ctx, o, w.home)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { _ = w.engine.Listen(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		wait.Recv(t, "the engine to stop listening", stopped)
		w.engine.Close()
	})
	w.owner, err = client.Over(wait.Context(t), w.engine.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.owner.Close() })

	// Sync and a renewal are under way, each in a held call of its own.
	go func() {
		_, _ = w.owner.Run(ctx, protocol.CommandRequest{Command: "sync.refresh"}, nil)
	}()
	go func() {
		_, _ = w.owner.Run(ctx, protocol.CommandRequest{Command: "push.renew"}, nil)
	}()
	wait.Until(t, "sync to sit in the held IMAP server", func() bool { return w.imap.Held() > 0 })
	wait.Until(t, "sync to sit in the held JMAP server", func() bool { return w.jmap.Held() > 0 })
	wait.Until(t, "the renewal to sit in the held relay", func() bool { return w.relay.Held() > 0 })
	return w
}

// pickMessages names the generated account's Inbox and two of its messages, one with its body held
// and one without.
func (w *world) pickMessages(t *testing.T, st *store.Store, account model.AccountID) {
	t.Helper()
	ctx := context.Background()
	folders, err := st.Folders(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		if f.Kind == model.FolderInbox {
			w.inbox = f.ID
		}
	}
	index, err := st.FolderIndexRange(ctx, w.inbox, 1, math.MaxUint32, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]model.MessageID, 0, len(index))
	for _, id := range index {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		m, err := st.Message(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case m.HasBody && w.held == 0:
			w.held = id
		case !m.HasBody && w.notHeld == 0:
			w.notHeld = id
		}
	}
	if w.held == 0 || w.notHeld == 0 {
		t.Fatalf("the Inbox holds no message with a body (%v) or none without (%v)", w.held, w.notHeld)
	}
	w.gen = account
}

// action is one thing the user does from a screen: it answers nil once the engine has answered.
type action struct {
	name string
	do   func(ctx context.Context, w *world) error
}

// result runs a command on the owner's connection and answers an error unless a result comes.
func (w *world) result(ctx context.Context, name string, params map[string]string) error {
	ev, err := w.owner.Run(ctx, protocol.CommandRequest{Command: name, Params: params}, nil)
	if err != nil {
		return err
	}
	if ev.Type != protocol.TypeResult {
		return fmt.Errorf("%s: %s %s", name, ev.Code, ev.Msg)
	}
	return nil
}

// ownersActions are the commands the screens send, each in the shape the app sends it.
func ownersActions() []action {
	plain := func(name string, params func(*world) map[string]string) action {
		return action{name: name, do: func(ctx context.Context, w *world) error {
			var p map[string]string
			if params != nil {
				p = params(w)
			}
			return w.result(ctx, name, p)
		}}
	}
	return []action{
		plain("mail.list", func(w *world) map[string]string { return map[string]string{"folder": w.inbox.Wire()} }),
		plain("mail.folders", nil),
		plain("accounts.list", nil),
		plain("accounts.get", func(w *world) map[string]string { return map[string]string{"id": string(w.gen)} }),
		plain("mail.thread", func(w *world) map[string]string { return map[string]string{"thread": w.held.ThreadWire()} }),
		{name: "mail.read (body held)", do: func(ctx context.Context, w *world) error {
			return w.result(ctx, "mail.read", map[string]string{"id": w.held.Wire()})
		}},
		{name: "mail.read (body not held)", do: func(ctx context.Context, w *world) error {
			// The body is on a server that never answers: the message's row comes first, as progress.
			call, cancel := context.WithCancel(ctx)
			defer cancel()
			told := make(chan struct{}, 1)
			ended := make(chan error, 1)
			go func() {
				ev, err := w.owner.Run(call, protocol.CommandRequest{Command: "mail.read",
					Params: map[string]string{"id": w.notHeld.Wire()}}, func(e protocol.Event) {
					if e.Type == protocol.TypeProgress {
						select {
						case told <- struct{}{}:
						default:
						}
					}
				})
				if err == nil && ev.Type != protocol.TypeResult {
					err = fmt.Errorf("mail.read: %s %s", ev.Code, ev.Msg)
				}
				ended <- err
			}()
			select {
			case <-told:
				return nil
			case err := <-ended:
				return err
			case <-ctx.Done():
				return errors.New("mail.read of a body not held told nothing")
			}
		}},
		plain("calendar.events", nil),
		plain("contacts.list", nil),
		{name: "settings.get", do: func(ctx context.Context, w *world) error {
			_, err := w.owner.Settings(ctx, protocol.SettingsRequest{Operation: protocol.SettingsGet})
			return err
		}},
		plain("push.status", nil),
		plain("push.token", func(*world) map[string]string {
			return map[string]string{"token": base64.StdEncoding.EncodeToString([]byte("token-2"))}
		}),
		plain("push.enable", func(w *world) map[string]string {
			return map[string]string{"account": string(w.pushOn), "wait": protocol.BoolNo}
		}),
		plain("accounts.set", func(w *world) map[string]string {
			return map[string]string{"account": string(w.gen), "name": "Renamed"}
		}),
		plain("mail.mark", func(w *world) map[string]string {
			return map[string]string{"ids": w.held.Wire(), "flagged": protocol.BoolYes}
		}),
	}
}

// answerAll runs every action and names the ones the engine did not answer. An action that
// returns only once the relay's request it was waiting behind ended (the caller gives up on it after
// seconds) waited for the relay; relayStillHeld says the request is still to be held.
func (w *world) answerAll(t *testing.T, when string, relayStillHeld bool) {
	t.Helper()
	for _, a := range ownersActions() {
		wait.Returns(t, a.name+" "+when, func() {
			if err := a.do(wait.Context(t), w); err != nil {
				t.Errorf("%s %s: %v", a.name, when, err)
			}
		})
		if relayStillHeld && w.relay.Ended() > 0 {
			t.Fatalf("%s %s: answered only after the relay's held request ended: it waited for the relay", a.name, when)
		}
	}
}

// The commands the screens send are answered while every server, the relay and the engine's own
// background work are held, and again when a return from the background comes while the engine
// suspends.
func TestTheOwnersActionsAnswerWhileTheWorldIsHeld(t *testing.T) {
	w := heldWorld(t)
	if !t.Run("every action answers while the world is held, none waiting for the relay", func(t *testing.T) {
		w.answerAll(t, "while the world is held", true)
	}) {
		return
	}
	t.Run("and again after a return that raced the suspension", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(2*wait.Limit))
		defer cancel()
		suspended := make(chan error, 1)
		before := suspensionsBegun(t, w.home)
		go func() { suspended <- w.engine.Suspend(ctx) }()
		wait.Until(t, "the suspension to begin", func() bool { return suspensionsBegun(t, w.home) > before })
		var err error
		wait.Returns(t, "the resume", func() { err = w.engine.Resume(wait.Context(t)) })
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		// The suspension ended the renewal's request, as it should: what is held now is the rest.
		w.answerAll(t, "after a return that raced the suspension", false)
		wait.Recv(t, "the suspension to end", suspended)
	})
}

// unproved is a build that offers push and sends no proof of the app, which no fake asks for.
func unproved(t http.RoundTripper) http.RoundTripper { return t }
