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
	g.must(g.service.SetIncluded(ctx, true))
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
	g.must(g.service.SetIncluded(ctx, true))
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
