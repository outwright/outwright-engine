// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// Services is every platform service as a fake: an alert that denies, no app verified, secrets
// in memory, reminders kept, a browser that records the pages it is asked to open and a local
// network in memory.
func Services() platform.Services {
	return platform.Services{Alert: &Alert{}, Peers: &Peers{}, Secrets: &Secrets{}, Notify: &Notifier{}, Browser: &Browser{},
		Neighbours: &Neighbours{}}
}

// Alert is a scripted system alert.
type Alert struct {
	mu sync.Mutex
	// Allow is the owner's answer.
	Allow bool
	// Answers are the owner's first answers, in order, before Allow answers the rest.
	Answers []bool
	// Block keeps the alert up until its context ends, as an owner who never answers.
	Block bool
	// Err is an alert that cannot be shown at all.
	Err   error
	calls []Call
	// withdrawn counts alerts whose context ended while they were up.
	withdrawn int
}

// Call is one alert shown.
type Call struct {
	Title, Text string
	Report      []string
}

// Confirm records the alert and answers as scripted.
func (a *Alert) Confirm(ctx context.Context, title, text string, report []string) (bool, error) {
	a.mu.Lock()
	a.calls = append(a.calls, Call{Title: title, Text: text, Report: report})
	block, allow, err := a.Block, a.Allow, a.Err
	if len(a.Answers) > 0 {
		allow, a.Answers = a.Answers[0], a.Answers[1:]
	}
	a.mu.Unlock()
	if err != nil {
		return false, err
	}
	if block {
		<-ctx.Done()
		a.mu.Lock()
		a.withdrawn++
		a.mu.Unlock()
		return false, nil
	}
	return allow, nil
}

// Calls is every alert shown so far.
func (a *Alert) Calls() []Call {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Call(nil), a.calls...)
}

// Withdrawn is how many alerts were taken down because their context ended.
func (a *Alert) Withdrawn() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.withdrawn
}

// Peers answers IsOurApp from a script, one verdict per connection in the order they arrive;
// past the script, a connection is not ours.
type Peers struct {
	mu       sync.Mutex
	Verdicts []bool
}

// IsOurApp answers the next scripted verdict.
func (p *Peers) IsOurApp(net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.Verdicts) == 0 {
		return false
	}
	v := p.Verdicts[0]
	p.Verdicts = p.Verdicts[1:]
	return v
}

// Secrets is a secret store in memory, for tests and for the systems whose own is not here yet.
type Secrets struct {
	mu     sync.Mutex
	values map[string]model.Secret
	// Err fails every call, as a secret store that cannot be reached.
	Err error
}

// Get is the value under key.
func (s *Secrets) Get(key string) (model.Secret, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return model.Secret{}, false, s.Err
	}
	v, ok := s.values[key]
	return v, ok, nil
}

// Set keeps v under key.
func (s *Secrets) Set(key string, v model.Secret) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return s.Err
	}
	if key == "" {
		return platform.ErrSecretKey
	}
	if s.values == nil {
		s.values = map[string]model.Secret{}
	}
	s.values[key] = v
	return nil
}

// Add keeps v under key when there is none there: platform.ErrSecretExists when there is.
func (s *Secrets) Add(key string, v model.Secret) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return s.Err
	}
	if key == "" {
		return platform.ErrSecretKey
	}
	if _, ok := s.values[key]; ok {
		return platform.ErrSecretExists
	}
	if s.values == nil {
		s.values = map[string]model.Secret{}
	}
	s.values[key] = v
	return nil
}

// Remove takes the value under key away.
func (s *Secrets) Remove(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return s.Err
	}
	delete(s.values, key)
	return nil
}

// RemoveAll takes every value away.
func (s *Secrets) RemoveAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return s.Err
	}
	clear(s.values)
	return nil
}

// Keys is every key with a value, for tests that look for what is left.
func (s *Secrets) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.values))
	for k := range s.values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Notifier keeps the reminders scheduled, for tests and for the systems whose own is not here yet.
type Notifier struct {
	mu      sync.Mutex
	pending map[string]Reminder
	calls   []NotifierCall
	// Err fails every call, as a system that refuses notifications.
	Err error
	// Before, when set, runs before each call ("schedule" or "withdraw", and the id), outside the
	// notifier's lock: a test holds a call there.
	Before func(op, id string)
}

// Reminder is one reminder scheduled.
type Reminder struct {
	At          time.Time
	Title, Body string
	Info        map[string]string
}

// NotifierCall is one call made.
type NotifierCall struct {
	Op, ID string
}

// Schedule keeps the reminder under id.
func (n *Notifier) Schedule(id string, at time.Time, title, body string, info map[string]string) error {
	if n.Before != nil {
		n.Before("schedule", id)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, NotifierCall{Op: "schedule", ID: id})
	if n.Err != nil {
		return n.Err
	}
	if n.pending == nil {
		n.pending = map[string]Reminder{}
	}
	n.pending[id] = Reminder{At: at, Title: title, Body: body, Info: info}
	return nil
}

// Withdraw drops the reminder under id.
func (n *Notifier) Withdraw(id string) error {
	if n.Before != nil {
		n.Before("withdraw", id)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, NotifierCall{Op: "withdraw", ID: id})
	if n.Err != nil {
		return n.Err
	}
	delete(n.pending, id)
	return nil
}

// Pending is every reminder scheduled and not withdrawn, by id.
func (n *Notifier) Pending() map[string]Reminder {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]Reminder, len(n.pending))
	for id, r := range n.pending {
		out[id] = r
	}
	return out
}

// Calls is every call made so far, in order.
func (n *Notifier) Calls() []NotifierCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.calls)
}

// Announcer keeps the new-mail notices shown and the chimes played, for tests.
type Announcer struct {
	mu      sync.Mutex
	shown   [][]platform.Notice
	chimes  int
	inFront bool
	// Err fails every Announce, as a system that refuses notifications.
	Err error
}

// Announce keeps the notices, one batch per call.
func (a *Announcer) Announce(notices []platform.Notice) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Err != nil {
		return a.Err
	}
	a.shown = append(a.shown, slices.Clone(notices))
	return nil
}

// Chime counts a chime.
func (a *Announcer) Chime() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.chimes++
}

// AppInFront is what SetAppInFront said last.
func (a *Announcer) AppInFront() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inFront
}

// SetAppInFront puts the owner's app in front, or not.
func (a *Announcer) SetAppInFront(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inFront = on
}

// Shown is every batch announced so far, in order.
func (a *Announcer) Shown() [][]platform.Notice {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.shown)
}

// Chimes is how many chimes were played.
func (a *Announcer) Chimes() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chimes
}

// Attester is a device attestation in memory: one key, whose attestations and assertions are the
// challenge's bytes.
type Attester struct {
	mu      sync.Mutex
	key     string
	forgot  int
	counter int
	// AssertErr, while set, is what every assertion fails with.
	AssertErr error
	asserted  int
	// keyErr, while set, is what every assertion with the key held now fails with, until it is
	// forgotten (a key the system no longer has).
	keyErr error
	// attestKeyErr, while set, is what every attestation with the key held now fails with, until
	// it is forgotten (a key another install made, which this one cannot attest).
	attestKeyErr error
	// AttestErr, while set, is what every attestation fails with, whatever the key.
	AttestErr error
	// keyIDErr, while set, is what every KeyID fails with (the keychain answering no).
	keyIDErr error
	attested int
}

// KeyID is the attester's key, made on first use.
func (a *Attester) KeyID(context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keyIDErr != nil {
		return "", a.keyIDErr
	}
	if a.key == "" {
		a.counter++
		a.key = "key" + strconv.Itoa(a.counter)
	}
	return a.key, nil
}

// Attest answers the challenge as the attestation.
func (a *Attester) Attest(_ context.Context, _, challenge string) ([]byte, error) {
	a.mu.Lock()
	err := a.AttestErr
	if err == nil {
		err = a.attestKeyErr
	}
	a.attested++
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return []byte("attest:" + challenge), nil
}

// Attested is how many attestations were asked for, failed ones included.
func (a *Attester) Attested() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.attested
}

// FailKeyID has every KeyID fail with err from now on; nil makes it work again.
func (a *Attester) FailKeyID(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keyIDErr = err
}

// FailAttests has every attestation fail with err from now on; nil makes them work again.
func (a *Attester) FailAttests(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.AttestErr = err
}

// FailAttestsUntilForgotten has every attestation fail with err until the key is forgotten: the
// key kept is one the system will not attest.
func (a *Attester) FailAttestsUntilForgotten(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.attestKeyErr = err
}

// Assert answers the challenge as the assertion.
func (a *Attester) Assert(_ context.Context, _, challenge string) ([]byte, error) {
	a.mu.Lock()
	err := a.AssertErr
	if err == nil {
		err = a.keyErr
	}
	a.asserted++
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return []byte("assert:" + challenge), nil
}

// Asserted is how many assertions were asked for, failed ones included.
func (a *Attester) Asserted() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asserted
}

// FailAsserts has every assertion fail with err from now on; nil makes them work again.
func (a *Attester) FailAsserts(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.AssertErr = err
}

// FailAssertsUntilForgotten has every assertion fail with err until the key is forgotten: the
// system no longer has the key the relay knows.
func (a *Attester) FailAssertsUntilForgotten(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keyErr = err
}

// ForgetKey drops the key; the next KeyID makes a new one.
func (a *Attester) ForgetKey(context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.key = ""
	a.keyErr = nil
	a.attestKeyErr = nil
	a.forgot++
}

// Forgotten is how often the key was forgotten.
func (a *Attester) Forgotten() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.forgot
}
