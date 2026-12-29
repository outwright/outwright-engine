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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/fakes/wait"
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
	// hold, while not nil, holds Enable and Disable until it is closed: push's slot held.
	hold chan struct{}
	// wished is what Want was told, per account.
	wished map[model.AccountID]bool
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
func (s *stub) CoversFolders(context.Context, model.AccountID) bool   { return true }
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

// waitSlot waits while push's slot is held.
func (s *stub) waitSlot() {
	s.mu.Lock()
	hold := s.hold
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
}

func (s *stub) Want(_ context.Context, a model.Account, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wished == nil {
		s.wished = map[model.AccountID]bool{}
	}
	s.wished[a.ID] = on
}

func (s *stub) Enable(_ context.Context, a model.Account) error {
	s.waitSlot()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.enabled[a.ID] = true
	return nil
}
func (s *stub) Disable(_ context.Context, a model.AccountID) error {
	s.waitSlot()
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
	return newFixtureWith(t, offered, func(*Deps) {})
}

func newFixtureWith(t *testing.T, offered bool, shape func(*Deps)) *fixture {
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	f := &fixture{t: t, reg: commands.NewRegistry(), svc: newStub(), account: a}
	d := Deps{Accounts: accounts{a}}
	if offered {
		d.Push = f.svc
	}
	shape(&d)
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

// holdSlot holds push's slot until the returned release is called, or the test ends.
func (f *fixture) holdSlot() (release func()) {
	hold := make(chan struct{})
	f.svc.mu.Lock()
	f.svc.hold = hold
	f.svc.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			f.svc.mu.Lock()
			f.svc.hold = nil
			f.svc.mu.Unlock()
			close(hold)
		})
	}
	f.t.Cleanup(release)
	return release
}

func handedJSON(t *testing.T, account string) []byte {
	t.Helper()
	data, err := json.Marshal(pushsvc.Handed{
		Device: &pushsvc.HandedDevice{ID: "device-1", Secret: "s", Token: []byte{1}},
		Registrations: []pushsvc.HandedRegistration{{Account: account, Subscription: "sub-1",
			PushURL: "https://push.example.org/v1/push/sub-1", Method: "jmap", Handle: "h1", Keys: []byte{1, 2}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The owner's push commands over a stub of the push service: who may run them, what each says,
// and what reaches the service.
func TestPushForTheOwner(t *testing.T) {
	f := newFixtureWith(t, true, func(d *Deps) { d.Budgets = Budgets{Standard: time.Millisecond, Max: 5 * time.Millisecond} })
	id := string(f.account.ID)
	raw := []byte(`{"aps":{"mutable-content":1},"s":"sub-1"}`)
	encoded := base64.StdEncoding.EncodeToString(raw)
	if !t.Run("every push command is the owner's only: an agent is never offered one, and any other connection is refused with nothing done", func(t *testing.T) {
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
	}) {
		return
	}
	if !t.Run("the status says what each account has, and one account's alone when named", func(t *testing.T) {
		if _, err := f.run("push.enable", map[string]string{"account": id}, true); err != nil {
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
		if a.Account != id || !a.Enabled || a.Guide != "https://example.org/guide" || a.Address != "" || a.AddressActive || !a.AddressDropped || !a.Folders {
			t.Fatalf("account %+v", a)
		}
		r, _ = f.run("push.status", map[string]string{"account": id}, true)
		if got := payload[StatusAnswer](t, r); len(got.Accounts) != 1 {
			t.Fatalf("one account's status %+v", got)
		}
	}) {
		return
	}
	if !t.Run("the token is given to the service, and one that is none is refused", func(t *testing.T) {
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
	}) {
		return
	}
	if !t.Run("a renewal says when to try again, in RFC 3339 and only when one waits, and whether it was deferred", func(t *testing.T) {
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
		for _, deferred := range []bool{true, false} {
			f.svc.deferred = deferred
			r, err := f.run("push.renew", nil, true)
			if got := payload[RenewAnswer](t, r); err != nil || got.Deferred != deferred {
				t.Fatalf("deferred %v: %+v %v", deferred, got, err)
			}
		}
	}) {
		return
	}
	if !t.Run("enable and disable answer the switch, wait or not, and an unknown account is not found", func(t *testing.T) {
		r, err := f.run("push.disable", map[string]string{"account": id}, true)
		if got := payload[SwitchAnswer](t, r); err != nil || got.Enabled {
			t.Fatalf("disable %+v %v", got, err)
		}
		r, err = f.run("push.enable", map[string]string{"account": id, "wait": protocol.BoolYes}, true)
		if got := payload[SwitchAnswer](t, r); err != nil || got.Account != id || !got.Enabled || !f.svc.IsEnabled(ctx, f.account.ID) {
			t.Fatalf("enable %+v %v", got, err)
		}
		f.svc.mu.Lock()
		kept := len(f.svc.wished)
		f.svc.mu.Unlock()
		if kept != 0 {
			t.Fatalf("a wish kept by a switch that waited")
		}
		release := f.holdSlot()
		defer release()
		for _, on := range []bool{true, false} {
			name := map[bool]string{true: "push.enable", false: "push.disable"}[on]
			var r commands.Result
			var err error
			wait.Returns(t, name+" answered while push's slot is held", func() {
				r, err = f.run(name, map[string]string{"account": id, "wait": protocol.BoolNo}, true)
			})
			if got := payload[SwitchAnswer](t, r); err != nil || got.Account != id || got.Enabled != on {
				t.Fatalf("%s %+v %v", name, got, err)
			}
			f.svc.mu.Lock()
			wished, ok := f.svc.wished[f.account.ID]
			f.svc.mu.Unlock()
			if !ok || wished != on {
				t.Fatalf("%s: the wish kept %v %v", name, wished, ok)
			}
		}
		release()
		if _, err := f.run("push.enable", map[string]string{"account": "nobody"}, true); code(err) != protocol.CodeNotFound {
			t.Fatalf("an unknown account: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a failure the app tells apart comes with its code", func(t *testing.T) {
		f.svc.fail = pushsvc.ErrNoDeviceToken
		if _, err := f.run("push.enable", map[string]string{"account": id}, true); code(err) != pushsvc.CodeNoDeviceToken {
			t.Fatalf("got %v", err)
		}
		f.svc.fail = errors.New("something else")
		if _, err := f.run("push.enable", map[string]string{"account": id}, true); err == nil || code(err) != "" {
			t.Fatalf("got %v", err)
		}
		f.svc.fail = nil
	}) {
		return
	}
	if !t.Run("an address is issued, joined and removed, and one that is none is refused", func(t *testing.T) {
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
	}) {
		return
	}
	if !t.Run("included is handed to the service, yes and no, and answers whether it changed", func(t *testing.T) {
		for _, c := range []struct {
			param   string
			want    bool
			changed bool
		}{{"yes", true, true}, {"yes", true, false}, {"no", false, true}} {
			r, err := f.run("push.included", map[string]string{"included": c.param}, true)
			if err != nil {
				t.Fatal(err)
			}
			answer := payload[map[string]bool](t, r)
			if f.svc.included == nil || *f.svc.included != c.want || answer["included"] != c.want || answer["changed"] != c.changed {
				t.Fatalf("%s: told %v, answered %v", c.param, f.svc.included, r.Payload)
			}
		}
	}) {
		return
	}
	if !t.Run("a push shown is given to the service, and what is none of ours is refused or noted nowhere", func(t *testing.T) {
		if _, err := f.run("push.shown", map[string]string{"payload": encoded, "why": "found", "shown": "details"}, true); err != nil {
			t.Fatal(err)
		}
		if len(f.svc.shown) != 1 || string(f.svc.shown[0].payload) != string(raw) || f.svc.shown[0].why != pushsvc.WhyFound ||
			f.svc.shown[0].shown != pushsvc.ShownDetails {
			t.Fatalf("given %+v", f.svc.shown)
		}
		for _, params := range []map[string]string{
			{"payload": encoded, "why": "Hello World", "shown": "plain"},
			{"payload": encoded, "why": "found", "shown": "anna@example.org"},
		} {
			if _, _, err := f.reg.Resolve("push.shown", params); err == nil {
				t.Errorf("%v resolved", params)
			}
		}
		if _, err := f.run("push.shown", map[string]string{"payload": "not base64!", "why": "found", "shown": "plain"}, true); err != nil {
			t.Fatal(err)
		}
		if len(f.svc.shown) != 1 {
			t.Fatalf("noted %+v", f.svc.shown)
		}
	}) {
		return
	}
	if !t.Run("a push received answers the account, why and the notices, with the budget the service is given", func(t *testing.T) {
		plain := model.MessageRow{ID: 7, Account: f.account.ID, From: model.Address{Name: "Bo", Email: "bo@example.org"},
			Subject: "Hej", InboxClass: model.InboxFocused}
		sealed := model.MessageRow{ID: 8, Account: f.account.ID, From: model.Address{Email: "eva@example.org"}, Subject: "secret",
			IsProtected: true, InboxClass: model.InboxOther}
		f.svc.received = pushsvc.Received{Account: f.account.ID, Known: true, Why: pushsvc.WhyFound, Mail: []model.MessageRow{plain, sealed}}
		r, err := f.run("push.received", map[string]string{"payload": encoded, "budget_ms": "3"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.svc.pushed) != 1 || string(f.svc.pushed[0]) != string(raw) || f.svc.budgets[0] != 3*time.Millisecond {
			t.Fatalf("given %q %v", f.svc.pushed, f.svc.budgets)
		}
		got := payload[ReceivedAnswer](t, r)
		if got.Account != id || !got.Known || got.Why != "found" || len(got.Notices) != 2 {
			t.Fatalf("answer %+v", got)
		}
		if n := got.Notices[0]; n.Message != plain.ID.Wire() || n.Subject != "Hej" || n.From.Email != "bo@example.org" || !n.Focused {
			t.Fatalf("notice %+v", n)
		}
		if n := got.Notices[1]; n.Subject != "" || !n.Protected || n.Focused {
			t.Fatalf("a protected notice %+v", n)
		}
	}) {
		return
	}
	if !t.Run("the budget is the standard one when not given, never more than the most, and none at all is refused", func(t *testing.T) {
		f.svc.pushed, f.svc.budgets = nil, nil
		for _, params := range []map[string]string{{"payload": encoded}, {"payload": encoded, "budget_ms": "600000"}} {
			if _, err := f.run("push.received", params, true); err != nil {
				t.Fatal(err)
			}
		}
		if f.svc.budgets[0] != time.Millisecond || f.svc.budgets[1] != 5*time.Millisecond {
			t.Fatalf("budgets %v", f.svc.budgets)
		}
		for _, bad := range []string{"-5", "0"} {
			if _, err := f.run("push.received", map[string]string{"payload": encoded, "budget_ms": bad}, true); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%q: %v", bad, err)
			}
		}
	}) {
		return
	}
	if !t.Run("an unknown subscription is an answer, never a failure, and a payload that is none is no subscription's", func(t *testing.T) {
		f.svc.pushed = nil
		f.svc.received = pushsvc.Received{Why: pushsvc.WhyUnknownSubscription}
		r, err := f.run("push.received", map[string]string{"payload": base64.StdEncoding.EncodeToString([]byte(`{"s":"gone"}`))}, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[ReceivedAnswer](t, r); got.Known || got.Account != "" || got.Why != "unknownSubscription" || got.Notices == nil {
			t.Fatalf("answer %+v", got)
		}
		for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 10_000)))} {
			r, err := f.run("push.received", map[string]string{"payload": bad}, true)
			if got := payload[ReceivedAnswer](t, r); err != nil || got.Known || got.Why != "unknownSubscription" {
				t.Fatalf("%.20q: %+v %v", bad, got, err)
			}
		}
		if len(f.svc.pushed) != 1 {
			t.Fatalf("the service was given %d payloads", len(f.svc.pushed))
		}
	}) {
		return
	}
	if !t.Run("the registry is imported on the owner's own connection only, whole or as an upload, and what is no registry keeps nothing", func(t *testing.T) {
		ts := transfer.New()
		reg := commands.NewRegistry()
		for _, s := range append(Commands(Deps{Push: f.svc, Accounts: accounts{f.account}, Transfers: ts}), transfer.Commands(ts)...) {
			reg.Add(s)
		}
		f.reg = reg
		data := handedJSON(t, id)
		f.svc.imported = pushsvc.Imported{Registrations: 1}
		res, err := f.run("push.import_registry", map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[pushsvc.Imported](t, res); got.Registrations != 1 {
			t.Fatalf("answered %+v", got)
		}
		if len(f.svc.handed) != 1 || len(f.svc.handed[0].Registrations) != 1 || f.svc.handed[0].Registrations[0].Handle != "h1" || f.svc.handed[0].Device == nil {
			t.Fatalf("handed %+v", f.svc.handed)
		}
		if len(f.svc.held) != 1 || f.svc.held[0].ID != f.account.ID {
			t.Fatalf("held %+v", f.svc.held)
		}
		started, err := f.run("transfer.upload", map[string]string{"size": strconv.Itoa(len(data)), "data": base64.StdEncoding.EncodeToString(data)}, true)
		if err != nil {
			t.Fatal(err)
		}
		token := payload[transfer.UploadAnswer](t, started).Upload
		spec, resolved, err := f.reg.Resolve("push.import_registry", map[string]string{"upload": token})
		if err != nil {
			t.Fatal(err)
		}
		// Off the owner's connection the upload is not even taken.
		if _, err := spec.Prepare(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeRefused {
			t.Fatalf("prepared off the owner's connection: %v", err)
		}
		prepared, err := spec.Prepare(ctx, commands.Request{Params: resolved, Owner: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true, Prepared: prepared}, nil); err != nil {
			t.Fatal(err)
		}
		if len(f.svc.handed) != 2 {
			t.Fatalf("handed %+v", f.svc.handed)
		}
		if _, err := f.run("push.import_registry", map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, false); code(err) != protocol.CodeRefused {
			t.Fatalf("on another connection: %v", err)
		}
		for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte("not json"))} {
			if _, err := f.run("push.import_registry", map[string]string{"data": bad}, true); code(err) != protocol.CodeResolveFailed {
				t.Fatalf("%q: %v", bad, err)
			}
		}
		if len(f.svc.handed) != 2 {
			t.Fatalf("handed %+v", f.svc.handed)
		}
	}) {
		return
	}
	t.Run("without push in this build the status says so and every other command fails with its code", func(t *testing.T) {
		g := newFixture(t, false)
		r, err := g.run("push.status", nil, true)
		if got := payload[StatusAnswer](t, r); err != nil || got.Offered || len(got.Accounts) != 1 {
			t.Fatalf("status %+v %v", got, err)
		}
		for _, c := range g.every()[1:] {
			if _, err := g.run(c.name, c.params, true); code(err) != pushsvc.CodeNotOffered {
				t.Errorf("%s: %v", c.name, err)
			}
		}
		if _, err := g.run("push.import_registry", map[string]string{"data": base64.StdEncoding.EncodeToString(handedJSON(t, id))}, true); code(err) != pushsvc.CodeNotOffered {
			t.Errorf("import: %v", err)
		}
	})
}
