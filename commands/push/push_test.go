// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

var ctx = context.Background()

// stub is the push service as the commands see it: push on for the accounts enabled, an address
// for those issued one, and a failure on demand.
type stub struct {
	mu      sync.Mutex
	token   []byte
	enabled map[model.AccountID]bool
	address map[model.AccountID]*url.URL
	joined  *url.URL
	renewed int
	// deferred and retryAt are what RenewAll answers.
	deferred bool
	retryAt  time.Time
	fail     error
	// pushed is the payloads and budgets Received was given; received what it answers.
	pushed   [][]byte
	budgets  []time.Duration
	received pushsvc.Received
	// shown is what Shown was given.
	shown []shownNote
	// handed is the registries ImportRegistry was given, held the accounts with them, imported
	// what it answers.
	handed   []pushsvc.Handed
	held     []model.Account
	imported pushsvc.Imported
	// included is what SetIncluded was last told (nil: never).
	included *bool
}

// shownNote is one call of Shown.
type shownNote struct {
	payload []byte
	why     pushsvc.Why
	shown   pushsvc.Shown
}

func newStub() *stub {
	return &stub{enabled: map[model.AccountID]bool{}, address: map[model.AccountID]*url.URL{}}
}

func (s *stub) IsEnabled(_ context.Context, a model.AccountID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled[a]
}

func (s *stub) SetupGuide(context.Context, model.Account) *url.URL {
	u, _ := url.Parse("https://example.org/guide")
	return u
}
func (s *stub) Address(_ context.Context, a model.AccountID) *url.URL {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.address[a]
}
func (s *stub) IsAddressActive(context.Context, model.AccountID) bool { return false }
func (s *stub) AddressDropped(context.Context, model.AccountID) bool  { return true }
func (s *stub) SetIncluded(_ context.Context, included bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.included == nil || *s.included != included
	s.included = &included
	return changed, nil
}
func (s *stub) SetDeviceToken(_ context.Context, token []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}
func (s *stub) Enable(_ context.Context, a model.Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.enabled[a.ID] = true
	return nil
}
func (s *stub) Disable(_ context.Context, a model.AccountID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.enabled, a)
	return nil
}
func (s *stub) RenewAll(context.Context) pushsvc.Renewed {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewed++
	return pushsvc.Renewed{Deferred: s.deferred, RetryAt: s.retryAt}
}
func (s *stub) IssueAddress(_ context.Context, a model.Account, join *url.URL) (*url.URL, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joined = join
	u, _ := url.Parse("https://push.example.org/v1/channels/c1/plain")
	s.address[a.ID] = u
	return u, nil
}
func (s *stub) RemoveAddress(_ context.Context, a model.AccountID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.address, a)
	return nil
}

func (s *stub) Received(_ context.Context, payload []byte, budget time.Duration) pushsvc.Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushed, s.budgets = append(s.pushed, payload), append(s.budgets, budget)
	return s.received
}

func (s *stub) Shown(_ context.Context, payload []byte, why pushsvc.Why, shown pushsvc.Shown) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shown = append(s.shown, shownNote{payload, why, shown})
}

func (s *stub) ImportRegistry(_ context.Context, h pushsvc.Handed, held []model.Account) (pushsvc.Imported, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handed, s.held = append(s.handed, h), held
	return s.imported, nil
}

// accounts is the store's accounts as the commands read them.
type accounts []model.Account

func (as accounts) Accounts(context.Context) ([]model.Account, error) { return as, nil }
func (as accounts) Account(_ context.Context, id model.AccountID) (model.Account, error) {
	for _, a := range as {
		if a.ID == id {
			return a, nil
		}
	}
	return model.Account{}, errors.New("no such account")
}

type fixture struct {
	t       *testing.T
	reg     *commands.Registry
	svc     *stub
	account model.Account
}

func newFixture(t *testing.T, offered bool) *fixture {
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	f := &fixture{t: t, reg: commands.NewRegistry(), svc: newStub(), account: a}
	d := Deps{Accounts: accounts{a}}
	if offered {
		d.Push = f.svc
	}
	for _, s := range Commands(d) {
		f.reg.Add(s)
	}
	return f
}

// run is name run as the transport runs it, on the owner's own connection (owned) or another.
func (f *fixture) run(name string, params map[string]string, owned bool) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.reg.Resolve(name, params)
	if err != nil {
		f.t.Fatal(err)
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Owner: owned}, nil)
}

func payload[T any](t *testing.T, r commands.Result) T {
	t.Helper()
	b, err := json.Marshal(r.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func code(err error) string {
	var f *commands.Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

func (f *fixture) every() []struct {
	name   string
	params map[string]string
} {
	id := string(f.account.ID)
	return []struct {
		name   string
		params map[string]string
	}{
		{"push.status", nil}, {"push.token", map[string]string{"token": base64.StdEncoding.EncodeToString([]byte{1, 2})}},
		{"push.enable", map[string]string{"account": id}}, {"push.disable", map[string]string{"account": id}},
		{"push.renew", nil}, {"push.included", map[string]string{"included": "yes"}},
		{"push.address", map[string]string{"account": id}},
		{"push.address_remove", map[string]string{"account": id}},
		{"push.received", map[string]string{"payload": base64.StdEncoding.EncodeToString([]byte(`{"s":"sub-1"}`))}},
		{"push.shown", map[string]string{"payload": base64.StdEncoding.EncodeToString([]byte(`{"s":"sub-1"}`)), "why": "found",
			"shown": "plain"}},
	}
}

// Every push command is the app's: an agent is never offered one, and on any connection but the
// owner's own it is refused, doing nothing.
func TestPushCommandsAreTheOwnersOnly(t *testing.T) {
	f := newFixture(t, true)
	for _, c := range f.every() {
		spec, _ := f.reg.Lookup(c.name)
		if !spec.NotForAgents {
			t.Errorf("%s is offered to agents", c.name)
		}
		if _, err := f.run(c.name, c.params, false); code(err) != protocol.CodeRefused {
			t.Errorf("%s off the owner's connection: %v", c.name, err)
		}
	}
	if f.svc.token != nil || f.svc.renewed != 0 || len(f.svc.enabled) != 0 || len(f.svc.address) != 0 || len(f.svc.pushed) != 0 ||
		len(f.svc.shown) != 0 {
		t.Fatal("a refused command did something")
	}
	for _, c := range f.every() {
		if _, err := f.run(c.name, c.params, true); err != nil {
			t.Errorf("%s on the owner's connection: %v", c.name, err)
		}
	}
}

func TestStatusSaysWhatEachAccountHas(t *testing.T) {
	f := newFixture(t, true)
	if _, err := f.run("push.enable", map[string]string{"account": string(f.account.ID)}, true); err != nil {
		t.Fatal(err)
	}
	r, err := f.run("push.status", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[StatusAnswer](t, r)
	if !got.Offered || len(got.Accounts) != 1 {
		t.Fatalf("status %+v", got)
	}
	a := got.Accounts[0]
	if a.Account != string(f.account.ID) || !a.Enabled || a.Guide != "https://example.org/guide" ||
		a.Address != "" || a.AddressActive || !a.AddressDropped {
		t.Fatalf("account %+v", a)
	}
	r, _ = f.run("push.status", map[string]string{"account": string(f.account.ID)}, true)
	if got := payload[StatusAnswer](t, r); len(got.Accounts) != 1 {
		t.Fatalf("one account's status %+v", got)
	}
}

func TestTokenIsGivenToTheService(t *testing.T) {
	f := newFixture(t, true)
	if _, err := f.run("push.token", map[string]string{"token": base64.StdEncoding.EncodeToString([]byte{0xab, 0xcd})}, true); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.svc.token, []byte{0xab, 0xcd}) {
		t.Fatalf("token %x", f.svc.token)
	}
	for _, bad := range []string{"not base64!", "", base64.StdEncoding.EncodeToString(make([]byte, 1000))} {
		if _, err := f.run("push.token", map[string]string{"token": bad}, true); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The renewal says when an account waiting after a failure may be tried again, in RFC 3339, and
// leaves it out when none waits.
func TestRenewSaysWhenToTryAgain(t *testing.T) {
	f := newFixture(t, true)
	r, err := f.run("push.renew", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := payload[map[string]any](t, r)["retry_at"]; ok {
		t.Fatal("retry_at with none waiting")
	}
	f.svc.retryAt = time.Date(2026, 12, 12, 10, 15, 0, 0, time.UTC)
	r, err = f.run("push.renew", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[map[string]any](t, r)["retry_at"]; got != "2026-12-12T10:15:00Z" {
		t.Fatalf("retry_at %v", got)
	}
}

// The app asks again soon when a renewal could not finish, and only then.
func TestRenewSaysWhetherItWasDeferred(t *testing.T) {
	f := newFixture(t, true)
	for _, deferred := range []bool{true, false} {
		f.svc.deferred = deferred
		r, err := f.run("push.renew", nil, true)
		if got := payload[RenewAnswer](t, r); err != nil || got.Deferred != deferred {
			t.Fatalf("deferred %v: %+v %v", deferred, got, err)
		}
	}
}

func TestEnableAndDisableAnswerTheSwitch(t *testing.T) {
	f := newFixture(t, true)
	id := string(f.account.ID)
	r, err := f.run("push.enable", map[string]string{"account": id}, true)
	if got := payload[SwitchAnswer](t, r); err != nil || got.Account != id || !got.Enabled {
		t.Fatalf("enable %+v %v", got, err)
	}
	r, err = f.run("push.disable", map[string]string{"account": id}, true)
	if got := payload[SwitchAnswer](t, r); err != nil || got.Enabled {
		t.Fatalf("disable %+v %v", got, err)
	}
	if _, err := f.run("push.enable", map[string]string{"account": "nobody"}, true); code(err) != protocol.CodeNotFound {
		t.Fatalf("an unknown account: %v", err)
	}
}

// A failure the app tells apart comes with its code.
func TestEnableFailsWithThePushCode(t *testing.T) {
	f := newFixture(t, true)
	f.svc.fail = pushsvc.ErrNoDeviceToken
	if _, err := f.run("push.enable", map[string]string{"account": string(f.account.ID)}, true); code(err) != pushsvc.CodeNoDeviceToken {
		t.Fatalf("got %v", err)
	}
	f.svc.fail = errors.New("something else")
	if _, err := f.run("push.enable", map[string]string{"account": string(f.account.ID)}, true); err == nil || code(err) != "" {
		t.Fatalf("got %v", err)
	}
}

func TestAddressIsIssuedJoinedAndRemoved(t *testing.T) {
	f := newFixture(t, true)
	id := string(f.account.ID)
	r, err := f.run("push.address", map[string]string{"account": id}, true)
	if got := payload[AddressAnswer](t, r); err != nil || got.Address != "https://push.example.org/v1/channels/c1/plain" || f.svc.joined != nil {
		t.Fatalf("issue %+v %v", got, err)
	}
	join := "https://push.example.org/v1/channels/c2/plain"
	if _, err := f.run("push.address", map[string]string{"account": id, "join": join}, true); err != nil || f.svc.joined.String() != join {
		t.Fatalf("join %v %v", f.svc.joined, err)
	}
	if _, err := f.run("push.address", map[string]string{"account": id, "join": "::not a url"}, true); code(err) != pushsvc.CodeUnknownAddress {
		t.Fatalf("garbage: %v", err)
	}
	if _, err := f.run("push.address_remove", map[string]string{"account": id}, true); err != nil || f.svc.address[f.account.ID] != nil {
		t.Fatalf("remove %v", err)
	}
}

// Without push in this build, the status says so and every other command fails with its code.
func TestWithoutPushNothingIsOffered(t *testing.T) {
	f := newFixture(t, false)
	r, err := f.run("push.status", nil, true)
	if got := payload[StatusAnswer](t, r); err != nil || got.Offered || len(got.Accounts) != 1 {
		t.Fatalf("status %+v %v", got, err)
	}
	for _, c := range f.every()[1:] {
		if _, err := f.run(c.name, c.params, true); code(err) != pushsvc.CodeNotOffered {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// push.included hands the service whether push is included for the owner, yes and no alike.
func TestPushIncludedIsHandedToTheService(t *testing.T) {
	f := newFixture(t, true)
	for _, c := range []struct {
		param string
		want  bool
	}{{"yes", true}, {"no", false}} {
		r, err := f.run("push.included", map[string]string{"included": c.param}, true)
		if err != nil {
			t.Fatal(err)
		}
		if f.svc.included == nil || *f.svc.included != c.want || payload[map[string]bool](t, r)["included"] != c.want {
			t.Fatalf("%s: told %v, answered %v", c.param, f.svc.included, r.Payload)
		}
	}
}

// push.included answers whether the service's kept value changed, so the app renews only then.
func TestPushIncludedAnswersWhetherItChanged(t *testing.T) {
	f := newFixture(t, true)
	for _, c := range []struct {
		param   string
		changed bool
	}{{"yes", true}, {"yes", false}, {"no", true}} {
		r, err := f.run("push.included", map[string]string{"included": c.param}, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[map[string]bool](t, r)["changed"]; got != c.changed {
			t.Fatalf("%s: changed %v, want %v", c.param, got, c.changed)
		}
	}
}
