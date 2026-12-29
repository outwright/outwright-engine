// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net"
	"slices"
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

// Say scripts the next verdicts in place of those left, while a daemon asks for them.
func (p *Peers) Say(verdicts ...bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Verdicts = verdicts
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

// List is every key with a value.
func (s *Secrets) List() ([]string, error) {
	s.mu.Lock()
	err := s.Err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Keys(), nil
}

// Enclave is a device's security chip in memory: a value sealed by one Enclave opens with it
// alone. Err fails every call, as a chip before the first unlock or one whose key is gone.
type Enclave struct {
	mu  sync.Mutex
	key []byte
	Err error
}

func (e *Enclave) aead() (cipher.AEAD, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Err != nil {
		return nil, e.Err
	}
	if e.key == nil {
		e.key = make([]byte, 32)
		if _, err := rand.Read(e.key); err != nil {
			return nil, err
		}
	}
	block, err := aes.NewCipher(e.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal seals plain with the chip's key.
func (e *Enclave) Seal(plain []byte) ([]byte, error) {
	a, err := e.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, plain, nil), nil
}

// Unseal opens what this chip sealed.
func (e *Enclave) Unseal(sealed []byte) ([]byte, error) {
	a, err := e.aead()
	if err != nil {
		return nil, err
	}
	if len(sealed) < a.NonceSize() {
		return nil, errors.New("fake: not sealed by this chip")
	}
	return a.Open(nil, sealed[:a.NonceSize()], sealed[a.NonceSize():], nil)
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

// DeviceKey is a device's signing key in memory. Err fails every call but Replace, which clears it
// and makes another key.
type DeviceKey struct {
	mu  sync.Mutex
	key *ecdsa.PrivateKey
	Err error
}

func (d *DeviceKey) made() (*ecdsa.PrivateKey, error) {
	if d.Err != nil {
		return nil, d.Err
	}
	if d.key == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		d.key = key
	}
	return d.key, nil
}

// Fail has every call fail with err, until Replace; nil has them work.
func (d *DeviceKey) Fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Err = err
}

// PublicKey is the key's public half.
func (d *DeviceKey) PublicKey() ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key, err := d.made()
	if err != nil {
		return nil, err
	}
	return key.PublicKey.Bytes()
}

// Sign signs message.
func (d *DeviceKey) Sign(message []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key, err := d.made()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(message)
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out, nil
}

// Replace drops the key and its failure.
func (d *DeviceKey) Replace() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.key, d.Err = nil, nil
	return nil
}
