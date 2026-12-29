// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/store"
)

var ctx = context.Background()

// testToken stands for the app's proof the fake relay takes, and the rig's client sends.
const testToken = "test-1.abcdefghijklmnopqrstuvwxyz012345"

// fakeRelay is the relay's API in memory: devices with their tokens, up to ten
// subscriptions a device, bodies held for a subscription not yet active, and refusals on demand.
type fakeRelay struct {
	srv  *httptest.Server
	mu   sync.Mutex
	next int
	// devices is id → its device.
	devices map[string]*relayDevice
	// registrations counts the devices registered; asks, the subscriptions asked for, refused
	// ones too.
	registrations, asks int
	subs                map[string]*relaySub
	held                map[string][]byte
	// refusals answers the next n requests with its status, then the next.
	refusals []refusal
	// refused answers every request to method and path with its status (0: none).
	refused  map[string]refusal
	requests int
	// appToken is the proof of the app every request must carry.
	appToken string
	// changes counts what a poll for a pending body could find new (a body held, refusals queued);
	// polled is changes at the last such poll, and polls the waits for the next change.
	changes, polled int
	polls           []chan time.Time
}

// pollAfter is the pause before the service polls again: over at once when something changed since
// its last poll, or refusals are queued, else at the next change.
func (r *fakeRelay) pollAfter() <-chan time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(chan time.Time, 1)
	if r.changes != r.polled || len(r.refusals) > 0 {
		next <- time.Time{}
		return next
	}
	r.polls = append(r.polls, next)
	return next
}

// pollWaiting is whether the service asked for a pending body and waits to ask again.
func (r *fakeRelay) pollWaiting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.polls) > 0
}

// changed ends the pauses before the polls; under r.mu.
func (r *fakeRelay) changed() {
	r.changes++
	for _, next := range r.polls {
		next <- time.Time{}
	}
	r.polls = nil
}

type relayDevice struct {
	secret, token string
}

type relaySub struct {
	device    string
	active    bool
	delivered int
}

type refusal struct {
	status int
	body   string
	// once: the refusal answers one request, then goes.
	once bool
}

func startRelay(t testing.TB) *fakeRelay {
	t.Helper()
	r := &fakeRelay{devices: map[string]*relayDevice{}, subs: map[string]*relaySub{}, held: map[string][]byte{},
		refused: map[string]refusal{}, appToken: testToken}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRelay) base() *url.URL {
	u, _ := url.Parse(r.srv.URL + "/v1")
	return u
}

func (r *fakeRelay) client() *relay.Client {
	c := *r.srv.Client()
	c.Transport = proving{c.Transport}
	return &relay.Client{Base: r.base(), HTTP: &c}
}

// proving sends testToken as the closed build's transport sends the app's proof.
type proving struct{ base http.RoundTripper }

func (p proving) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "DPoP "+testToken)
	return p.base.RoundTrip(req)
}

func (r *fakeRelay) id() string {
	r.next++
	return fmt.Sprintf("id%d", r.next)
}

// takes makes token the one proof of the app the relay takes.
func (r *fakeRelay) takes(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.appToken = token
}

// deviceIDs are the registered devices' ids, sorted.
func (r *fakeRelay) deviceIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.devices))
}

// refuseNext answers the next n requests with status and body.
func (r *fakeRelay) refuseNext(n, status int, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for range n {
		r.refusals = append(r.refusals, refusal{status: status, body: body})
	}
	r.changed()
}

func (r *fakeRelay) refusalsLeft() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.refusals)
}

// refuse answers every method request to path with status (0 stops).
func (r *fakeRelay) refuse(method, path string, status int, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if status == 0 {
		delete(r.refused, method+" "+path)
		return
	}
	r.refused[method+" "+path] = refusal{status: status, body: body}
}

// refuseOnce answers the next method request to path with status, then answers as usual.
func (r *fakeRelay) refuseOnce(method, path string, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused[method+" "+path] = refusal{status: status, once: true}
}

// forgetDevices drops every device and its subscriptions, as the relay does when APNs refuses a
// token (or a restored relay lacks them).
func (r *fakeRelay) forgetDevices() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.devices, r.subs, r.held = map[string]*relayDevice{}, map[string]*relaySub{}, map[string][]byte{}
}

func (r *fakeRelay) forgetSubscription(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs, id)
	delete(r.held, id)
}

func (r *fakeRelay) subscriptions() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for id, s := range r.subs {
		out[id] = s.active
	}
	return out
}

func (r *fakeRelay) tokens() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, d := range r.devices {
		out = append(out, d.token)
	}
	return out
}

func (r *fakeRelay) registered() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registrations
}

func (r *fakeRelay) subscriptionsAsked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asks
}

func (r *fakeRelay) requestCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests
}

func (r *fakeRelay) heldFor(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.held[id]
	return ok
}

func (r *fakeRelay) delivered(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.subs[id]; ok {
		return s.delivered
	}
	return 0
}

// post is a mail server's push to a subscription's address: held while it is not active.
func (r *fakeRelay) post(pushURL string, body []byte) error {
	resp, err := r.srv.Client().Post(pushURL, "application/octet-stream", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		return fmt.Errorf("push answered %d", resp.StatusCode)
	}
	return nil
}

func (r *fakeRelay) serve(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	r.mu.Lock()
	defer r.mu.Unlock()
	path := strings.TrimPrefix(req.URL.Path, "/v1/")
	parts := strings.Split(path, "/")
	reply := func(status int, v any) {
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	if parts[0] == "push" && len(parts) == 2 && req.Method == "POST" {
		s, ok := r.subs[parts[1]]
		switch {
		case !ok:
			reply(404, nil)
		case s.active:
			s.delivered++
			reply(201, nil)
		default:
			r.held[parts[1]] = body
			r.changed()
			reply(201, nil)
		}
		return
	}
	r.requests++
	if req.Method == "POST" && path == "subscriptions" {
		r.asks++
	}
	if len(r.refusals) > 0 {
		f := r.refusals[0]
		r.refusals = r.refusals[1:]
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	if f, ok := r.refused[req.Method+" "+path]; ok {
		if f.once {
			delete(r.refused, req.Method+" "+path)
		}
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	if req.Header.Get("Authorization") != "DPoP "+r.appToken {
		w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
		reply(401, map[string]string{"error": "invalid_token"})
		return
	}
	device := ""
	if auth := req.Header.Get("X-Device-Secret"); auth != "" {
		for id, d := range r.devices {
			if auth == d.secret {
				device = id
			}
		}
		if device == "" {
			reply(401, nil)
			return
		}
	}
	owned := func(id string) bool {
		s, ok := r.subs[id]
		return ok && s.device == device
	}
	switch {
	case req.Method == "POST" && path == "devices":
		var in struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(body, &in)
		id, secret := r.id(), "s"+r.id()
		r.devices[id] = &relayDevice{secret: secret, token: in.Token}
		r.registrations++
		reply(201, map[string]string{"deviceId": id, "deviceSecret": secret})
	case req.Method == "PUT" && len(parts) == 3 && parts[0] == "devices" && parts[2] == "token" && parts[1] == device:
		var in struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(body, &in)
		r.devices[device].token = in.Token
		reply(204, nil)
	case req.Method == "DELETE" && len(parts) == 2 && parts[0] == "devices" && parts[1] == device:
		delete(r.devices, device)
		reply(204, nil)
	case req.Method == "POST" && path == "subscriptions" && device != "":
		n := 0
		for _, s := range r.subs {
			if s.device == device {
				n++
			}
		}
		if n >= 10 {
			reply(409, map[string]string{"error": "limit"})
			return
		}
		id := r.id()
		r.subs[id] = &relaySub{device: device}
		reply(201, map[string]string{"subscriptionId": id, "pushURL": r.srv.URL + "/v1/push/" + id})
	case req.Method == "GET" && len(parts) == 3 && parts[0] == "subscriptions" && parts[2] == "pending" && owned(parts[1]):
		r.polled = r.changes
		b, ok := r.held[parts[1]]
		if !ok {
			reply(204, nil)
			return
		}
		reply(200, map[string]string{"body": base64.StdEncoding.EncodeToString(b)})
	case req.Method == "POST" && len(parts) == 3 && parts[2] == "activate" && owned(parts[1]):
		delete(r.held, parts[1])
		r.subs[parts[1]].active = true
		reply(204, nil)
	case req.Method == "DELETE" && len(parts) == 2 && parts[0] == "subscriptions" && owned(parts[1]):
		delete(r.subs, parts[1])
		delete(r.held, parts[1])
		reply(204, nil)
	default:
		reply(404, nil)
	}
}

// mailServer is a push method standing in for a mail server that pushes like JMAP: Subscribe makes
// a server-side subscription to the relay address, which proves itself by a verification the
// server posts there (unless verify is off), and keeps a secret; Renew moves its expiry on.
type mailServer struct {
	relay *fakeRelay
	mu    sync.Mutex
	next  int
	subs  map[string]*serverSub
	// verify is whether the server posts its verification to a new subscription.
	verify bool
	// down makes the server unreachable: Subscribe fails passing, Renew is unknown.
	down error
	// refusedFor are the accounts the server refuses push to (their password gone).
	refusedFor map[model.AccountID]bool
	offers     bool
	// renewHold, when not nil, holds a renewal until it is closed or its context ends.
	renewHold chan struct{}
	// renewing counts the renewals that started, held ones too.
	renewing int
	// onSubscribe, when set, runs as a subscription is made (before it proves itself).
	onSubscribe func()
}

type serverSub struct {
	url      string
	verified bool
	expires  time.Time
	account  model.AccountID
}

func newMailServer(r *fakeRelay) *mailServer {
	return &mailServer{relay: r, subs: map[string]*serverSub{}, verify: true, refusedFor: map[model.AccountID]bool{}, offers: true}
}

func (m *mailServer) Kind() string                                       { return KindJMAP }
func (m *mailServer) SetupGuide(context.Context, model.Account) *url.URL { return nil }
func (m *mailServer) Offers(_ context.Context, a model.Account) bool     { return m.offers }
func (m *mailServer) setDown(err error)                                  { m.mu.Lock(); m.down = err; m.mu.Unlock() }
func (m *mailServer) refuse(a model.AccountID)                           { m.mu.Lock(); m.refusedFor[a] = true; m.mu.Unlock() }
func (m *mailServer) setVerify(on bool)                                  { m.mu.Lock(); m.verify = on; m.mu.Unlock() }
func (m *mailServer) forget(handle string)                               { m.mu.Lock(); delete(m.subs, handle); m.mu.Unlock() }

func (m *mailServer) renewals() int { m.mu.Lock(); defer m.mu.Unlock(); return m.renewing }

func (m *mailServer) subscriptions() map[string]serverSub {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]serverSub{}
	for h, s := range m.subs {
		out[h] = *s
	}
	return out
}

func (m *mailServer) Subscribe(ctx context.Context, s Setup) (string, error) {
	m.mu.Lock()
	if m.down != nil {
		m.mu.Unlock()
		return "", m.down
	}
	if m.refusedFor[s.Account.ID] {
		m.mu.Unlock()
		return "", ErrJMAP
	}
	if hook := m.onSubscribe; hook != nil {
		m.mu.Unlock()
		hook()
		m.mu.Lock()
	}
	m.next++
	handle := fmt.Sprintf("jmap%d", m.next)
	code := "verify-" + handle
	m.subs[handle] = &serverSub{url: s.Subscription.PushURL.String(), expires: s.Until, account: s.Account.ID}
	verify := m.verify
	m.mu.Unlock()
	undo := func() { m.forget(handle) }
	keys, err := relay.GenerateKeys()
	if err != nil {
		undo()
		return "", err
	}
	if err := s.KeepSecret(keys.Raw()); err != nil {
		undo()
		return "", err
	}
	if verify {
		if err := m.relay.post(s.Subscription.PushURL.String(), []byte(code)); err != nil {
			undo()
			return "", err
		}
	}
	got, err := s.AwaitHeld(ctx, func(body []byte) (string, bool) { return string(body), string(body) == code })
	if err != nil || got != code {
		undo()
		if err == nil {
			err = ErrNotSetUp
		}
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if sub, ok := m.subs[handle]; ok {
		sub.verified = true
	}
	return handle, nil
}

// sendVerification posts the server's verification of one of its subscriptions, late.
func (m *mailServer) sendVerification(handle string) error {
	m.mu.Lock()
	s, ok := m.subs[handle]
	m.mu.Unlock()
	if !ok {
		return errors.New("no such subscription")
	}
	return m.relay.post(s.url, []byte("verify-"+handle))
}

func (m *mailServer) Renew(ctx context.Context, handle string, a model.Account, until time.Time, _ *RelayAccess) (Renewal, error) {
	m.mu.Lock()
	hold := m.renewHold
	m.renewing++
	m.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return Unknown, nil
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down != nil || m.refusedFor[a.ID] {
		return Unknown, nil
	}
	s, ok := m.subs[handle]
	if !ok {
		return Gone, nil
	}
	s.expires = until
	return Kept, nil
}

func (m *mailServer) Remove(_ context.Context, handle string, a model.Account, _ *RelayAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down != nil {
		return m.down
	}
	if m.refusedFor[a.ID] {
		return ErrJMAP
	}
	delete(m.subs, handle)
	return nil
}

// clock is a test's time, moved by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
	// late, when not zero, is how far behind the next reading is: a reader that read the time
	// before another one claimed.
	late time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.late != 0 {
		at := c.now.Add(-c.late)
		c.late = 0
		return at
	}
	return c.now
}

// readsLate makes the next reading of the clock the given time behind.
func (c *clock) readsLate(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.late = d
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// rig is a push service over a fake relay, a store and a secret store, with methods.
type rig struct {
	t       testing.TB
	relay   *fakeRelay
	store   *store.Store
	storeAt string
	secrets *fake.Secrets
	clock   *clock
	methods []Method
	timing  Timing
	// refresh is what a push's refresh runs on; nil is none.
	refresh Refresher
	// journal is where pushes' notes go; nil is none.
	journal Journal
	// log is where the service logs; nil is nowhere.
	log     *slog.Logger
	service *Service
	// base is the service the rig was made with; clean puts it back after a step used another.
	base    *Service
	account model.Account
	// faults is the service's Reporter and told the faults it told, in order.
	faultsMu sync.Mutex
	told     []string
	// windows are the verification windows begun and not yet run out.
	windowsMu sync.Mutex
	windows   []chan time.Time
}

// fastTiming backs off at once on a 429; the verification's own waits are the rig's (after).
func fastTiming() Timing {
	return Timing{Poll: wait.Limit, VerifyWithin: wait.Limit, Backoffs: []time.Duration{0, 0, 0}}
}

// after is the service's verification waits: a poll's pause ends when the relay has news, a
// window only when the test runs it out (expire).
func (g *rig) after(k verifyWait, _ time.Duration) <-chan time.Time {
	if k == waitPoll {
		return g.relay.pollAfter()
	}
	window := make(chan time.Time, 1)
	g.windowsMu.Lock()
	defer g.windowsMu.Unlock()
	g.windows = append(g.windows, window)
	return window
}

// expire runs out every verification window begun, once one has.
func (g *rig) expire(t testing.TB) {
	t.Helper()
	var windows []chan time.Time
	wait.Until(t, "a verification window", func() bool {
		g.windowsMu.Lock()
		defer g.windowsMu.Unlock()
		windows, g.windows = g.windows, nil
		return len(windows) > 0
	})
	for _, w := range windows {
		w <- time.Time{}
	}
}

var (
	migrated     []byte
	migratedOnce sync.Once
)

// openStore is a store of the test's own: a copy of one migrated once, which opens in a few
// milliseconds where migrating a new one takes fifty.
func openStore(t testing.TB) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	migratedOnce.Do(func() {
		template := filepath.Join(t.TempDir(), "template.db")
		first, err := store.Open(template)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
		_ = first.Close()
		migrated, err = os.ReadFile(template)
		if err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(path, migrated, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func newRig(t testing.TB, methods func(*fakeRelay) []Method, timing ...Timing) *rig {
	t.Helper()
	r := startRelay(t)
	db, path := openStore(t)
	g := &rig{t: t, relay: r, store: db, storeAt: path, secrets: &fake.Secrets{},
		clock: &clock{now: time.Unix(1_800_000_000, 0)}, methods: methods(r), timing: fastTiming()}
	if len(timing) > 0 {
		g.timing = timing[0]
	}
	g.account = g.another()
	g.service = g.relaunched()
	g.base = g.service
	return g
}

// resetter is a fake the rig puts back as it was between a scenario's steps.
type resetter interface{ reset() }

// reset forgets the relay's subscriptions, bodies held and refusals; its devices stay.
func (r *fakeRelay) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusals, r.refused, r.appToken = nil, map[string]refusal{}, testToken
	r.subs, r.held = map[string]*relaySub{}, map[string][]byte{}
	r.polls = nil
}

// reset is the mail server with no subscription, nothing refused, down or held.
func (m *mailServer) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs, m.verify, m.down, m.refusedFor, m.offers = map[string]*serverSub{}, true, nil, map[model.AccountID]bool{}, true
	m.renewHold, m.onSubscribe = nil, nil
}

// forgetWindows drops the verification windows of enables that finished, so the next expire runs
// out the window of the enable it waits for.
func (g *rig) forgetWindows() {
	g.windowsMu.Lock()
	defer g.windowsMu.Unlock()
	g.windows = nil
}

// clean is the rig as a step of a scenario begins: the base service, push off for every account,
// no fake failing, and an account of its own.
func (g *rig) clean(t testing.TB) {
	t.Helper()
	g.service = g.base
	g.service.cfg.Told = nil
	g.service.cfg.Fault = g.reporter()
	g.faultsTold()
	g.secrets.Err = nil
	regs, err := g.store.PushRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regs {
		_ = g.service.Disable(ctx, r.Account.ID)
		// a Disable the relay or the mail server could not answer leaves its registration
		g.must(g.store.RemovePushRegistration(ctx, r.Subscription))
	}
	g.relay.reset()
	g.forgetWindows()
	for _, m := range g.methods {
		if r, ok := m.(resetter); ok {
			r.reset()
		}
	}
	all, err := g.store.Accounts(ctx)
	g.must(err)
	for _, a := range all {
		g.must(g.store.RemoveAccount(ctx, a.ID))
	}
	g.account = g.another()
}

// relaunched is another service over the same relay, store and secret store: the app after a
// relaunch, before APNs has handed it this launch's token. It is closed when the test ends, before
// the store, as the engine closes it: what it runs in the background ends first.
func (g *rig) relaunched() *Service {
	s := New(Config{Relay: g.relay.client(), Store: g.store, Secrets: g.secrets,
		Environment: relay.Development, Methods: g.methods, Timing: g.timing, Now: g.clock.Now, Refresh: g.refresh, Journal: g.journal,
		Log: g.log, Fault: g.reporter(), after: g.after})
	g.t.Cleanup(s.Close)
	return s
}

// reporter is a Reporter on the rig's clock that keeps what it tells (faultsTold).
func (g *rig) reporter() *fault.Reporter {
	return fault.New(fault.Config{Now: g.clock.Now, Told: func(kind, _ string) bool {
		g.faultsMu.Lock()
		defer g.faultsMu.Unlock()
		g.told = append(g.told, kind)
		return true
	}})
}

// faultsTold is the kinds of the faults told since the last call, in order.
func (g *rig) faultsTold() []string {
	g.faultsMu.Lock()
	defer g.faultsMu.Unlock()
	kinds := g.told
	g.told = nil
	return kinds
}

// another is another account on the same servers, in the store.
func (g *rig) another() model.Account {
	g.t.Helper()
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	if err := g.store.SaveAccount(ctx, a); err != nil {
		g.t.Fatal(err)
	}
	return a
}

func (g *rig) must(err error) {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
}

// include tells the service whether push is included, as push.included does.
func (g *rig) include(included bool) {
	g.t.Helper()
	if _, err := g.service.SetIncluded(ctx, included); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) registration(a model.AccountID) store.PushRegistration {
	g.t.Helper()
	regs, err := g.store.PushRegistrationsOf(ctx, a)
	if err != nil || len(regs) != 1 {
		g.t.Fatalf("registrations of %s: %+v %v", a, regs, err)
	}
	return regs[0]
}

func (g *rig) registrations() []store.PushRegistration {
	g.t.Helper()
	regs, err := g.store.PushRegistrations(ctx)
	g.must(err)
	return regs
}
