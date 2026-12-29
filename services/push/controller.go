// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/store"
)

const (
	// Lifetime is a server-side subscription's life where it lapses; renewals move it on.
	Lifetime = 7 * 24 * time.Hour
	// RenewEvery is how often at most a push's arrival renews its subscription (RenewIfDue).
	RenewEvery = 12 * time.Hour
	// renewBackOff is how long after a failed renewal a push's arrival tries it again, for a
	// failure that may pass by itself; one that will not (a sign-in refused) waits RenewEvery.
	renewBackOff = 30 * time.Minute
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
	Relay *relay.Client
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
	// Behind runs the owner's push work behind the answer (Want, the device's token, an account's
	// change); nil is a Behind of the service's own, halted at Close.
	Behind *model.Behind
	// Told is told each account's push as it changes (the push broadcast); nil tells nobody.
	Told func(StateChange)
	// Fault is told a fault of ours (the relay's refusal of the app, the relay failing);
	// nil tells nobody.
	Fault *fault.Reporter
	// after, when set (by tests), takes the place of the verification's timers (its window,
	// VerifyWithin, and the pause between polls, Poll): time.After.
	after func(kind verifyWait, d time.Duration) <-chan time.Time
}

// verifyWait is a kind of wait the verification makes.
type verifyWait int

const (
	// waitPoll is the pause between two asks for the verification body.
	waitPoll verifyWait = iota
	// waitVerify is the mail server's time to send its verification.
	waitVerify
)

// after fires once the verification's wait of kind k, d long, has passed (Config.after).
func (s *Service) after(k verifyWait, d time.Duration) <-chan time.Time {
	if s.cfg.after != nil {
		return s.cfg.after(k, d)
	}
	return time.After(d)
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
	// CoversFolders is whether the server side wakes the phone for the alerting folders too.
	CoversFolders bool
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
	// quit ends at Close: the background work that is not bound to a push's budget ends with it.
	quit context.Context
	stop context.CancelFunc
	// checking is the accounts a check started by mail runs for (under mu).
	checking map[model.AccountID]bool
	// unreadable is the subscriptions whose registration did not read and was logged (readable).
	unreadable sync.Map
	// wishes is the owner's wishes being carried out (Want), per account (under mu).
	wishes map[model.AccountID]*wish
	// awaitingToken is the accounts whose wish for push failed for want of this launch's token,
	// carried out again when it comes (under mu).
	awaitingToken map[model.AccountID]model.Account
	// cut is the wishes a suspension cut short, carried out again at the return (Resume; under mu).
	cut map[model.AccountID]cutWish
}

// Close has Received start no more renewals or refreshes and waits for those it started, each
// ending by its push's budget, and ends a check mail started (MailAdded) at once: the engine
// closes the store after it.
func (s *Service) Close() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.stop()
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
	if cfg.Behind == nil {
		cfg.Behind = &model.Behind{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	quit, stop := context.WithCancel(context.Background())
	return &Service{cfg: cfg, tried: map[model.AccountID]string{}, quit: quit, stop: stop,
		checking: map[model.AccountID]bool{}, wishes: map[model.AccountID]*wish{},
		awaitingToken: map[model.AccountID]model.Account{}, cut: map[model.AccountID]cutWish{}}
}

// acquire waits for the operation running to end, and for those waiting before it; false when ctx
// ended first. Only background work takes it: the owner's calls hand theirs behind (later).
func (s *Service) acquire(ctx context.Context) bool { return s.op.take(ctx) }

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
	_, ok, _ := s.registrationOf(ctx, account)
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

// Registration is the subscription's registration; false when no account has it, ErrStorage
// when the store cannot be read.
func (s *Service) Registration(ctx context.Context, subscriptionID string) (Registration, bool, error) {
	r, ok, err := s.cfg.Store.PushRegistration(ctx, subscriptionID)
	if err != nil {
		s.cfg.Log.Warn("push registration", "error", err)
		return Registration{}, false, ErrStorage
	}
	if !ok {
		return Registration{}, false, nil
	}
	reg, ok := asRegistration(r)
	return reg, ok, nil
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

// SetDeviceToken takes the APNs token, from every launch: it is this launch's token at once, and
// the relay is told behind the answer. A registered device whose token changed tells the relay; a
// failure there is tried again on the next call. A device the relay no longer knows is forgotten,
// and the next Enable registers it again.
func (s *Service) SetDeviceToken(ctx context.Context, token []byte) {
	s.mu.Lock()
	s.token = bytes.Clone(token)
	s.mu.Unlock()
	s.later(ctx, s.tellRelayToken)
	s.wishesAwaitingToken(ctx)
}

// tellRelayToken tells the relay this launch's token, with push's slot held.
func (s *Service) tellRelayToken(ctx context.Context) {
	if !s.acquire(ctx) {
		return
	}
	defer s.release()
	token := s.currentToken()
	device, stored, ok, err := s.device(ctx)
	if err != nil {
		s.cfg.Log.Warn("push device token", "step", "device", "error", err)
	}
	if err != nil || !ok || token == nil || bytes.Equal(stored, token) {
		return
	}
	err = s.retrying(ctx, func() error { return s.cfg.Relay.UpdateToken(ctx, token, device) })
	switch {
	case err == nil:
		if err := s.cfg.Store.SetPushDevice(ctx, store.PushDevice{ID: device.ID, Token: token}); err != nil {
			s.cfg.Log.Warn("push device token", "step", "store", "error", err.Error())
		}
	case isGoneAtRelay(err):
		if err := s.forgetDevice(ctx); err != nil {
			s.cfg.Log.Warn("push device token", "step", "forget", "error", err.Error())
		}
	default:
		s.cfg.Log.Warn("push device token", "step", "relay", "error", err.Error())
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
func (s *Service) Enable(ctx context.Context, a model.Account) (err error) {
	defer func() { s.reportFault(err) }()
	if !s.acquire(ctx) {
		return ctx.Err()
	}
	defer s.release()
	// An account turned off on this device is synced nowhere here: its push waits until it is on.
	if off, err := s.cfg.Store.IsAccountOff(ctx, a.ID); err != nil {
		return ErrStorage
	} else if off {
		return nil
	}
	// The owner's word: a refusal renewal kept no longer holds.
	s.forgetRetry(ctx, a.ID)
	if issued, ok := s.issued(ctx, a.ID); ok {
		return s.enableIssued(ctx, a, issued)
	}
	if _, ok, err := s.registrationOf(ctx, a.ID); err != nil {
		return ErrStorage
	} else if ok {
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
		reg := s.folded(ctx, Registration{Account: a, Relay: sub, Method: m.Kind(), Handle: made}, s.access(sub, device))
		handle = reg.Handle
		if err := s.save(ctx, reg); err != nil {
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
func (s *Service) Disable(ctx context.Context, account model.AccountID) (err error) {
	defer func() { s.reportFault(err) }()
	if !s.acquire(ctx) {
		return ctx.Err()
	}
	defer s.release()
	return s.disableHeld(ctx, account)
}

// disableHeld is Disable with the operation held. An address issued and not yet checked goes too.
func (s *Service) disableHeld(ctx context.Context, account model.AccountID) error {
	s.removeIssuedHeld(ctx, account)
	// The owner's word: what renewal kept of its failures and refusals is forgotten.
	s.forgetRetry(ctx, account)
	r, ok, err := s.registrationOf(ctx, account)
	if err != nil {
		return ErrStorage
	}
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

// forgetRetry forgets what renewal kept of the account's failures and refusals; a store that
// will not is logged.
func (s *Service) forgetRetry(ctx context.Context, account model.AccountID) {
	if err := s.cfg.Store.ForgetPushRetry(ctx, account); err != nil {
		s.cfg.Log.Warn("push retry", "account", string(account), "step", "forget", "error", err)
	}
}

// AccountChanged takes the account as it is now (its name, its mail server) into its
// registration, which the notification extension reads, behind the answer. Nothing for one
// without push.
func (s *Service) AccountChanged(ctx context.Context, a model.Account) {
	s.later(ctx, func(ctx context.Context) {
		if !s.acquire(ctx) {
			return
		}
		defer s.release()
		_ = s.cfg.Store.UpdatePushAccount(ctx, s.latest(ctx, a))
	})
}

// latest is the account as the store has it when the work behind an answer runs: that work starts
// in no order, so each takes the owner's last change from the store and never the account it was
// given; a where the store cannot say.
func (s *Service) latest(ctx context.Context, a model.Account) model.Account {
	if n, err := s.cfg.Store.Account(ctx, a.ID); err == nil {
		return n
	}
	return a
}

// MailboxChanged is the account now signed in to another mailbox (another user name or IMAP host),
// carried out behind the answer: a subscription made on the old mail server is taken off it and
// made again on the new one, and every registration takes the account as it is now. Without this
// launch's device token, or for push through an issued address, the registration only takes the
// account: the next RenewAll finds the new server without the subscription and makes it there. An
// account with push is told how it ended (Config.Told); a failure of the new server is tried again
// by the next RenewAll.
func (s *Service) MailboxChanged(ctx context.Context, a model.Account) {
	s.later(ctx, func(ctx context.Context) {
		had, err := s.mailboxChanged(ctx, a)
		if !had {
			return
		}
		s.tellResult(a.ID, s.IsEnabled(ctx, a.ID), err)
	})
}

// mailboxChanged is MailboxChanged's work, with push's slot held: had is whether the account had
// push.
func (s *Service) mailboxChanged(ctx context.Context, a model.Account) (had bool, err error) {
	if !s.acquire(ctx) {
		return false, ctx.Err()
	}
	defer s.release()
	a = s.latest(ctx, a)
	// Other servers: what renewal kept of the old ones' failures and refusals no longer holds.
	s.forgetRetry(ctx, a.ID)
	token := s.currentToken()
	regs, err := s.registrationsOf(ctx, a.ID)
	if err != nil {
		return true, ErrStorage
	}
	var failed error
	for _, r := range regs {
		if _, addressed := s.method(r.Method).(AddressedMethod); addressed || token == nil {
			continue
		}
		if s.reestablishAs(ctx, r, a, token) {
			failed = errors.Join(failed, ErrDeferred)
		}
	}
	return len(regs) > 0, errors.Join(failed, s.cfg.Store.UpdatePushAccount(ctx, a))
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
	defer s.release()
	regs, err := s.registrations(ctx)
	if err != nil {
		return Renewed{Deferred: true, RetryAt: s.retryAt(ctx)}
	}
	if len(regs) == 0 {
		return Renewed{Deferred: s.restore(ctx, s.currentToken()), RetryAt: s.retryAt(ctx)}
	}
	s.cfg.Log.Info("push", "renewing", len(regs))
	device, token := s.checkedDevice(ctx)
	deferred := token == nil
	for _, r := range regs {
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
	r, ok, err := s.Registration(ctx, subscriptionID)
	if err != nil || !ok {
		return
	}
	m := s.method(r.Method)
	if m == nil {
		return
	}
	claimed, err := s.cfg.Store.ClaimPushRenewal(ctx, subscriptionID, now, RenewEvery)
	if err != nil {
		s.cfg.Log.Warn("push renewal", "account", string(r.Account.ID), "step", "claim", "error", err)
	}
	if err != nil || !claimed {
		return
	}
	var access *RelayAccess
	if device, _, ok, err := s.device(ctx); err == nil && ok {
		access = s.access(r.Relay, device)
	}
	renewed, cause := m.Renew(ctx, r.Handle, r.Account, now.Add(Lifetime), access)
	// What follows is written whatever the push's deadline left: the renewal is over.
	settle := context.WithoutCancel(ctx)
	if renewed == Unknown {
		s.logRenewal(r, cause)
		s.backOff(settle, r, now, cause)
	}
	// Push switched off meanwhile (here or in another process) removed the registration before
	// its server side, so a renewal that wrote that side again finds it gone and takes it back.
	if _, still, err := s.Registration(settle, subscriptionID); err == nil && !still {
		_ = m.Remove(ctx, r.Handle, r.Account, access)
		return
	}
	// The alerting folders are told again too, as RenewAll tells them: what a method keeps for
	// them lapses with the subscription (the worker's entry), and a phone only pushes wake renews here.
	if renewed != Kept || !s.acquire(ctx) {
		return
	}
	defer s.release()
	// Read again under the lock: an alert switched meanwhile has told the folders and kept its handle.
	if r, still, err := s.Registration(ctx, subscriptionID); err == nil && still {
		if told := s.folded(ctx, r, access); told.Handle != r.Handle || told.CoversFolders != r.CoversFolders {
			_ = s.save(ctx, told)
		}
	}
}

// backOff gives back the claim of a renewal made at now that failed with cause: an arrival
// renewBackOff on tries again, but a cause that will not pass by itself (lasting) keeps the whole
// claim, so a refused password is not sent again on each push.
func (s *Service) backOff(ctx context.Context, r Registration, now time.Time, cause error) {
	if lasting(cause) {
		return
	}
	err := s.cfg.Store.ReleasePushRenewal(ctx, r.Relay.ID, now, now.Add(renewBackOff-RenewEvery))
	if err != nil {
		s.cfg.Log.Warn("push renewal", "account", string(r.Account.ID), "step", "release", "error", err)
	}
}

// lasting is whether a renewal's failure will not pass by itself: the sign-in refused or not to be
// made (the owner mends it), or the device unknown at the relay (the next RenewAll mends it).
func lasting(cause error) bool {
	for _, target := range []error{ErrSignIn, ErrNoRelayAccess, accounts.ErrNeedsSignIn, accounts.ErrNoPassword,
		imap.ErrAuthenticationFailed} {
		if errors.Is(cause, target) {
			return true
		}
	}
	return false
}

// subscribed is a new relay subscription and the device it is on. A stored device the relay
// no longer knows (deleted after a bad APNs token) is registered again, once. A refusal of the
// app says nothing of the device, which is kept.
func (s *Service) subscribed(ctx context.Context, token []byte) (relay.Subscription, relay.Device, error) {
	device, fresh, err := s.registeredDevice(ctx, token)
	if err != nil {
		return relay.Subscription{}, relay.Device{}, err
	}
	sub, err := s.subscribe(ctx, device)
	if err == nil {
		return sub, device, nil
	}
	if fresh || !isGoneAtRelay(err) {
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
	var sub relay.Subscription
	err := s.retrying(ctx, func() error {
		var err error
		sub, err = s.cfg.Relay.Subscribe(ctx, device)
		return err
	})
	return sub, err
}

// registeredDevice is the relay device, registered the first time; fresh when it was registered
// just now.
func (s *Service) registeredDevice(ctx context.Context, token []byte) (relay.Device, bool, error) {
	device, _, ok, err := s.device(ctx)
	if err != nil {
		return relay.Device{}, false, err
	}
	if ok {
		return device, false, nil
	}
	err = s.retrying(ctx, func() error {
		var err error
		device, err = s.cfg.Relay.RegisterDevice(ctx, token, s.cfg.Environment)
		return err
	})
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

// held asks the relay for the pending body until match takes it. A 429 skips that poll; polling
// goes on to the deadline, with one last poll once it has passed.
func (s *Service) held(ctx context.Context, sub relay.Subscription, device relay.Device, match func([]byte) (string, bool)) (string, error) {
	expired := s.after(waitVerify, s.cfg.Timing.VerifyWithin)
	last := false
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
		if last || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-expired:
			last = true
		case <-s.after(waitPoll, s.cfg.Timing.Poll):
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
	if _, ok, err := s.registrationOf(ctx, account); err == nil && !ok {
		_ = s.cfg.Store.ForgetMark(ctx, account, store.MarkPushes)
	}
}

// AlertsChanged tells the account's push the folders whose new mail alerts, as they are now. A
// method that could not be told keeps what it had; the next renewal tells it again.
func (s *Service) AlertsChanged(ctx context.Context, account model.AccountID) error {
	if !s.acquire(ctx) {
		return ctx.Err()
	}
	defer s.release()
	device, _, ok, err := s.device(ctx)
	if err != nil {
		return ErrStorage
	}
	regs, err := s.registrationsOf(ctx, account)
	if err != nil {
		return ErrStorage
	}
	for _, r := range regs {
		if _, telling := s.method(r.Method).(FolderMethod); !telling {
			continue
		}
		var access *RelayAccess
		if ok {
			access = s.access(r.Relay, device)
		}
		if told := s.folded(ctx, r, access); told.Handle != r.Handle || told.CoversFolders != r.CoversFolders {
			if err := s.save(ctx, told); err != nil {
				return err
			}
		}
	}
	return nil
}

// TellAlerts is AlertsChanged in the background, so the owner's switch answers at once; it ends
// within tellLimit, or at Close.
func (s *Service) TellAlerts(account model.AccountID) {
	s.beside(func() {
		ctx, cancel := context.WithTimeout(s.quit, tellLimit)
		defer cancel()
		_ = s.AlertsChanged(ctx, account)
	})
}

// tellLimit is the longest telling a push method the alerting folders may take.
const tellLimit = 2 * time.Minute

// CoversFolders is whether the account's push wakes the phone for its alerting folders too: every
// registration's server side covers them, or needs no telling (it wakes it for every folder).
func (s *Service) CoversFolders(ctx context.Context, account model.AccountID) bool {
	regs, err := s.registrationsOf(ctx, account)
	if err != nil {
		return false
	}
	for _, r := range regs {
		if _, telling := s.method(r.Method).(FolderMethod); telling && !r.CoversFolders {
			return false
		}
	}
	return len(regs) > 0
}

// folded is r after its method, when it is a FolderMethod, was told the account's alerting
// folders: the handle it answered and whether it covers them. A failure answers r as it was.
func (s *Service) folded(ctx context.Context, r Registration, access *RelayAccess) Registration {
	m, ok := s.method(r.Method).(FolderMethod)
	if !ok {
		return r
	}
	folders, err := s.alerting(ctx, r.Account.ID)
	if err != nil {
		return r
	}
	next, covered, err := m.SetFolders(ctx, r.Handle, r.Account, folders, access)
	if err != nil || next == "" {
		return r
	}
	r.Handle, r.CoversFolders = next, covered
	return r
}

// alerting is the account's folders besides the Inbox whose new mail alerts.
func (s *Service) alerting(ctx context.Context, account model.AccountID) ([]model.Folder, error) {
	ids, err := s.cfg.Store.AlertFolders(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]model.Folder, 0, len(ids))
	for _, id := range ids {
		f, err := s.cfg.Store.Folder(ctx, id)
		if errors.Is(err, store.ErrNoSuchFolder) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}
