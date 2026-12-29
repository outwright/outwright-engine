// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/logs"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// addressedStandIn is an addressed method that hands out one address and checks as told.
type addressedStandIn struct {
	address Address

	mu         sync.Mutex
	checkFails error
	renewal    Renewal
	joinable   bool
	subscribed []string
	issued     int
	joined     int
	removed    []string
}

func newAddressed() *addressedStandIn {
	u, _ := url.Parse("https://push.example.org/v1/channels/channel-1/plain")
	return &addressedStandIn{address: Address{Handle: "channel-1", URL: u}, joinable: true}
}

func (m *addressedStandIn) set(f func(*addressedStandIn)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(m)
}

func (m *addressedStandIn) Kind() string { return "addressed" }

func (m *addressedStandIn) SetupGuide(context.Context, model.Account) *url.URL { return nil }

func (m *addressedStandIn) Offers(context.Context, model.Account) bool { return true }

func (m *addressedStandIn) Recognizes(u *url.URL, _ *url.URL) bool {
	return u.Host == "push.example.org" && len(u.Path) > 6 && u.Path[len(u.Path)-6:] == "/plain"
}

func (m *addressedStandIn) Issue(context.Context, *RelayAccess) (Address, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issued++
	return m.address, nil
}

func (m *addressedStandIn) Join(_ context.Context, u *url.URL, _ *RelayAccess) (*Address, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.joined++
	if u.String() == m.address.URL.String() && m.joinable {
		a := m.address
		return &a, nil
	}
	return nil, nil
}

func (m *addressedStandIn) Subscribe(_ context.Context, s Setup) (string, error) {
	if s.Address == nil {
		return "", ErrUnsupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkFails != nil {
		return "", m.checkFails
	}
	m.subscribed = append(m.subscribed, s.Subscription.ID)
	return s.Address.Handle, nil
}

func (m *addressedStandIn) Renew(context.Context, string, model.Account, time.Time, *RelayAccess) (Renewal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renewal, nil
}

func (m *addressedStandIn) Remove(_ context.Context, handle string, _ model.Account, _ *RelayAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, handle)
	return nil
}

// automaticStandIn is an automatic method that offers push, as Dovecot's or JMAP's does.
type automaticStandIn struct {
	mu      sync.Mutex
	removed int
}

func (m *automaticStandIn) Kind() string { return "automatic" }

func (m *automaticStandIn) SetupGuide(context.Context, model.Account) *url.URL { return nil }

func (m *automaticStandIn) Offers(context.Context, model.Account) bool { return true }

func (m *automaticStandIn) Subscribe(context.Context, Setup) (string, error) { return "auto", nil }

func (m *automaticStandIn) Renew(context.Context, string, model.Account, time.Time, *RelayAccess) (Renewal, error) {
	return Kept, nil
}

func (m *automaticStandIn) Remove(context.Context, string, model.Account, *RelayAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed++
	return nil
}

func addressRig(t *testing.T, m *addressedStandIn, also ...Method) *rig {
	return methodsRig(t, append(also, m)...)
}

func (g *rig) address(s *Service) string {
	if u := s.Address(ctx, g.account.ID); u != nil {
		return u.String()
	}
	return ""
}

// OffersPush is whether push can be switched on for the account: an address was issued for it, or
// a method offers push (what Enable asks).
func (s *Service) OffersPush(ctx context.Context, a model.Account) bool {
	if _, ok := s.issued(ctx, a.ID); ok {
		return true
	}
	return s.offering(ctx, a) != nil
}

// AddressOffered is whether an addressed method offers this account.
func (s *Service) AddressOffered(ctx context.Context, a model.Account) bool {
	return s.addressed(ctx, a) != nil
}

var token = []byte{0xAB, 0xCD, 0x01}

// jmapRig is a rig whose one method is a mail server pushing like JMAP.
func jmapRig(t *testing.T, timing ...Timing) (*rig, *mailServer) {
	var server *mailServer
	g := newRig(t, func(r *fakeRelay) []Method {
		server = newMailServer(r)
		return []Method{server}
	}, timing...)
	return g, server
}

// expectActive is push on for exactly these accounts, each one's subscriptions live: active at
// the relay and verified at the mail server, nothing else left on either (but the unreachable
// mail server subscriptions of an account whose server refuses it).
func expectActive(t *testing.T, g *rig, server *mailServer, accounts []model.AccountID, unreachable ...string) {
	t.Helper()
	regs := g.registrations()
	var got, handles, subs []string
	for _, r := range regs {
		got = append(got, string(r.Account.ID))
		handles = append(handles, r.Handle)
		subs = append(subs, r.Subscription)
	}
	var want []string
	for _, a := range accounts {
		want = append(want, string(a))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("push on for %v, want %v", got, want)
	}
	relaySubs := g.relay.subscriptions()
	if len(relaySubs) != len(subs) {
		t.Fatalf("relay has %v, registrations %v", relaySubs, subs)
	}
	for _, s := range subs {
		if !relaySubs[s] {
			t.Fatalf("relay subscription %s not active: %v", s, relaySubs)
		}
	}
	serverSubs := server.subscriptions()
	for _, u := range unreachable {
		delete(serverSubs, u)
	}
	if len(serverSubs) != len(handles) {
		t.Fatalf("mail server has %v, registrations %v", serverSubs, handles)
	}
	for _, h := range handles {
		if s, ok := serverSubs[h]; !ok || !s.verified {
			t.Fatalf("server subscription %s: %+v", h, s)
		}
	}
}

// warnings records the service's warnings: the account each names.
type warnings struct {
	mu       sync.Mutex
	accounts []string
}

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }

func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "account" {
			w.accounts = append(w.accounts, a.Value.String())
		}
		return true
	})
	return nil
}

func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }

func (w *warnings) WithGroup(string) slog.Handler { return w }

func (w *warnings) named(account model.AccountID) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, a := range w.accounts {
		if a == string(account) {
			n++
		}
	}
	return n
}

// observedRig is a JMAP rig whose service journals and logs.
func observedRig(t *testing.T) (*rig, *mailServer, *diagnostics.Journal, *warnings) {
	t.Helper()
	j := journalOn(t)
	w := &warnings{}
	var server *mailServer
	g := newRig(t, func(r *fakeRelay) []Method {
		server = newMailServer(r)
		return []Method{server}
	})
	g.journal = j
	g.log = slog.New(w)
	g.service = g.relaunched()
	return g, server, j, w
}

// pushCodes is the journal's push codes of the account, oldest first.
func pushCodes(t *testing.T, j *diagnostics.Journal, account model.AccountID) []string {
	t.Helper()
	entries, err := j.Entries(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for i := len(entries) - 1; i >= 0; i-- {
		if e := entries[i]; e.Area == diagnostics.AreaPush && e.Account == account {
			codes = append(codes, e.Code)
		}
	}
	return codes
}

// folderServer is a mail server whose push must be told the alerting folders: it keeps the paths
// it was last told per handle, answers a new handle for each telling, and covers them or not.
type folderServer struct {
	*mailServer
	mu      sync.Mutex
	told    [][]string
	covered bool
	err     error
}

func (m *folderServer) Kind() string { return "folders" }

func (m *folderServer) SetFolders(_ context.Context, handle string, _ model.Account, folders []model.Folder, _ *RelayAccess) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return "", false, m.err
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Path)
	}
	m.told = append(m.told, paths)
	return fmt.Sprintf("%s#%d", baseHandle(handle), len(m.told)), m.covered, nil
}

// Renew and Remove take the handles SetFolders answered as the one Subscribe made.
func (m *folderServer) Renew(ctx context.Context, handle string, a model.Account, until time.Time, r *RelayAccess) (Renewal, error) {
	return m.mailServer.Renew(ctx, baseHandle(handle), a, until, r)
}

func (m *folderServer) Remove(ctx context.Context, handle string, a model.Account, r *RelayAccess) error {
	return m.mailServer.Remove(ctx, baseHandle(handle), a, r)
}

func baseHandle(h string) string {
	for i := range len(h) {
		if h[i] == '#' {
			return h[:i]
		}
	}
	return h
}

func (m *folderServer) last() ([]string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.told) == 0 {
		return nil, 0
	}
	return m.told[len(m.told)-1], len(m.told)
}

func folderRig(t *testing.T, covered bool) (*rig, *folderServer) {
	t.Helper()
	var server *folderServer
	g := newRig(t, func(r *fakeRelay) []Method {
		server = &folderServer{mailServer: newMailServer(r), covered: covered}
		return []Method{server}
	})
	g.must(g.store.ReplaceFolders(ctx, g.account.ID, []model.Folder{
		{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1},
		{Account: g.account.ID, Path: "Rules/Kvitton", Name: "Kvitton", Kind: model.FolderOther, UIDValidity: 1},
		{Account: g.account.ID, Path: "Rules/Ärenden", Name: "Ärenden", Kind: model.FolderOther, UIDValidity: 1}}))
	g.alerts("Rules/Kvitton", true)
	return g, server
}

func (g *rig) alerts(path string, on bool) {
	g.t.Helper()
	folders, err := g.store.Folders(ctx, g.account.ID)
	g.must(err)
	for _, f := range folders {
		if f.Path == path {
			g.must(g.store.SetFolderAlerts(ctx, f.ID, on, time.Now()))
			return
		}
	}
	g.t.Fatalf("no folder %s", path)
}

// loggedRig is a rig over one stand-in method whose service logs its failures to the counter.
func loggedRig(t *testing.T, m *standIn) (*rig, *logs.Failures) {
	t.Helper()
	g := newRig(t, func(*fakeRelay) []Method { return []Method{m} })
	failures := logs.New()
	g.log = failures.Logger()
	g.service = g.relaunched()
	return g, failures
}

// errRenewCause is why the stand-in's renewal failed.
var errRenewCause = errors.New("the mail server could not be asked")

// enabledLogged is a logged rig over m with push on for its account, and the subscription.
func enabledLogged(t *testing.T, m *standIn) (*rig, *logs.Failures, string) {
	t.Helper()
	g, failures := loggedRig(t, m)
	g.service.SetDeviceToken(ctx, token)
	g.service.cfg.Behind.Wait()
	g.must(g.service.Enable(ctx, g.account))
	return g, failures, g.registration(g.account.ID).Subscription
}

// dropTable drops one of the store's tables beneath it, so each use of it fails.
func (g *rig) dropTable(t *testing.T, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", g.storeAt)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `DROP TABLE `+table); err != nil {
		t.Fatal(err)
	}
}

const jmapPassword = "synthetic"

// jmapMethodRig is a rig whose one method is JMAPMethod on a fake JMAP server, the account's
// password kept.
func jmapMethodRig(t testing.TB, timing ...Timing) (*rig, *jmapserver.Server, *JMAPMethod) {
	t.Helper()
	var server *jmapserver.Server
	method := &JMAPMethod{}
	g := newRig(t, func(*fakeRelay) []Method {
		server = jmapserver.New(t)
		server.AcceptPassword("anna@example.org", jmapPassword)
		method.Host = func(model.Account) string { return server.URL() }
		return []Method{method}
	}, timing...)
	method.Secrets = g.secrets
	g.must(g.secrets.Set(accounts.PasswordKey(g.account.ID), model.NewSecret(jmapPassword)))
	return g, server, method
}

// heldCreate sends every request on, but holds the answer to the first PushSubscription/set that
// creates one until it is released: the server made it, its answer is on its way.
type heldCreate struct {
	next          http.RoundTripper
	held, release chan struct{}
	once          sync.Once
}

func (h *heldCreate) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	resp, err := h.next.RoundTrip(r)
	if err != nil || !bytes.Contains(body, []byte(`"PushSubscription/set"`)) || !bytes.Contains(body, []byte(`"create"`)) {
		return resp, err
	}
	first := false
	h.once.Do(func() { first = true })
	if !first {
		return resp, nil
	}
	close(h.held)
	select {
	case <-h.release:
		return resp, nil
	case <-r.Context().Done():
		_ = resp.Body.Close()
		return nil, r.Context().Err()
	}
}

// standIn is a method that offers push or not, and when asked makes a handle of its own name.
type standIn struct {
	kind     string
	offering bool
	failing  error
	guide    *url.URL
	// renewal is what Renew finds (Kept when not set), and renewCause the cause it answers with it.
	renewal    Renewal
	renewCause error
	// renewing, when set, runs inside each renewal, with its context.
	renewing func(ctx context.Context)

	mu         sync.Mutex
	subscribed []string
	offerAsks  int
	calls      map[string]int
	// relayAnswers is the status of a relay call with the access each step was given, by step.
	relayAnswers map[string]int
}

func (m *standIn) Kind() string { return m.kind }

func (m *standIn) SetupGuide(context.Context, model.Account) *url.URL { return m.guide }

func (m *standIn) Offers(context.Context, model.Account) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offerAsks++
	return m.offering
}

func (m *standIn) Subscribe(ctx context.Context, s Setup) (string, error) {
	if m.failing != nil {
		return "", m.failing
	}
	m.mu.Lock()
	m.subscribed = append(m.subscribed, s.Subscription.ID)
	m.mu.Unlock()
	m.ask(ctx, s.Relay, "subscribe")
	return "handle-" + m.kind, nil
}

func (m *standIn) Renew(ctx context.Context, _ string, _ model.Account, _ time.Time, r *RelayAccess) (Renewal, error) {
	m.ask(ctx, r, "renew")
	if m.renewing != nil {
		m.renewing(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renewal, m.renewCause
}

func (m *standIn) Remove(ctx context.Context, _ string, _ model.Account, r *RelayAccess) error {
	m.ask(ctx, r, "remove")
	return nil
}

func (m *standIn) count(step string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[step]
}

// ask asks the relay for the subscription's pending body, as its own device.
func (m *standIn) ask(ctx context.Context, r *RelayAccess, step string) {
	status := -1
	if r != nil {
		if s, _, err := r.Call(ctx, "GET", "subscriptions/"+r.Subscription.ID+"/pending", nil); err == nil {
			status = s
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls, m.relayAnswers = map[string]int{}, map[string]int{}
	}
	m.calls[step]++
	m.relayAnswers[step] = status
}

func methodsRig(t *testing.T, methods ...Method) *rig {
	g := newRig(t, func(*fakeRelay) []Method { return methods })
	g.service.SetDeviceToken(ctx, []byte{1})
	g.service.cfg.Behind.Wait()
	return g
}

func journalOn(t *testing.T) *diagnostics.Journal {
	t.Helper()
	db, _ := openStore(t)
	return diagnostics.New(diagnostics.Config{Store: db})
}

// fakeRefresh stands in for the one-shot refresh: it stores the mail that arrived at the server
// in the account's Inbox, or answers a failure, or stops answering.
type fakeRefresh struct {
	mu     sync.Mutex
	store  *store.Store
	inbox  map[model.AccountID]model.FolderID
	arrive []model.MessageRow
	calls  []model.AccountID
	answer mail.AccountRefresh
	err    error
	// hang, when not nil, holds the refresh until it is closed, whatever its context says.
	hang chan struct{}
	// ended counts the refreshes that returned.
	ended int
}

func (f *fakeRefresh) RefreshAlerting(ctx context.Context, account model.AccountID, _ time.Time) (mail.AccountRefresh, error) {
	f.mu.Lock()
	arrive, answer, err, hang := f.arrive, f.answer, f.err, f.hang
	f.arrive = nil
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}()
	if len(arrive) > 0 {
		if _, err := f.store.UpsertMessages(ctx, f.inbox[account], arrive); err != nil {
			return mail.AccountRefresh{}, err
		}
	}
	// The call is counted once its mail is stored, so a test that waits for it finds the mail there.
	f.mu.Lock()
	f.calls = append(f.calls, account)
	f.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-ctx.Done():
			// A refresh whose context ended answers that, as the engine's does.
			return mail.AccountRefresh{}, ctx.Err()
		}
	}
	return answer, err
}

func (f *fakeRefresh) deliver(rows ...model.MessageRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arrive = append(f.arrive, rows...)
}

func (f *fakeRefresh) set(fn func(*fakeRefresh)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeRefresh) returned() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ended
}

func (f *fakeRefresh) called() []model.AccountID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.AccountID(nil), f.calls...)
}

// pushedRig is a rig with push on for its account, whose Inbox the refresh fills, and the payload
// a push for it carries.
func pushedRig(t *testing.T) (*rig, *fakeRefresh, *mailServer, []byte) {
	t.Helper()
	g, server := jmapRig(t)
	refresh := &fakeRefresh{store: g.store, inbox: map[model.AccountID]model.FolderID{}}
	g.refresh = refresh
	g.service = g.relaunched()
	g.must(g.store.ReplaceFolders(ctx, g.account.ID,
		[]model.Folder{{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := g.store.Folders(ctx, g.account.ID)
	g.must(err)
	refresh.inbox[g.account.ID] = folders[0].ID
	g.service.SetDeviceToken(ctx, token)
	g.service.cfg.Behind.Wait()
	g.must(g.service.Enable(ctx, g.account))
	return g, refresh, server, apnsPayload(g.registration(g.account.ID).Subscription)
}

// apnsPayload is the relay's APNs payload for a subscription.
func apnsPayload(subscription string) []byte {
	b, _ := json.Marshal(map[string]any{"aps": map[string]any{"alert": map[string]string{"loc-key": "push.newMail"},
		"mutable-content": 1, "sound": "default"}, "s": subscription})
	return b
}

// mailAt is an unread Inbox message dated at the rig's now.
func (g *rig) mailAt(uid uint32, subject string) model.MessageRow {
	return model.MessageRow{UID: uid, Thread: model.ThreadID(subject), From: model.Address{Name: "Bo", Email: "bo@example.org"},
		To: []model.Address{{Email: "anna@example.org"}}, Subject: subject, Date: g.clock.Now(), InboxClass: model.InboxFocused}
}

func subjects(rows []model.MessageRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return out
}

// rulesFolder gives the rig's account a folder a server rule fills, with its alerts on.
func (g *rig) rulesFolder() model.FolderID {
	g.t.Helper()
	g.must(g.store.ReplaceFolders(ctx, g.account.ID, []model.Folder{
		{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1},
		{Account: g.account.ID, Path: "Rules", Name: "Rules", Kind: model.FolderOther, UIDValidity: 1}}))
	folders, err := g.store.Folders(ctx, g.account.ID)
	g.must(err)
	for _, f := range folders {
		if f.Path == "Rules" {
			g.must(g.store.SetFolderAlerts(ctx, f.ID, true, time.Now()))
			return f.ID
		}
	}
	g.t.Fatal("no Rules folder")
	return 0
}

// receivedPayloadRig sets up what FuzzReceivedPayload reads against, hands its seeds to add and
// gives back its check; TestReceivedPayloadSeeds runs the seeds as unit cases.
func receivedPayloadRig(f testing.TB, add func(payload []byte)) func(*testing.T, []byte) {
	db, _ := openStore(f)
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	if err := db.SaveAccount(ctx, a); err != nil {
		f.Fatal(err)
	}
	if err := db.SavePushRegistration(ctx, store.PushRegistration{Subscription: "sub-1", PushURL: "https://push.example.org/v1/push/sub-1",
		Account: a, Method: KindJMAP, Handle: "ps1"}); err != nil {
		f.Fatal(err)
	}
	s := New(Config{Store: db, Secrets: &fake.Secrets{}, Refresh: &fakeRefresh{store: db}})
	f.Cleanup(s.Close)
	add(apnsPayload("sub-1"))
	add(apnsPayload("sub-2"))
	add([]byte(`{"s":"sub-1","s":"sub-2"}`))
	add([]byte(`{"s":"\u0000"}`))
	add([]byte{0xff, 0xfe})
	return func(t *testing.T, payload []byte) {
		got := s.Received(ctx, payload, time.Second)
		if got.Known != (got.Account == a.ID) || (!got.Known && got.Why != WhyUnknownSubscription) {
			t.Fatalf("%q: %+v", payload, got)
		}
	}
}

// rewriting is a method whose renewal writes its server side again, as Dovecot's METADATA entry
// is written again and a channel joined again: a renewal after a removal puts the server side back.
type rewriting struct {
	mu      sync.Mutex
	entries map[string]bool
	// duringRenew and afterRemove run once, inside the next renewal before it writes and right
	// after the next removal: another process's step falling in between.
	duringRenew, afterRemove func()
}

func (m *rewriting) Kind() string { return "rewriting" }

func (m *rewriting) SetupGuide(context.Context, model.Account) *url.URL { return nil }

func (m *rewriting) Offers(context.Context, model.Account) bool { return true }

func (m *rewriting) Subscribe(context.Context, Setup) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries["entry"] = true
	return "entry", nil
}

func (m *rewriting) Renew(_ context.Context, handle string, _ model.Account, _ time.Time, _ *RelayAccess) (Renewal, error) {
	m.mu.Lock()
	during := m.duringRenew
	m.duringRenew = nil
	m.mu.Unlock()
	if during != nil {
		during()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[handle] = true
	return Kept, nil
}

func (m *rewriting) Remove(_ context.Context, handle string, _ model.Account, _ *RelayAccess) error {
	m.mu.Lock()
	delete(m.entries, handle)
	after := m.afterRemove
	m.afterRemove = nil
	m.mu.Unlock()
	if after != nil {
		after()
	}
	return nil
}

func (m *rewriting) left() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// handedRegistry is what the phone's handover hands over for the rig's account: the relay device,
// one JMAP registration with its keys, under the account id as the Swift engine wrote it (upper
// case), and an address issued and dropped for another account.
func handedRegistry(g *rig, other model.Account) Handed {
	keys, err := relay.GenerateKeys()
	g.must(err)
	return Handed{
		Device: &HandedDevice{ID: "device-1", Secret: "device-secret", Token: []byte{0xAB, 0xCD}},
		Registrations: []HandedRegistration{{
			Account: strings.ToUpper(string(g.account.ID)), Subscription: "sub-1",
			PushURL: g.relay.srv.URL + "/v1/push/sub-1", Method: KindJMAP, Handle: "jmap-1", Keys: keys.Raw(),
		}},
		Issued: []HandedIssued{{
			Account: string(other.ID), Subscription: "sub-2", PushURL: g.relay.srv.URL + "/v1/push/sub-2",
			Method: "worker", Handle: "channel-2", Address: g.relay.srv.URL + "/v1/channels/channel-2",
		}},
		Dropped: []string{string(other.ID)},
	}
}

// importRegistrySeeds are FuzzImportRegistry's seeds, run as unit cases by TestImportRegistrySeeds.
func importRegistrySeeds(_ testing.TB, add func(raw []byte)) {
	add([]byte(`{"device":{"id":"d","secret":"s","token":"qw=="},"registrations":[{"account":"x","subscription":"s","push_url":"https://r.example.org/p","method":"jmap","handle":"h","keys":"AQ=="}]}`))
	add([]byte(`{"issued":[{"account":"x","subscription":"s","push_url":"::","method":"worker","handle":"","address":"http://[::1"}],"dropped":["x",""]}`))
	add([]byte(`{"registrations":[{"account":"","push_url":""}],"device":{}}`))
}

func checkImportRegistry(t *testing.T, raw []byte) {
	var h Handed
	if json.Unmarshal(raw, &h) != nil {
		return
	}
	g, _ := jmapRig(t)
	for i := range h.Registrations {
		if h.Registrations[i].Account == "x" {
			h.Registrations[i].Account = string(g.account.ID)
		}
	}
	if _, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account}); err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
}

// holdRenewals has the mail server hold every renewal from now on until the returned channel is
// closed.
func holdRenewals(server *mailServer) chan struct{} {
	hold := make(chan struct{})
	server.mu.Lock()
	server.renewHold = hold
	server.mu.Unlock()
	return hold
}

// told is what the push broadcast was told, in order.
type told struct {
	mu      sync.Mutex
	changes []StateChange
}

func (r *told) tell(c StateChange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes = append(r.changes, c)
}

// has is whether the account's push was told in this state (and code).
func (r *told) has(account model.AccountID, state State, code string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.changes, StateChange{Account: account, State: state, Code: code})
}

// last is the account's last state told, "" for none.
func (r *told) last(account model.AccountID) StateChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range slices.Backward(r.changes) {
		if c.Account == account {
			return c
		}
	}
	return StateChange{}
}

// listening has the rig's service tell its push changes to the returned record.
func listening(g *rig) *told {
	r := &told{}
	g.service.cfg.Told = r.tell
	return r
}

// waitingForTheTurn is how many wait for push's turn now.
func waitingForTheTurn(t *turn) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiters)
}
