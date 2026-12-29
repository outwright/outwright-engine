// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/store"
)

// quick is Argon2 at a cost a test seals in milliseconds.
var quick = adapter.Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 3}

const cloud model.ProviderID = "cloud"

// cloudProvider is an OAuth provider registered under a client id of its own; "" is none.
type cloudProvider struct{ clientID string }

func (cloudProvider) ID() model.ProviderID              { return cloud }
func (cloudProvider) Tokens() accounts.TokenSource      { return nil }
func (p cloudProvider) OAuth() oauth.Client             { return oauth.Client{ClientID: p.clientID} }
func (cloudProvider) Scopes(accounts.Resource) []string { return nil }
func (cloudProvider) Servers() accounts.Servers         { return accounts.Servers{} }
func providers(withCloud bool, clientID string) *accounts.Registry {
	r := accounts.NewRegistry(accounts.Standard{})
	if withCloud {
		r.Register(cloudProvider{clientID: clientID})
	}
	return r
}

var (
	migrated     []byte
	migratedOnce sync.Once
)

// openStore is a store of the test's own: a copy of one migrated once, which opens in a few
// milliseconds where migrating a new one takes fifty.
func openStore(t testing.TB) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	migratedOnce.Do(func() {
		template := filepath.Join(t.TempDir(), "template.db")
		first, err := store.Open(template)
		if err != nil {
			t.Fatal(err)
		}
		_ = first.Close()
		if migrated, err = os.ReadFile(template); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(path, migrated, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// setupAccount is an account on the owner's own server, signed in with a password, unless
// auth and provider say otherwise.
func setupAccount(email string, auth model.Auth, provider model.ProviderID) model.Account {
	a := model.NewAccount(model.NewAccountID(), email,
		model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.DisplayName = "Owner"
	a.ColorIndex = 2
	a.Signature = "-- \nOwner"
	a.SortOrder = 1
	a.CalDAV = "https://dav.example.org/"
	a.Auth = auth
	a.Provider = provider
	return a
}

func passwordAccount(email string) model.Account {
	return setupAccount(email, model.AuthPassword, model.Standard)
}

func mustSave(t testing.TB, s AccountStore, a model.Account) {
	t.Helper()
	if err := s.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func mustSet(t testing.TB, s interface {
	Set(string, model.Secret) error
}, key, value string) {
	t.Helper()
	if err := s.Set(key, model.NewSecret(value)); err != nil {
		t.Fatal(err)
	}
}

// secretOf is the value under key, "" for none: an account's password or refresh token as kept,
// whatever servers it is bound to (TestSetupTransferCarriesTheBinding tests the binding).
func secretOf(t testing.TB, s *fake.Secrets, key string) string {
	t.Helper()
	v, _, err := s.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var bound struct {
		Secret string `json:"secret"`
	}
	if strings.HasPrefix(v.Reveal(), "{") && json.Unmarshal([]byte(v.Reveal()), &bound) == nil && bound.Secret != "" {
		return bound.Secret
	}
	return v.Reveal()
}

func accountsOf(t testing.TB, s AccountStore) []model.Account {
	t.Helper()
	all, err := s.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func emails(all []model.Account) []string {
	out := []string{}
	for _, a := range all {
		out = append(out, a.Email)
	}
	return out
}

func accountItem(label string) Item { return Item{Kind: ItemAccount, Label: label} }

func calendarItem(label string) Item { return Item{Kind: ItemCalendar, Label: label} }

// refusingSecrets refuses to keep anything under one key, as a secret store that fails would.
type refusingSecrets struct {
	*fake.Secrets
	refused string
}

func (r refusingSecrets) Set(key string, v model.Secret) error {
	if key == r.refused {
		return errors.New("refused")
	}
	return r.Secrets.Set(key, v)
}

// keepingStore cannot remove an account.
type keepingStore struct{ *store.Store }

func (keepingStore) RemoveAccount(context.Context, model.AccountID) error {
	return errors.New("kept")
}

// switches is the Notifications switch per account in memory; err fails every set.
type switches struct {
	mu  sync.Mutex
	on  map[model.AccountID]bool
	err error
}

func (s *switches) Notifies(_ context.Context, id model.AccountID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[id], nil
}

func (s *switches) SetNotifies(_ context.Context, id model.AccountID, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if s.on == nil {
		s.on = map[model.AccountID]bool{}
	}
	s.on[id] = on
	return nil
}

// device is one device's store and secret store, with the open parts over them.
type device struct {
	store         *store.Store
	secrets       *fake.Secrets
	notifications *switches
}

func newDevice(t testing.TB) *device {
	return &device{store: openStore(t), secrets: &fake.Secrets{}, notifications: &switches{}}
}

func (d *device) accountsPart() *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: d.store, Secrets: d.secrets, Providers: providers(true, "client-a"),
		Notifications: d.notifications})
}

func (d *device) parts(extra ...Part) *Registry {
	r := &Registry{}
	r.Register(NewSubscriptionsPart(SubscriptionsConfig{Store: d.store, Secrets: d.secrets}))
	r.Register(d.accountsPart())
	for _, p := range extra {
		r.Register(p)
	}
	return r
}

func (d *device) exchange(extra ...Part) *Exchange {
	return &Exchange{Parts: d.parts(extra...), Device: "Test phone", Parameters: quick, Secrets: d.secrets}
}

const holidaysAddress = "https://cal.example.org/s3cret/holidays.ics"

// sender is a device with one password account and one subscribed calendar.
func sender(t testing.TB) *device {
	t.Helper()
	d := newDevice(t)
	a := passwordAccount("pat@example.org")
	mustSave(t, d.store, a)
	mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "hunter2")
	addSubscription(t, d, "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33", "Holidays", 0x2E9E6B, holidaysAddress)
	return d
}

func addSubscription(t testing.TB, d *device, key, name string, color int, address string) {
	t.Helper()
	if _, err := d.store.AddSubscription(context.Background(), key, "cal.example.org", name, &color); err != nil {
		t.Fatal(err)
	}
	if address != "" {
		mustSet(t, d.secrets, calendar.SubscriptionKey(key), address)
	}
}

func subscriptionsOf(t testing.TB, d *device) []model.CalendarSubscription {
	t.Helper()
	all, err := d.store.Subscriptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func exportBundle(t testing.TB, e *Exchange) adapter.Bundle {
	t.Helper()
	b, _, err := e.ExportBundle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ids(ds []Difference) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

func containsSkip(r Report, s Skip) bool { return slices.Contains(r.Skipped, s) }

// accountsSender is the sending device: a password account and an OAuth account with its
// refresh token.
type accountsSender struct {
	*device
	password, oauth model.Account
}

func newAccountsSender(t testing.TB) accountsSender {
	t.Helper()
	s := accountsSender{device: newDevice(t), password: passwordAccount("pat@example.org"),
		oauth: setupAccount("olle@example.org", model.AuthOAuth, cloud)}
	mustSave(t, s.store, s.password)
	mustSave(t, s.store, s.oauth)
	mustSet(t, s.secrets, accounts.PasswordKey(s.password.ID), "hunter2")
	mustSet(t, s.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")
	return s
}

func (s accountsSender) content(t testing.TB, clientID string) []byte {
	t.Helper()
	part := NewAccountsPart(AccountsConfig{Store: s.store, Secrets: s.secrets, Providers: providers(true, clientID),
		Notifications: s.notifications})
	content, err := part.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return content
}

type receiverOptions struct {
	clientID      string
	withoutCloud  bool
	lastError     error
	notifications Notifications
}

func receiver(s AccountStore, secrets platform.Secrets, o receiverOptions) *AccountsPart {
	if o.clientID == "" {
		o.clientID = "client-a"
	}
	return NewAccountsPart(AccountsConfig{Store: s, Secrets: secrets, Providers: providers(!o.withoutCloud, o.clientID),
		LastError: func(model.AccountID) error { return o.lastError }, Notifications: o.notifications})
}

func importAll(p Part, content []byte, replacing ...string) Report {
	return p.Import(context.Background(), content, p.Version(), Choices{Replacing: setOf(replacing...)})
}

// phoneAccount is an accounts part with one account, its fields as given (raw JSON) over the
// phone's own.
func phoneAccount(fields map[string]string) []byte {
	base := map[string]string{
		"id": `{"raw":"11111111-2222-3333-4444-555555555555"}`, "displayName": `"Sam"`, "email": `"sam@example.org"`,
		"user": `"sam@example.org"`, "colorIndex": `1`, "sortOrder": `0`, "signature": `""`,
		"imap": `{"host":"imap.example.org","port":993,"security":"tls"}`,
		"smtp": `{"host":"smtp.example.org","port":465,"security":"tls"}`,
	}
	for k, v := range fields {
		base[k] = v
	}
	var parts []string
	for k, v := range base {
		parts = append(parts, strconv.Quote(k)+":"+v)
	}
	return []byte(`{"accounts":[{"account":{` + strings.Join(parts, ",") + `},"password":"the password"}]}`)
}

// accountsPartSeeds are FuzzAccountsPart's seeds, run as unit cases by TestAccountsPartSeeds.
func accountsPartSeeds(f testing.TB, add func(content []byte)) {
	add(newAccountsSender(f).content(f, "client-a"))
	add([]byte(`{"accounts":[{"account":{"id":{"raw":"x"}}}]}`))
	own, _ := ownOAuthSender(f)
	if content, err := receiver(own.store, own.secrets, receiverOptions{}).Export(context.Background()); err == nil {
		add(content)
	}
}

func checkAccountsPart(t *testing.T, content []byte) {
	here := newDevice(t)
	mustSave(t, here.store, passwordAccount("pat@example.org"))
	part := receiver(here.store, here.secrets, receiverOptions{})
	_, _ = part.Summary(content)
	_ = part.Differences(context.Background(), content)
	_ = importAll(part, content, "password:pat@example.org", "servers:pat@example.org", "signature:pat@example.org")
	for _, a := range accountsOf(t, here.store) {
		if a.Validate() != nil {
			t.Errorf("an account out of shape kept: %+v", a)
		}
	}
}

// ownOAuthSender is a sending device with an own-server account that signs in by OAuth, its client
// registered on this device, and its refresh token kept.
func ownOAuthSender(t testing.TB) (*device, model.Account) {
	t.Helper()
	d := newDevice(t)
	a := setupAccount("jo@example.org", model.AuthOAuth, model.Standard)
	a.User = "jo"
	a.OAuth = &model.OAuthServer{Issuer: "https://auth.example.org", ClientID: "registered-here", Registered: true,
		Resources: []string{"https://dav.example.org/", "imap.example.org"}, Scopes: []string{"urn:ietf:params:oauth:scope:mail"}}
	mustSave(t, d.store, a)
	mustSet(t, d.secrets, accounts.RefreshKey(a.ID), "own-refresh")
	return d, a
}

// graphCloud is the cloud provider bringing its accounts' mail over Graph.
type graphCloud struct{ cloudProvider }

func (graphCloud) Servers() accounts.Servers { return accounts.Servers{MailVia: model.MailViaGraph} }

func withAddresses(t testing.TB, s accountsSender, list ...model.SenderAddress) accountsSender {
	t.Helper()
	s.password.Addresses = list
	mustSave(t, s.store, s.password)
	return s
}

func addressesHere(t testing.TB, d *device, email string) []model.SenderAddress {
	t.Helper()
	for _, a := range accountsOf(t, d.store) {
		if a.Email == email {
			return a.Addresses
		}
	}
	t.Fatalf("no account %s", email)
	return nil
}

// phoneAccounts is an accounts part with one account per entry, each the phone's own fields with
// the given ones (raw JSON) over them; the n-th has the address n@example.org and its own id.
func phoneAccounts(entries ...map[string]string) []byte {
	var accounts []string
	for n, fields := range entries {
		base := map[string]string{
			"id":          fmt.Sprintf(`{"raw":"11111111-2222-3333-4444-%012d"}`, n),
			"displayName": `"Sam"`, "email": strconv.Quote(fmt.Sprintf("%d@example.org", n)),
			"user": `"sam"`, "colorIndex": `1`, "sortOrder": strconv.Itoa(n), "signature": `""`,
			"imap": `{"host":"imap.example.org","port":993,"security":"tls"}`,
			"smtp": `{"host":"smtp.example.org","port":465,"security":"tls"}`,
		}
		for k, v := range fields {
			if v == "" {
				delete(base, k)
				continue
			}
			base[k] = v
		}
		var parts []string
		for k, v := range base {
			parts = append(parts, strconv.Quote(k)+":"+v)
		}
		accounts = append(accounts, `{"account":{`+strings.Join(parts, ",")+`},"password":"the password"}`)
	}
	return []byte(`{"accounts":[` + strings.Join(accounts, ",") + `]}`)
}

// futurePart is a part only a later build has: it exports, and nothing reads it here.
type futurePart struct{}

func (futurePart) Name() string { return "future" }

func (futurePart) Title() string { return "Future things" }

func (futurePart) Version() int { return 1 }

func (futurePart) Export(context.Context) ([]byte, error) { return []byte(`{"keys":[1,2]}`), nil }

func (futurePart) Summary([]byte) ([]Item, error) { return nil, nil }

func (futurePart) Items(context.Context) []Item { return nil }

func (futurePart) Differences(context.Context, []byte) []Difference { return nil }

func (futurePart) Import(context.Context, []byte, int, Choices) Report {
	return Report{}
}

// brokenPart is a part this build reads, whose content it cannot read.
type brokenPart struct{ t *testing.T }

func (brokenPart) Name() string { return "broken" }

func (brokenPart) Title() string { return "Broken things" }

func (brokenPart) Version() int { return 1 }

func (brokenPart) Export(context.Context) ([]byte, error) { return []byte(`{}`), nil }

func (brokenPart) Summary([]byte) ([]Item, error) { return nil, adapter.ErrMalformed }

func (brokenPart) Items(context.Context) []Item { return nil }

func (brokenPart) Differences(context.Context, []byte) []Difference { return nil }

func (b brokenPart) Import(context.Context, []byte, int, Choices) Report {
	b.t.Error("an unreadable part is never imported")
	return Report{}
}

// renamedPart is another part's export under a name of its own.
type renamedPart struct {
	Part
	name string
}

func (r renamedPart) Name() string { return r.name }

func (r renamedPart) Title() string { return r.name }

// recordingPart logs the order it is imported in.
type recordingPart struct {
	name string
	log  *orderLog
}

type orderLog struct {
	mu    sync.Mutex
	names []string
}

func (r recordingPart) Name() string { return r.name }

func (r recordingPart) Title() string { return r.name }

func (recordingPart) Version() int { return 1 }

func (recordingPart) Export(context.Context) ([]byte, error) { return []byte(`{}`), nil }

func (recordingPart) Summary([]byte) ([]Item, error) { return nil, nil }

func (recordingPart) Items(context.Context) []Item { return nil }

func (recordingPart) Differences(context.Context, []byte) []Difference { return nil }

func (r recordingPart) Import(context.Context, []byte, int, Choices) Report {
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	r.log.names = append(r.log.names, r.name)
	return Report{}
}

// pairingPart takes part in a direct move: it logs what it is handed, and on the receiving side
// fixes the accounts it is told to.
type pairingPart struct {
	name   string
	hello  string
	fixed  []string
	signIn []string
	log    *orderLog
	// offer is what the sending side offers, and fails the hook that returns an error.
	offer string
	fails string
}

var errPart = errors.New("the part refuses")

func (p pairingPart) refusal(hook string) error {
	if p.fails == hook {
		return errPart
	}
	return nil
}

func (p pairingPart) Name() string { return p.name }

func (p pairingPart) Title() string { return p.name }

func (pairingPart) Version() int { return 1 }

func (p pairingPart) Export(context.Context) ([]byte, error) {
	p.note("export")
	return []byte(`{}`), nil
}

func (pairingPart) Summary([]byte) ([]Item, error) { return nil, nil }

func (pairingPart) Items(context.Context) []Item { return nil }

func (pairingPart) Differences(context.Context, []byte) []Difference { return nil }

func (pairingPart) Import(context.Context, []byte, int, Choices) Report { return Report{} }

func (p pairingPart) Offer(_ context.Context, binding []byte) (json.RawMessage, error) {
	if err := p.refusal("offer"); err != nil || p.offer == "" {
		return nil, err
	}
	p.note(fmt.Sprintf("offered %d bound %x", len(p.offer), binding))
	return json.RawMessage(p.offer), nil
}

func (p pairingPart) Hello(_ context.Context, offer json.RawMessage, binding []byte) (json.RawMessage, error) {
	if offer != nil {
		p.note(fmt.Sprintf("offered %d bound %x", len(offer), binding))
	}
	if err := p.refusal("hello"); err != nil || p.hello == "" {
		return nil, err
	}
	return json.RawMessage(p.hello), nil
}

func (p pairingPart) Received(_ context.Context, data json.RawMessage) error {
	p.note("received " + string(data))
	return p.refusal("received")
}

func (p pairingPart) Delivered(_ context.Context, restored bool, signedIn *bool) {
	signed := "nil"
	if signedIn != nil {
		signed = strconv.FormatBool(*signedIn)
	}
	p.note(fmt.Sprintf("delivered %v %s", restored, signed))
}

func (p pairingPart) Fixed([]byte) []string { return p.fixed }

func (p pairingPart) Brought(context.Context) { p.note("brought") }

func (p pairingPart) SignInHere([]byte) []string { return p.signIn }

func (p pairingPart) note(what string) {
	p.log.mu.Lock()
	defer p.log.mu.Unlock()
	p.log.names = append(p.log.names, p.name+": "+what)
}

func (l *orderLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.names)
}

// passphrase is ten random words of the list, as the owner might type them: strong enough, and
// another each time.
func passphrase(t testing.TB) adapter.Passphrase {
	t.Helper()
	words, err := adapter.WordList()
	if err != nil {
		t.Fatal(err)
	}
	const count = 10
	chosen := make([]string, 0, count)
	for len(chosen) < count {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
		if err != nil {
			t.Fatal(err)
		}
		if w := words[n.Int64()]; !strings.Contains(w, "-") {
			chosen = append(chosen, w)
		}
	}
	p, err := adapter.ParsePassphrase(strings.Join(chosen, " "))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func makeFile(t testing.TB, e *Exchange, p adapter.Passphrase) []byte {
	t.Helper()
	file, _, err := e.Export(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func previewFile(t testing.TB, e *Exchange, file []byte, p adapter.Passphrase) Preview {
	t.Helper()
	preview, err := e.PreviewFile(context.Background(), file, p)
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func restore(e *Exchange, p Preview, replacing []Difference, leavingOff ...string) Report {
	return e.Restore(context.Background(), p, replacing, leavingOff)
}

func partNames(p Preview) []string {
	out := []string{}
	for _, items := range p.Items {
		out = append(out, items.Name)
	}
	return out
}

// deviceWithAnotherPassword has the sender's account under its id, its password, name and
// signature changed since.
func deviceWithAnotherPassword(t testing.TB, original *device) *device {
	t.Helper()
	d := newDevice(t)
	for _, a := range accountsOf(t, original.store) {
		a.DisplayName = "Chosen here"
		a.Signature = "Signed here"
		mustSave(t, d.store, a)
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "chosen here")
	}
	return d
}

// scripted answers each question in turn, and records them.
type scripted struct {
	mu        sync.Mutex
	asked     []Question
	useOther  map[string]bool
	leaveOff  []string
	failAfter int
	block     bool
	t         testing.TB
}

func (s *scripted) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.asked)
}

func (s *scripted) Ask(ctx context.Context, q Question) (Answer, error) {
	s.mu.Lock()
	s.asked = append(s.asked, q)
	n := len(s.asked)
	block := s.block && n > s.failAfter
	s.mu.Unlock()
	if block {
		wait.Never(ctx)
		return Answer{}, ctx.Err()
	}
	if q.Kind == QuestionList {
		return Answer{LeaveOff: s.leaveOff}, nil
	}
	return Answer{UseOther: s.useOther[q.ID]}, nil
}

// lateAsker answers every question, but its last one only after the run's job was cancelled.
type lateAsker struct {
	cancel context.CancelFunc
	asked  int
	last   int
}

func (l *lateAsker) Ask(_ context.Context, q Question) (Answer, error) {
	l.asked++
	if l.asked == l.last {
		l.cancel()
	}
	return Answer{UseOther: q.Kind != QuestionList}, nil
}

// PreviewFile opens the file with pass and reads what each part holds, and how it differs from
// this device; nothing is added.
func (e *Exchange) PreviewFile(ctx context.Context, file []byte, pass adapter.Passphrase) (Preview, error) {
	b, err := adapter.ReadBundle(file, pass)
	if err != nil {
		return Preview{}, err
	}
	return e.Preview(ctx, b), nil
}

// memorySeeds are FuzzMemory's seeds, run as unit cases by TestMemorySeeds.
func memorySeeds(_ testing.TB, add func(held []byte)) {
	add([]byte(`{"kept":{"accounts/password:pat@example.org":"abc"},"leftOff":["work@example.org"]}`))
}

func checkMemory(t *testing.T, held []byte) {
	secrets := &fake.Secrets{}
	_ = secrets.Set(MemoryKey, model.NewSecret(string(held)))
	m, ok := storedMemory(secrets)
	if ok && (len(m.Kept) > maxMemoryEntries || len(m.LeftOff) > maxMemoryEntries) {
		t.Errorf("read %d and %d entries", len(m.Kept), len(m.LeftOff))
	}
}

var loopback = MoveOptions{ListenAddress: "127.0.0.1:0"}

var moved = adapter.Bundle{Version: 1, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Old phone",
	Parts: map[string]adapter.Part{"accounts": {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)}}}

type shown struct {
	c   *adapter.Channel
	err error
}

func show(ctx context.Context, nb platform.Neighbours, code adapter.PairingCode, o MoveOptions) chan shown {
	out := make(chan shown, 1)
	go func() {
		c, err := Show(ctx, nb, code, o)
		out <- shown{c, err}
	}()
	return out
}

// handTimers holds a move's timers until the test runs them out, told apart by how long each is.
type handTimers struct {
	mu      sync.Mutex
	pending map[time.Duration][]chan time.Time
}

// timedByHand is o with its timers held by the returned handTimers.
func timedByHand(o MoveOptions) (MoveOptions, *handTimers) {
	h := &handTimers{pending: map[time.Duration][]chan time.Time{}}
	o.after = func(d time.Duration) <-chan time.Time {
		passed := make(chan time.Time, 1)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.pending[d] = append(h.pending[d], passed)
		return passed
	}
	return o, h
}

// runOut waits until a timer of d has begun and runs every such one out.
func (h *handTimers) runOut(t *testing.T, d time.Duration) {
	t.Helper()
	var ready []chan time.Time
	wait.Until(t, fmt.Sprintf("a timer of %v", d), func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		ready = h.pending[d]
		delete(h.pending, d)
		return len(ready) > 0
	})
	for _, passed := range ready {
		passed <- time.Time{}
	}
}

// waitAdvertised waits until the showing device is on the (fake) network.
func waitAdvertised(t *testing.T, nb *fake.Neighbours, service string) {
	t.Helper()
	wait.Until(t, "the code advertised", func() bool { return nb.Advertised(service) })
}

// waitGone waits until service is no longer advertised; the fake drops an advertisement just
// after its context ends.
func waitGone(t *testing.T, nb *fake.Neighbours, service string, what string) {
	t.Helper()
	wait.Until(t, what, func() bool { return !nb.Advertised(service) })
}

// recording is a stream that keeps what was read from it, and hands it on when closed.
type recording struct {
	adapter.Stream
	read []byte
	got  chan []byte
}

func (r *recording) Read(b []byte) (int, error) {
	n, err := r.Stream.Read(b)
	r.read = append(r.read, b[:n]...)
	return n, err
}

func (r *recording) Close() error {
	select {
	case r.got <- r.read:
	default:
	}
	return r.Stream.Close()
}

// advertisedPort is the port service is advertised at, found as the scanning device finds it.
func advertisedPort(t *testing.T, nb *fake.Neighbours, service string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(wait.Context(t))
	defer cancel()
	found, err := nb.Browse(ctx, service)
	if err != nil {
		t.Fatal(err)
	}
	for n := range found {
		return n.Port
	}
	t.Fatal("not found")
	return 0
}

// stalling is a network on which host drops every connection attempt: the dial waits until it is
// given up, and tells dialled when it began. Every other host is dialled for real.
func stalling(host string, dialled chan<- struct{}) func(context.Context, string, int, time.Duration) (adapter.Stream, error) {
	return func(ctx context.Context, h string, port int, within time.Duration) (adapter.Stream, error) {
		if h != host {
			return adapter.Dial(ctx, h, port, within)
		}
		dialled <- struct{}{}
		wait.Never(ctx)
		return nil, adapter.ErrTimedOut
	}
}

// handSteps is StepAfter in the test's hands: armed tells each time the scan waits on one, and the
// test fires it by sending on fire.
func handSteps(armed chan<- struct{}, fire <-chan time.Time) func() <-chan time.Time {
	return func() <-chan time.Time {
		armed <- struct{}{}
		return fire
	}
}

type paired struct {
	p   Paired
	err error
}

// pairBoth runs the side that shows a code (sends or not) and the side that types it in, over one
// network, and answers both outcomes.
func pairBoth(t *testing.T, shower, scanner Pairing, sends bool, showerAsks, scannerAsks Asker) (Paired, Paired, error, error) {
	t.Helper()
	if sends {
		scannerAsks = typing(t, &shower, scannerAsks, nil)
	} else {
		showerAsks = typing(t, &scanner, showerAsks, nil)
	}
	return pairBothAsIs(t, shower, scanner, sends, showerAsks, scannerAsks)
}

// typing has the receiving side's owner type the code the sending side shows: the sending
// pairing's steps pass the code to the asker returned, which answers the code question with it
// (changed by mistype when that is set) and leaves every other question to asks.
func typing(t *testing.T, sending *Pairing, asks Asker, mistype func(string) string) Asker {
	codes := make(chan string, 1)
	told := sending.Step
	sending.Step = func(s Step) {
		if s.Name == StepConfirm {
			codes <- s.Code
		}
		if told != nil {
			told(s)
		}
	}
	return typist{t: t, codes: codes, asks: asks, mistype: mistype}
}

// codeTyped answers the code question with a code typed, and nothing else.
type codeTyped string

func (c codeTyped) Ask(_ context.Context, q Question) (Answer, error) {
	if q.Kind == QuestionCode {
		return Answer{Code: string(c)}, nil
	}
	return Answer{}, errors.New("asked " + string(q.Kind))
}

type typist struct {
	t       *testing.T
	codes   chan string
	asks    Asker
	mistype func(string) string
}

func (ty typist) Ask(ctx context.Context, q Question) (Answer, error) {
	if q.Kind != QuestionCode {
		return ty.asks.Ask(ctx, q)
	}
	code := wait.Recv(ty.t, "the code shown", ty.codes)
	if ty.mistype != nil {
		code = ty.mistype(code)
	}
	return Answer{Code: code}, nil
}

func pairBothAsIs(t *testing.T, shower, scanner Pairing, sends bool, showerAsks, scannerAsks Asker) (Paired, Paired, error, error) {
	t.Helper()
	ctx := context.Background()
	codes := make(chan string, 1)
	out := make(chan paired, 1)
	go func() {
		p, err := shower.Pair(ctx, "", sends, func(code string) error { codes <- code; return nil }, showerAsks)
		out <- paired{p, err}
	}()
	code := wait.Recv(t, "the code shown", codes)
	p, err := scanner.Pair(ctx, code, !sends, func(string) error { t.Error("the scanning side showed a code"); return nil }, scannerAsks)
	shown := wait.Recv(t, "the pair of the showing side", out)
	return shown.p, p, shown.err, err
}

// signalling is an asker that says when it is asked, then waits until the question is withdrawn.
type signalling struct{ asked chan struct{} }

func (s signalling) Ask(ctx context.Context, _ Question) (Answer, error) {
	close(s.asked)
	wait.Never(ctx)
	return Answer{}, ctx.Err()
}

type refusing struct{ err error }

func (r refusing) Ask(context.Context, Question) (Answer, error) { return Answer{}, r.err }

// steps records the steps a move tells.
type steps struct {
	mu   sync.Mutex
	seen []Step
}

func (s *steps) tell(step Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, step)
}

func (s *steps) all() []Step {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// phoneStartTLS is testdata/phone-starttls-accounts.json, written once by the phone's
// AccountsSetupPart: sam@example.org with IMAP and SMTP over STARTTLS and the phone's default
// signature.
func phoneStartTLS(t *testing.T) []byte {
	t.Helper()
	content, err := os.ReadFile("testdata/phone-starttls-accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// oneAccount is a device with one account and its secret.
func oneAccount(t testing.TB, a model.Account, password string) *device {
	t.Helper()
	d := newDevice(t)
	mustSave(t, d.store, a)
	if a.Auth == model.AuthPassword {
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), password)
	} else {
		mustSet(t, d.secrets, accounts.RefreshKey(a.ID), "refresh-1")
	}
	return d
}

func exportPart(t testing.TB, p Part) []byte {
	t.Helper()
	content, err := p.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// movedAccount is the account as on the other device: moved to new servers, with another user name.
func movedAccount(a model.Account) model.Account {
	a.ID = model.NewAccountID()
	a.IMAP = model.Endpoint{Host: "imap.new.example.org", Port: 993, Security: "tls"}
	a.SMTP = model.Endpoint{Host: "smtp.new.example.org", Port: 587, Security: "starttls"}
	a.User = "pat"
	return a
}

// newDeviceWith is a new device with the content imported.
func newDeviceWith(t *testing.T, content []byte) *fake.Secrets {
	t.Helper()
	d := newDevice(t)
	_ = importAll(d.accountsPart(), content)
	return d.secrets
}

const (
	englishDefault = "Sent from Outwright for iOS"
	swedishDefault = "Skickat från Outwright för iOS"
)

// swedishRule is a device whose default is the Swedish one; both languages' are defaults.
var swedishRule = SignatureRule{
	IsDefault:   func(s string) bool { return s == englishDefault || s == swedishDefault },
	DefaultHere: func() string { return swedishDefault },
}

// signed is a device with one password account, signed as given, its part under rule.
type signed struct {
	*device
	account model.Account
	rule    SignatureRule
}

func newSigned(t testing.TB, signature, password string, rule SignatureRule) signed {
	t.Helper()
	a := passwordAccount("pat@example.org")
	a.Signature = signature
	return signed{device: oneAccount(t, a, password), account: a, rule: rule}
}

func (s signed) part() *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: s.store, Secrets: s.secrets, Providers: providers(false, ""),
		Signatures: s.rule})
}

func (s signed) signature(t testing.TB) string { return accountsOf(t, s.store)[0].Signature }

func emptyDevicePart(t testing.TB, d *device, rule SignatureRule) *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: d.store, Secrets: d.secrets, Providers: providers(false, ""), Signatures: rule})
}

const holidaysKey = "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33"

func subscriptionsPart(d *device) *SubscriptionsPart {
	return NewSubscriptionsPart(SubscriptionsConfig{Store: d.store, Secrets: d.secrets})
}

// holidaysContent is the part's JSON from a device with one subscribed calendar.
func holidaysContent(t testing.TB) []byte {
	t.Helper()
	d := newDevice(t)
	addSubscription(t, d, holidaysKey, "Holidays", 0x2E9E6B, holidaysAddress)
	return exportPart(t, subscriptionsPart(d))
}

// subscriptionsPartSeeds are FuzzSubscriptionsPart's seeds, run as unit cases by
// TestSubscriptionsPartSeeds.
func subscriptionsPartSeeds(f testing.TB, add func(content []byte)) {
	add(holidaysContent(f))
	add([]byte(`{"calendars":[{"key":"x","name":"","color":-1,"address":""}]}`))
}

func checkSubscriptionsPart(t *testing.T, content []byte) {
	here := newDevice(t)
	part := subscriptionsPart(here)
	_, _ = part.Summary(content)
	_ = importAll(part, content)
	for _, s := range subscriptionsOf(t, here) {
		if v, _, _ := here.secrets.Get(calendar.SubscriptionKey(s.Key)); v.IsZero() {
			t.Errorf("a calendar kept without its address: %+v", s)
		}
	}
}

// choicePart keeps the choices it is imported with.
type choicePart struct{ seen *[]Choices }

func (choicePart) Name() string { return "choices" }

func (choicePart) Title() string { return "Choices" }

func (choicePart) Version() int { return 1 }

func (choicePart) Export(context.Context) ([]byte, error) { return []byte(`{}`), nil }

func (choicePart) Summary([]byte) ([]Item, error) { return nil, nil }

func (choicePart) Items(context.Context) []Item { return nil }

func (choicePart) Differences(context.Context, []byte) []Difference { return nil }

func (c choicePart) Import(_ context.Context, _ []byte, _ int, choices Choices) Report {
	*c.seen = append(*c.seen, choices)
	return Report{}
}

// twoAccounts is a device with a@ and b@, each with a password.
func twoAccounts(t testing.TB) *device {
	t.Helper()
	d := newDevice(t)
	for _, address := range []string{"a@example.org", "b@example.org"} {
		a := passwordAccount(address)
		mustSave(t, d.store, a)
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "hunter2")
	}
	return d
}

// accountsIn is the accounts part of b: each address with its display name.
func accountsIn(t testing.TB, b adapter.Bundle) map[string]string {
	t.Helper()
	entries, _, err := readAccounts(b.Parts[AccountsPartName].Content)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		out[e.account.Email] = e.account.DisplayName
	}
	return out
}

func calendarsIn(t testing.TB, b adapter.Bundle) []string {
	t.Helper()
	entries, _, err := readCalendars(b.Parts["subscriptions"].Content)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		out = append(out, *e.Name)
	}
	return out
}

// merging is a local device holding a@ (named "Here") and a remote bundle holding a@, b@ and the
// Holidays calendar.
func merging(t testing.TB) (*device, adapter.Bundle) {
	t.Helper()
	remote := twoAccounts(t)
	addSubscription(t, remote, "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33", "Holidays", 0x2E9E6B, holidaysAddress)
	local := newDevice(t)
	a := passwordAccount("a@example.org")
	a.DisplayName = "Here"
	mustSave(t, local.store, a)
	mustSet(t, local.secrets, accounts.PasswordKey(a.ID), "hunter2")
	return local, exportBundle(t, remote.exchange())
}

// mergeSeeds is local and remote contents a merge of accounts or subscriptions reads.
func mergeSeeds(f testing.TB, add func(local, remote []byte)) {
	local, remote := merging(f)
	b := exportBundle(f, local.exchange())
	add(b.Parts[AccountsPartName].Content, remote.Parts[AccountsPartName].Content)
	add(b.Parts["subscriptions"].Content, remote.Parts["subscriptions"].Content)
	add([]byte(`{"accounts":[]}`), []byte(`{"accounts":[{"account":{"email":"x@example.org"}},{"account":{"email":7}},null]}`))
	add([]byte(`{"calendars":[]}`), []byte(`{"calendars":[{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33"},{"key":[]},"x"]}`))
}

// checkMerge merges remote into local with every item kept: the result reads as the part's
// content when local did, and holds no more than MaxItems.
func checkMerge(t *testing.T, m Merger, field string, local, remote []byte) {
	out, err := m.Merge(local, remote, func(string) bool { return true })
	if err != nil {
		return
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(out, &doc) != nil {
		t.Fatalf("merged %q is no JSON object", out)
	}
	var list []json.RawMessage
	if json.Unmarshal(doc[field], &list) != nil || len(list) > MaxItems {
		t.Fatalf("merged %q", out)
	}
}

// carrierPart keeps, for each export, whether it was for a setup file.
type carrierPart struct{ choicePart }

func (c carrierPart) Export(ctx context.Context) ([]byte, error) {
	*c.seen = append(*c.seen, Choices{Handover: ForFile(ctx)})
	return []byte(`{}`), nil
}

// pair is the accounts part of a device whose account has signature there, and a device whose
// account has signature here.
func pair(t testing.TB, there, here string) ([]byte, signed) {
	t.Helper()
	return exportPart(t, newSigned(t, there, "hunter2", swedishRule).part()), newSigned(t, here, "hunter2", swedishRule)
}

// remotePart is an accounts part of the bundle with the content given.
func remotePart(content string) adapter.Part {
	return adapter.Part{Version: 1, Title: "Accounts", Content: []byte(content)}
}
