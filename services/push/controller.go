// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/store"
)

const (
	// Lifetime is a server-side subscription's life where it lapses; renewals move it on.
	Lifetime = 7 * 24 * time.Hour
	// RenewEvery is how often at most a push's arrival renews its subscription (RenewIfDue).
	RenewEvery = 12 * time.Hour
	// maxPolls bounds the polls for a held body.
	maxPolls = 1_000
	// cleanupWithin is how long undoing what a failed or cancelled step made may take.
	cleanupWithin = 30 * time.Second
)

// The secret store's keys: the relay device's secret, and each subscription's method secret.
const (
	deviceKey  = DeviceKey
	secretsKey = "push.keys."
)

// DeviceKey is the secret store's key for the relay device's secret: one name in every home.
const DeviceKey = "push.device"

// SecretKey is the secret store's key for the subscription's method secret.
func SecretKey(subscription string) string { return secretsKey + subscription }

// Timing is how long push setup waits and how it backs off.
type Timing struct {
	// Poll is the wait between asks for the verification body.
	Poll time.Duration
	// VerifyWithin is how long the mail server has to send its verification.
	VerifyWithin time.Duration
	// Backoffs are the waits before each new try of a relay call the relay answered 429 (it sends
	// no Retry-After); one more try than there are waits.
	Backoffs []time.Duration
}

// StandardTiming polls every 2 s for 30 s and backs off 2, 4, 8, 16 and 30 s (a minute in all),
// which outlasts the relay's one-minute window.
var StandardTiming = Timing{Poll: 2 * time.Second, VerifyWithin: 30 * time.Second,
	Backoffs: []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}}

// Config is what a Service works with.
type Config struct {
	Relay  *relay.Client
	Attest platform.Attester
	// Store keeps the registrations, the device record and the push marks.
	Store *store.Store
	// Secrets keeps the device's secret and the subscriptions' secrets.
	Secrets     platform.Secrets
	Environment relay.Environment
	// Methods in the order they are tried: the first that offers push for an account is used.
	Methods []Method
	// Timing is StandardTiming when zero.
	Timing Timing
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Log notes the renewals; nil notes nothing.
	Log *slog.Logger
	// Refresh brings a pushed account's mail in (Received); nil fetches nothing.
	Refresh Refresher
	// Journal keeps each push's note (Shown) and each failure renewal meets; nil notes nothing.
	Journal Journal
}

// Registration is one account with push on.
type Registration struct {
	Account model.Account
	Relay   relay.Subscription
	// Method is the kind of method the server side was made with.
	Method string
	// Handle is the method's handle for the server side.
	Handle string
	// Address is, for an addressed method, the address its sender posts to; nil otherwise.
	Address *url.URL
}

// Service switches push on and off per account: it registers the device with the relay once,
// then per account a relay subscription and the server side of the first method that offers push
// for it, which proves itself through the relay. Whatever a failed Enable made is undone. One
// operation runs at a time.
type Service struct {
	cfg Config
	// op is held by the operation running.
	op turn

	mu    sync.Mutex
	token []byte
	// tried is the method the last Enable of each account tried, for its setup guide.
	tried map[model.AccountID]string
	// background holds the renewals and refreshes Received started, which may outlast its answers;
	// closing, once set (Close), starts no more. Both are under mu, so none is added while Close
	// waits.
	background sync.WaitGroup
	closing    bool
	// stop ends the background work Close waits for (cancel is its end); checking is the accounts
	// a check started by mail runs for (under mu).
	stop     context.Context
	cancel   context.CancelFunc
	checking map[model.AccountID]bool
}

// Close has Received start no more renewals or refreshes and waits for those it started, each
// ending by its push's budget, and ends a check mail started (MailAdded) at once: the engine
// closes the store after it.
func (s *Service) Close() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.cancel()
	s.background.Wait()
}

// beside runs work in the background, which Close waits for, unless the service is closing; it
// returns at once, and whether it started work.
func (s *Service) beside(work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.background.Go(work)
	return true
}

// New is a push service on cfg.
func New(cfg Config) *Service {
	if cfg.Timing.Poll <= 0 || cfg.Timing.VerifyWithin <= 0 {
		cfg.Timing = StandardTiming
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	stop, cancel := context.WithCancel(context.Background())
	return &Service{cfg: cfg, tried: map[model.AccountID]string{}, stop: stop, cancel: cancel,
		checking: map[model.AccountID]bool{}}
}

// acquire waits for the operation running to end, and for the owner's operations waiting; false
// when ctx ended first. It is for the background's operations.
func (s *Service) acquire(ctx context.Context) bool { return s.op.take(ctx) }

// acquireFirst is acquire for an operation of the owner's (a switch, the device's token, an
// account's change): it goes before the background's operations waiting, and a renewal of every
// account hands the turn over after the account it is on.
func (s *Service) acquireFirst(ctx context.Context) bool { return s.op.takeFirst(ctx) }

func (s *Service) release() { s.op.give() }

func (s *Service) currentToken() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// RelayBase is the relay's base, for an addressed method's Recognizes.
func (s *Service) RelayBase() *url.URL {
	if s.cfg.Relay == nil {
		return nil
	}
	return s.cfg.Relay.Base
}

// IsEnabled is whether push is on for the account.
func (s *Service) IsEnabled(ctx context.Context, account model.AccountID) bool {
	_, ok := s.registrationOf(ctx, account)
	return ok
}

// SetupGuide is where the account's server side is set up, from the method the last Enable for
// it tried; nothing is asked of the servers again.
func (s *Service) SetupGuide(ctx context.Context, a model.Account) *url.URL {
	s.mu.Lock()
	kind, ok := s.tried[a.ID]
	s.mu.Unlock()
	m := s.method(kind)
	if !ok || m == nil {
		return nil
	}
	return m.SetupGuide(ctx, a)
}

// Registration is the subscription's registration; false when no account has it.
func (s *Service) Registration(ctx context.Context, subscriptionID string) (Registration, bool) {
	r, ok, err := s.cfg.Store.PushRegistration(ctx, subscriptionID)
	if err != nil || !ok {
		return Registration{}, false
	}
	return asRegistration(r)
}

// Secret is the subscription's method secret (JMAP's Web Push keys, raw); false when there is
// none, an error when it will not read.
func (s *Service) Secret(_ context.Context, subscriptionID string) ([]byte, bool, error) {
	v, ok, err := s.cfg.Secrets.Get(secretsKey + subscriptionID)
	if err != nil || !ok {
		return nil, false, err
	}
	raw, err := base64.StdEncoding.DecodeString(v.Reveal())
	if err != nil {
		return nil, false, ErrStorage
	}
	return raw, true, nil
}

// SetDeviceToken takes the APNs token, from every launch. A registered device whose token changed
// tells the relay; a failure there is tried again on the next call. A device the relay no longer
// knows is forgotten, and the next Enable registers it again.
func (s *Service) SetDeviceToken(ctx context.Context, token []byte) {
	if !s.acquireFirst(ctx) {
		return
	}
	defer s.release()
	s.mu.Lock()
	s.token = bytes.Clone(token)
	s.mu.Unlock()
	device, stored, ok, err := s.device(ctx)
	if err != nil || !ok || bytes.Equal(stored, token) {
		return
	}
	err = s.retrying(ctx, func() error { return s.cfg.Relay.UpdateToken(ctx, token, device) })
	switch {
	case err == nil:
		_ = s.cfg.Store.SetPushDevice(ctx, store.PushDevice{ID: device.ID, Token: token})
	case isGoneAtRelay(err):
		_ = s.forgetDevice(ctx)
	}
}

// SetIncluded keeps whether push is included for the owner, as the app knows it (its offering):
// renewal sets push up again for a switched-on account only where it is. It answers whether that
// changed what was kept: never told before, or told otherwise.
// What was kept failing to read counts as changed, so the app renews: the safe side.
func (s *Service) SetIncluded(ctx context.Context, included bool) (changed bool, err error) {
	held, told, err := s.cfg.Store.PushIncludedTold(ctx)
	changed = err != nil || !told || held != included
	if s.cfg.Store.SetPushIncluded(ctx, included) != nil {
		return false, ErrStorage
	}
	return changed, nil
}

// Enable switches push on: with the account's issued address when there is one (taking over from
// any other method once its check passes), else with the first method that offers push.
func (s *Service) Enable(ctx context.Context, a model.Account) error {
	if !s.acquireFirst(ctx) {
		return ctx.Err()
	}
	defer s.release()
	// The owner's word: a refusal renewal kept no longer holds.
	_ = s.cfg.Store.ForgetPushRetry(ctx, a.ID)
	if issued, ok := s.issued(ctx, a.ID); ok {
		return s.enableIssued(ctx, a, issued)
	}
	if _, ok := s.registrationOf(ctx, a.ID); ok {
		return nil
	}
	// Asked before the token: a server with no push is said at once, with no wait for APNs.
	m := s.offering(ctx, a)
	if m == nil {
		return ErrUnsupported
	}
	token := s.currentToken()
	if token == nil {
		return ErrNoDeviceToken
	}
	return s.enableHeld(ctx, a, token, m)
}

// enableHeld is Enable with the operation held, through using or else the first method that
// offers push for the account. Making push again (reestablish) names the registration's own
// method: a mail server that is down then is a passing failure, not a refusal.
func (s *Service) enableHeld(ctx context.Context, a model.Account, token []byte, using Method) error {
	m := using
	if m == nil {
		m = s.offering(ctx, a)
	}
	if m == nil {
		return ErrUnsupported
	}
	s.mu.Lock()
	s.tried[a.ID] = m.Kind()
	s.mu.Unlock()
	sub, device, err := s.subscribed(ctx, token)
	if err != nil {
		return err
	}
	handle := ""
	err = func() error {
		made, err := m.Subscribe(ctx, s.setup(a, sub, device, nil))
		if err != nil {
			return err
		}
		handle = made
		if err := s.startRenewals(ctx, sub.ID); err != nil {
			return err
		}
		if err := s.save(ctx, Registration{Account: a, Relay: sub, Method: m.Kind(), Handle: made}); err != nil {
			return err
		}
		return s.retrying(ctx, func() error { return s.cfg.Relay.Activate(ctx, sub, device) })
	}()
	if err != nil {
		// Undone whether or not ctx ended: a cancelled enable still undoes what it made.
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		if handle != "" {
			_ = m.Remove(clean, handle, a, s.access(sub, device))
		}
		_ = s.cfg.Relay.Unsubscribe(clean, sub, device)
		_ = s.removeRegistration(clean, sub.ID)
		return err
	}
	s.markOn(ctx, a.ID)
	return nil
}

// Disable removes both subscriptions and everything kept for them. What is kept here goes
// whatever the servers answer; the first server failure is answered afterwards.
func (s *Service) Disable(ctx context.Context, account model.AccountID) error {
	if !s.acquireFirst(ctx) {
		return ctx.Err()
	}
	defer s.release()
	return s.disableHeld(ctx, account)
}

// disableHeld is Disable with the operation held. An address issued and not yet checked goes too.
func (s *Service) disableHeld(ctx context.Context, account model.AccountID) error {
	s.removeIssuedHeld(ctx, account)
	// The owner's word: what renewal kept of its failures and refusals is forgotten.
	_ = s.cfg.Store.ForgetPushRetry(ctx, account)
	r, ok := s.registrationOf(ctx, account)
	if !ok {
		return nil
	}
	var failure error
	note := func(err error) {
		if failure == nil {
			failure = err
		}
	}
	device, _, haveDevice, err := s.device(ctx)
	if err != nil {
		note(ErrStorage)
	}
	var access *RelayAccess
	if haveDevice {
		access = s.access(r.Relay, device)
	}
	// The registration goes first, so a renewal starting now (here or in another process) renews
	// nothing, and one under way takes back what it wrote (RenewIfDue).
	if s.cfg.Store.RemovePushRegistration(ctx, r.Relay.ID) != nil {
		note(ErrStorage)
	}
	// The method then, while the relay subscription is still there for it.
	if m := s.method(r.Method); m == nil {
		note(ErrUnsupported)
	} else if err := m.Remove(ctx, r.Handle, r.Account, access); err != nil {
		note(err)
	}
	if haveDevice {
		err := s.retrying(ctx, func() error { return s.cfg.Relay.Unsubscribe(ctx, r.Relay, device) })
		if err != nil && httpStatus(err) != 404 {
			note(err)
		}
	}
	if err := s.removeRegistration(ctx, r.Relay.ID); err != nil {
		note(err)
	}
	s.markOffIfNone(ctx, account)
	return failure
}

// AccountChanged takes the account as it is now (its name, its mail server) into its
// registration, which the notification extension reads. Nothing for one without push.
func (s *Service) AccountChanged(ctx context.Context, a model.Account) {
	if !s.acquireFirst(ctx) {
		return
	}
	defer s.release()
	_ = s.cfg.Store.UpdatePushAccount(ctx, a)
}

// MailboxChanged is the account now signed in to another mailbox (another user name or IMAP host):
// a subscription made on the old mail server is taken off it and made again on the new one, and
// every registration takes the account as it is now. Without this launch's device token, or for
// push through an issued address, the registration only takes the account: the next RenewAll finds
// the new server without the subscription and makes it there. A failure of the new server is
// answered, and the next RenewAll tries again.
func (s *Service) MailboxChanged(ctx context.Context, a model.Account) error {
	if !s.acquireFirst(ctx) {
		return ctx.Err()
	}
	defer s.release()
	// Other servers: what renewal kept of the old ones' failures and refusals no longer holds.
	_ = s.cfg.Store.ForgetPushRetry(ctx, a.ID)
	token := s.currentToken()
	var failed error
	for _, r := range s.registrationsOf(ctx, a.ID) {
		if _, addressed := s.method(r.Method).(AddressedMethod); addressed || token == nil {
			continue
		}
		if s.reestablishAs(ctx, r, a, token) {
			failed = errors.Join(failed, ErrDeferred)
		}
	}
	return errors.Join(failed, s.cfg.Store.UpdatePushAccount(ctx, a))
}

// ErrDeferred is push that could not be made again now, for a passing reason: it is tried again.
var ErrDeferred = errors.New("push: not made again yet")

// Renewed is how a RenewAll ended.
type Renewed struct {
	// Deferred: something could not be checked or restored for a passing reason (no token from
	// APNs yet this launch, the relay or the mail server not answering), so the caller asks again
	// soon rather than after its usual interval.
	Deferred bool
	// RetryAt is when the first account waiting after a passing failure may be tried again (zero
	// for none): the caller renews again from then on.
	RetryAt time.Time
}

// RenewAll checks that the relay still knows the device and each subscription, then moves every
// server-side subscription's expiry to a Lifetime from now, and sets push up for every account
// whose Notifications switch is on and has none (restore). The relay drops a device (and its
// subscriptions) when APNs refuses its token, a restored relay can lack either, and the mail
// server can lose a subscription: one either no longer has is made again from scratch, with this
// launch's token only. An account where that is refused is switched off, so its switch shows the
// truth; one that fails for a passing reason stays on and is tried again on the next run, which
// the answer's Deferred asks for.
func (s *Service) RenewAll(ctx context.Context) Renewed {
	ctx = model.BackgroundOf(ctx)
	if !s.acquire(ctx) {
		return Renewed{Deferred: true}
	}
	held := true
	defer func() {
		if held {
			s.release()
		}
	}()
	regs := s.registrations(ctx)
	if len(regs) == 0 {
		return Renewed{Deferred: s.restore(ctx, s.currentToken()), RetryAt: s.retryAt(ctx)}
	}
	s.cfg.Log.Info("push", "renewing", len(regs))
	device, token := s.checkedDevice(ctx)
	deferred := token == nil
	for _, r := range regs {
		if s.op.ownerWaiting() {
			// The owner's operation goes first; it may change the device, its token and the
			// registrations, so the renewal reads them again after it.
			s.release()
			if held = s.acquire(ctx); !held {
				return Renewed{Deferred: true}
			}
			var ok bool
			if r, ok = s.Registration(ctx, r.Relay.ID); !ok {
				continue
			}
			device, token = s.checkedDevice(ctx)
			deferred = deferred || token == nil
		}
		if ctx.Err() != nil {
			return Renewed{Deferred: true}
		}
		if s.checkOne(ctx, r, device, token) {
			deferred = true
		}
	}
	// The relay could not be asked (token nil while this launch has one): restore waits with the
	// rest, already deferred.
	if s.restore(ctx, token) {
		deferred = true
	}
	return Renewed{Deferred: deferred, RetryAt: s.retryAt(ctx)}
}

// checkOne is RenewAll's check of one registration: the relay still has its subscription (with
// this launch's token), the server side moved on, and push made again where either was lost and
// the account's wait is over. deferred: something could not be asked, or failed for a passing
// reason.
func (s *Service) checkOne(ctx context.Context, r Registration, device *relay.Device, token []byte) (deferred bool) {
	lost := false
	if token != nil {
		var unsure bool
		lost, unsure = s.isLost(ctx, r, device)
		deferred = deferred || unsure
	}
	if !lost {
		gone, unsure := s.renewedIsGone(ctx, r, device)
		deferred = deferred || unsure
		if gone {
			if _, addressed := s.method(r.Method).(AddressedMethod); addressed {
				// The owner's sender posts to that address: a new one would reach nobody.
				s.dropAddressed(ctx, r, device)
				return deferred
			}
			lost = true
		}
	}
	if lost && token != nil && s.due(ctx, r.Account.ID) && s.reestablish(ctx, r, token) {
		deferred = true
	}
	return deferred
}

// RenewIfDue renews the subscription's server side when its last renewal is RenewEvery old or
// more, as a push's arrival does: one caller across processes gets each renewal, and one that
// push switched off overtook leaves no server side behind. What renewal
// finds is left to RenewAll; this only moves the expiry on, so an account whose mail comes but
// whose app is never opened keeps its push.
func (s *Service) RenewIfDue(ctx context.Context, subscriptionID string) {
	now := s.cfg.Now()
	r, ok := s.Registration(ctx, subscriptionID)
	if !ok {
		return
	}
	m := s.method(r.Method)
	if m == nil {
		return
	}
	if claimed, err := s.cfg.Store.ClaimPushRenewal(ctx, subscriptionID, now, RenewEvery); err != nil || !claimed {
		return
	}
	var access *RelayAccess
	if device, _, ok, err := s.device(ctx); err == nil && ok {
		access = s.access(r.Relay, device)
	}
	_ = m.Renew(ctx, r.Handle, r.Account, now.Add(Lifetime), access)
	// Push switched off meanwhile (here or in another process) removed the registration before
	// its server side, so a renewal that wrote that side again finds it gone and takes it back.
	if _, still := s.Registration(ctx, subscriptionID); !still {
		_ = m.Remove(ctx, r.Handle, r.Account, access)
	}
}

// subscribed is a new relay subscription and the device it is on. A stored device the relay
// refuses (deleted after a bad APNs token, or an App Attest key it does not know) is registered
// again, once.
func (s *Service) subscribed(ctx context.Context, token []byte) (relay.Subscription, relay.Device, error) {
	device, fresh, err := s.registeredDevice(ctx, token)
	if err != nil {
		return relay.Subscription{}, relay.Device{}, err
	}
	sub, err := s.subscribe(ctx, device)
	if err == nil {
		return sub, device, nil
	}
	// A device the relay refuses is registered again; App Attest failing here is no word on it.
	if fresh || errors.Is(err, errAttestHere) || !(errors.Is(err, relay.ErrAttest) || isGoneAtRelay(err)) {
		return relay.Subscription{}, relay.Device{}, err
	}
	// The old device would go on pushing to the token beside the new one: it goes at the relay too.
	clean, cancel := cleanupContext(ctx)
	_ = s.cfg.Relay.RemoveDevice(clean, device)
	cancel()
	if err := s.forgetDevice(ctx); err != nil {
		return relay.Subscription{}, relay.Device{}, err
	}
	again, _, err := s.registeredDevice(ctx, token)
	if err != nil {
		return relay.Subscription{}, relay.Device{}, err
	}
	sub, err = s.subscribe(ctx, again)
	return sub, again, err
}

func (s *Service) subscribe(ctx context.Context, device relay.Device) (relay.Subscription, error) {
	keyID, err := s.cfg.Attest.KeyID(ctx)
	if err != nil {
		return relay.Subscription{}, attestFailed(err)
	}
	var sub relay.Subscription
	try := func() error {
		return s.retrying(ctx, func() error {
			challenge, err := s.cfg.Relay.Challenge(ctx)
			if err != nil {
				return err
			}
			assertion, err := s.cfg.Attest.Assert(ctx, keyID, challenge)
			if err != nil {
				return attestFailed(err)
			}
			sub, err = s.cfg.Relay.Subscribe(ctx, challenge, assertion, device)
			return err
		})
	}
	// An assertion the relay refuses (a challenge it lost in a restart) is asked again once with a
	// fresh challenge.
	err = try()
	if isRelayAttestRefusal(err) {
		err = try()
	}
	return sub, err
}

// registeredDevice is the relay device, registered (with an attestation) the first time; fresh
// when it was registered just now. A kept key App Attest will not attest (one another install
// made: the keychain outlives the app), or an attestation the relay refuses (a key it will not
// take, a challenge it lost), is tried again once with a fresh key and a fresh challenge.
func (s *Service) registeredDevice(ctx context.Context, token []byte) (relay.Device, bool, error) {
	device, _, ok, err := s.device(ctx)
	if err != nil {
		return relay.Device{}, false, err
	}
	if ok {
		return device, false, nil
	}
	device, err = s.registerDevice(ctx, token)
	if isUnusableKey(err) || isRelayAttestRefusal(err) {
		s.cfg.Attest.ForgetKey(ctx)
		device, err = s.registerDevice(ctx, token)
	}
	if err != nil {
		return relay.Device{}, false, err
	}
	if err := s.setDevice(ctx, device, token); err != nil {
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		_ = s.cfg.Relay.RemoveDevice(clean, device)
		return relay.Device{}, false, err
	}
	return device, true, nil
}

// registerDevice registers the device at the relay with an attestation of the attester's key.
func (s *Service) registerDevice(ctx context.Context, token []byte) (relay.Device, error) {
	keyID, err := s.cfg.Attest.KeyID(ctx)
	if err != nil {
		return relay.Device{}, fmt.Errorf("%w: %w", relay.ErrAttest, err)
	}
	var device relay.Device
	err = s.retrying(ctx, func() error {
		challenge, err := s.cfg.Relay.Challenge(ctx)
		if err != nil {
			return err
		}
		attestation, err := s.cfg.Attest.Attest(ctx, keyID, challenge)
		if err != nil {
			return fmt.Errorf("%w: %w", relay.ErrAttest, err)
		}
		device, err = s.cfg.Relay.RegisterDevice(ctx, keyID, attestation, challenge, token, s.cfg.Environment)
		return err
	})
	return device, err
}

// held asks the relay for the pending body until match takes it. A 429 skips that poll; polling
// goes on to the deadline.
func (s *Service) held(ctx context.Context, sub relay.Subscription, device relay.Device, match func([]byte) (string, bool)) (string, error) {
	deadline := time.Now().Add(s.cfg.Timing.VerifyWithin)
	for range maxPolls {
		body, err := s.cfg.Relay.PendingBody(ctx, sub, device)
		if err != nil && !errors.Is(err, relay.ErrRateLimited) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", err
		}
		if body != nil {
			if found, ok := match(body); ok {
				return found, nil
			}
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			break
		}
		if err := sleep(ctx, s.cfg.Timing.Poll); err != nil {
			return "", err
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", relay.ErrTimeout
}

// startRenewals makes the subscription's renewals claimable from now on. Where its mail starts
// is the push mark's business: the mailbox is not asked.
func (s *Service) startRenewals(ctx context.Context, subscriptionID string) error {
	if err := s.cfg.Store.StartPushRenewals(ctx, subscriptionID); err != nil {
		return ErrStorage
	}
	return nil
}

// retrying runs a relay call, waiting and trying again (a bounded number of times) when rate
// limited.
func (s *Service) retrying(ctx context.Context, call func() error) error {
	waits := s.cfg.Timing.Backoffs
	for {
		err := call()
		if !errors.Is(err, relay.ErrRateLimited) || len(waits) == 0 {
			return err
		}
		if err := sleep(ctx, waits[0]); err != nil {
			return err
		}
		waits = waits[1:]
	}
}

// sleep waits d, or until ctx ends (its error).
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cleanupContext is ctx without its cancel, for undoing what a cancelled step made, bounded.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupWithin)
}

// offering is the first method that offers push for the account; never an addressed one, which
// the owner chooses by asking for an address.
func (s *Service) offering(ctx context.Context, a model.Account) Method {
	for _, m := range s.cfg.Methods {
		if _, addressed := m.(AddressedMethod); addressed {
			continue
		}
		if m.Offers(ctx, a) {
			return m
		}
	}
	return nil
}

// method is the method of kind; nil when this build has none.
func (s *Service) method(kind string) Method {
	for _, m := range s.cfg.Methods {
		if m.Kind() == kind {
			return m
		}
	}
	return nil
}

// setup is what a method needs to set up the server side of sub.
func (s *Service) setup(a model.Account, sub relay.Subscription, device relay.Device, address *Address) Setup {
	return Setup{
		Account: a, Subscription: sub, DeviceClientID: device.ID, Until: s.cfg.Now().Add(Lifetime),
		AwaitHeld: func(ctx context.Context, match func([]byte) (string, bool)) (string, error) {
			return s.held(ctx, sub, device, match)
		},
		KeepSecret: func(secret []byte) error {
			if s.cfg.Secrets.Set(secretsKey+sub.ID, model.NewSecret(base64.StdEncoding.EncodeToString(secret))) != nil {
				return ErrStorage
			}
			return nil
		},
		Relay: s.access(sub, device), Address: address,
	}
}

// access is the relay as device, for a method's own routes of sub.
func (s *Service) access(sub relay.Subscription, device relay.Device) *RelayAccess {
	client := s.cfg.Relay
	return &RelayAccess{Subscription: sub, Call: func(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
		return client.DeviceCall(ctx, device, method, path, body)
	}}
}

// markOn starts the account's push mark at its newest Inbox mail, unless it has one: what is in
// the Inbox now is not announced by a push.
func (s *Service) markOn(ctx context.Context, account model.AccountID) {
	if on, err := s.cfg.Store.HasMark(ctx, account, store.MarkPushes); err == nil && !on {
		_ = s.cfg.Store.MarkNewest(ctx, account, store.MarkPushes, s.cfg.Now())
	}
}

// markOffIfNone forgets the account's push mark once no registration of it is left.
func (s *Service) markOffIfNone(ctx context.Context, account model.AccountID) {
	if _, ok := s.registrationOf(ctx, account); !ok {
		_ = s.cfg.Store.ForgetMark(ctx, account, store.MarkPushes)
	}
}
