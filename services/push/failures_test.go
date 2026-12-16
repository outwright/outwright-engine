// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/diagnostics"
)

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
func (w *warnings) WithGroup(string) slog.Handler      { return w }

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

// An assertion that fails while push is made again is journaled with the platform's code, from
// the attester to the journal, and logged with its account.
func TestAnAttestFailureWhileRenewingIsJournaledAndLogged(t *testing.T) {
	g, _, j, w := observedRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	g.service.RenewAll(ctx)
	codes := pushCodes(t, j, g.account.ID)
	if len(codes) != 1 || codes[0] != "renew.attest.assert.server_unavailable" {
		t.Fatalf("journaled %v", codes)
	}
	if w.named(g.account.ID) != 1 {
		t.Fatalf("logged %d", w.named(g.account.ID))
	}
}

// A failure that carries no attester's code is journaled by its cause.
func TestARenewalFailureIsJournaledByItsCause(t *testing.T) {
	g, server, j, _ := observedRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	server.setDown(ErrNotSetUp)
	g.service.RenewAll(ctx)
	if codes := pushCodes(t, j, g.account.ID); len(codes) != 1 || codes[0] != "renew.not_set_up" {
		t.Fatalf("journaled %v", codes)
	}
}

// Renewal waiting for this launch's token has not failed: nothing is journaled.
func TestWaitingForTheTokenIsNoFailure(t *testing.T) {
	g, _, j, w := observedRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.RenewAll(ctx)
	if codes := pushCodes(t, j, g.account.ID); len(codes) != 0 || w.named(g.account.ID) != 0 {
		t.Fatalf("journaled %v", codes)
	}
}

// A key the system no longer has (DeviceCheck's invalidKey) leaves the relay's device tied to a key
// nobody holds: the device is registered again with a fresh key, and push is made.
func TestAnInvalidKeyRegistersTheDeviceAgain(t *testing.T) {
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	g.attester.FailAssertsUntilForgotten(errors.New("the assertion failed [attest.assert.invalid_key]"))
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	if keys := g.relay.registeredKeys(); len(keys) != 2 {
		t.Fatalf("keys %v", keys)
	}
}

// A key kept from another install of the app (the keychain outlives a reinstall) is one this
// install's App Attest refuses, with a code other than invalidKey: the key is dropped and a fresh
// one attested, and push is made, in the same go.
func TestAKeyThisInstallWillNotAttestIsReplaced(t *testing.T) {
	for _, reason := range []string{"invalid_input", "invalid_key", "unknown_system_failure", "other"} {
		t.Run(reason, func(t *testing.T) {
			g, server := jmapRig(t)
			g.must(g.store.SetNotifies(ctx, g.account.ID, true))
			g.include(true)
			g.service.SetDeviceToken(ctx, token)
			g.attester.FailAttestsUntilForgotten(errors.New("the attestation failed [attest.attest." + reason + "]"))
			g.must(g.service.Enable(ctx, g.account))
			expectActive(t, g, server, []model.AccountID{g.account.ID})
			if g.attester.Forgotten() != 1 {
				t.Fatalf("the key was forgotten %d times", g.attester.Forgotten())
			}
		})
	}
}

// A kept key App Attest will not assert with, whatever its code, leaves the relay's device tied
// to a key that is no use: the device is registered again with a fresh key, and push is made.
func TestAKeyThatWillNotAssertRegistersTheDeviceAgain(t *testing.T) {
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	g.attester.FailAssertsUntilForgotten(errors.New("the assertion failed [attest.assert.invalid_input]"))
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	if keys := g.relay.registeredKeys(); len(keys) != 2 {
		t.Fatalf("keys %v", keys)
	}
}

// A fresh key App Attest refuses too is not replaced again: registration is tried twice at most,
// and its failure stands.
func TestAFreshKeyRefusedTooEndsTheRegistration(t *testing.T) {
	g, _ := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.attester.FailAttests(errors.New("the attestation failed [attest.attest.invalid_input]"))
	if err := g.service.Enable(ctx, g.account); err == nil {
		t.Fatal("push was made")
	}
	if g.attester.Attested() != 2 || g.attester.Forgotten() != 1 {
		t.Fatalf("attested %d, forgotten %d", g.attester.Attested(), g.attester.Forgotten())
	}
}

// A device registered again for a key that will not assert is the only one the relay keeps: the
// old one is removed there, so it pushes no more.
func TestTheDeviceRegisteredAgainReplacesTheOldAtTheRelay(t *testing.T) {
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	g.attester.FailAssertsUntilForgotten(errors.New("the assertion failed [attest.assert.invalid_input]"))
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	if tokens := g.relay.tokens(); len(tokens) != 1 {
		t.Fatalf("the relay holds %d devices", len(tokens))
	}
}

// An assertion App Attest refuses for a reason that names no wait (a system failure, an error of
// no kind it names) is mended in the try like a key it will not take: the device is registered
// again with a fresh key, and push is made.
func TestAnAssertionRefusedForAnotherReasonGetsAFreshKey(t *testing.T) {
	for _, reason := range []string{"unknown_system_failure", "other"} {
		t.Run(reason, func(t *testing.T) {
			g, server := jmapRig(t)
			g.must(g.store.SetNotifies(ctx, g.account.ID, true))
			g.include(true)
			g.service.SetDeviceToken(ctx, token)
			g.must(g.service.Enable(ctx, g.account))
			g.must(g.service.Disable(ctx, g.account.ID))
			g.attester.FailAssertsUntilForgotten(errors.New("the assertion failed [attest.assert." + reason + "]"))
			g.service.RenewAll(ctx)
			expectActive(t, g, server, []model.AccountID{g.account.ID})
			if len(g.relay.registeredKeys()) != 2 {
				t.Fatalf("keys %v", g.relay.registeredKeys())
			}
		})
	}
}

// App Attest not offered here (featureUnsupported) when asserting is no fault of the key: the
// device and its key stay.
func TestAnAssertionNotOfferedHereKeepsTheDevice(t *testing.T) {
	g, _ := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.feature_unsupported]"))
	g.service.RenewAll(ctx)
	if g.attester.Forgotten() != 0 || len(g.relay.registeredKeys()) != 1 {
		t.Fatalf("forgotten %d, keys %v", g.attester.Forgotten(), g.relay.registeredKeys())
	}
}

// A relay that refuses the first assertion for a device registered just now (a challenge it lost
// in a restart) is asked again with a fresh challenge in the same try: push is made.
func TestARelayRefusingOneAssertionIsAskedAgainAtOnce(t *testing.T) {
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.relay.refuseOnce("POST", "subscriptions", 403)
	g.must(g.service.Enable(ctx, g.account))
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// A key that cannot be kept in the keychain for want of the entitlement never will be: push is
// refused; a keychain locked before the first unlock is waited out.
func TestTheKeychainIsWaitedForOnlyWhileLocked(t *testing.T) {
	cases := map[string]bool{"keychain_-25308": true, "keychain_-34018": false}
	for reason, waits := range cases {
		t.Run(reason, func(t *testing.T) {
			g, _ := jmapRig(t)
			g.must(g.store.SetNotifies(ctx, g.account.ID, true))
			g.include(true)
			g.service.SetDeviceToken(ctx, token)
			g.attester.FailKeyID(errors.New("the keychain answered [attest.key." + reason + "]"))
			g.service.RenewAll(ctx)
			g.attester.FailKeyID(nil)
			g.clock.advance(FirstWait)
			g.service.RenewAll(ctx)
			if g.service.IsEnabled(ctx, g.account.ID) != waits {
				t.Fatalf("on %v, want %v", g.service.IsEnabled(ctx, g.account.ID), waits)
			}
		})
	}
}

// App Attest not offered here (featureUnsupported) is no fault of the key: it is kept.
func TestAnAttestationNotOfferedHereKeepsTheKey(t *testing.T) {
	g, _ := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.attester.FailAttestsUntilForgotten(errors.New("the attestation failed [attest.attest.feature_unsupported]"))
	if err := g.service.Enable(ctx, g.account); err == nil {
		t.Fatal("push was made")
	}
	if g.attester.Forgotten() != 0 {
		t.Fatalf("forgotten %d", g.attester.Forgotten())
	}
}

// App Attest not reachable now (Apple's server, or no answer in time) says nothing about the key:
// it is kept, and the failure stands.
func TestAnAttestationThatCannotBeMadeNowKeepsTheKey(t *testing.T) {
	for _, reason := range []string{"server_unavailable", "timeout"} {
		t.Run(reason, func(t *testing.T) {
			g, _ := jmapRig(t)
			g.must(g.store.SetNotifies(ctx, g.account.ID, true))
			g.include(true)
			g.service.SetDeviceToken(ctx, token)
			g.attester.FailAttestsUntilForgotten(errors.New("the attestation failed [attest.attest." + reason + "]"))
			if err := g.service.Enable(ctx, g.account); err == nil {
				t.Fatal("push was made")
			}
			if g.attester.Forgotten() != 0 || g.attester.Attested() != 1 {
				t.Fatalf("forgotten %d, attested %d", g.attester.Forgotten(), g.attester.Attested())
			}
		})
	}
}

// The attester's code is read from the end of an error's text, whatever wraps it.
func TestTheAttestersCodeIsRead(t *testing.T) {
	coded := errors.New("the assertion failed [attest.assert.invalid_key]")
	cases := map[error]string{
		coded:                             "attest.assert.invalid_key",
		errors.Join(errAttestHere, coded): "attest.assert.invalid_key",
		errors.New("[attest.key.keychain_-25308]"): "attest.key.keychain_-25308",
		errors.New("no code"):                      "",
		errors.New("[attest.assert.Invalid Key]"):  "",
		errors.New("[other.code]"):                 "",
		errors.New("[attest.assert.x] and more"):   "",
		relay.ErrAttest:                            "",
		nil:                                        "",
	}
	for err, want := range cases {
		if got := attestCode(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}
