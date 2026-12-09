// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// The daemon on the Mac has every service the Mac gives: alerts, peer checks, the keychain,
// notifications, the browser, finding a device nearby and the locale. App Attest is the phone's.
func TestTheMacGivesTheDaemonEveryService(t *testing.T) {
	for _, team := range []string{"", "ABCDE12345"} {
		p := Services(team)
		if p.Alert == nil || p.Peers == nil || p.Secrets == nil || p.Notify == nil || p.Browser == nil ||
			p.Neighbours == nil || p.Locale == nil {
			t.Errorf("team %q: a service is missing: %+v", team, p)
		}
		if p.Attest != nil {
			t.Errorf("team %q: App Attest on the Mac", team)
		}
	}
}

// A key or service the keychain cannot hold is refused on every call before the keychain is
// asked: a read, a write and a removal alike.
func TestEveryKeychainCallRefusesAKeyItCannotHold(t *testing.T) {
	cases := []struct {
		service, key string
	}{
		{"app.outwright.daemon.test", ""},
		{"app.outwright.daemon.test", "a\x00b"},
		{"", "imap/a1"},
		{"app\x00outwright", "imap/a1"},
	}
	for _, c := range cases {
		k := keychain{service: c.service}
		if _, ok, err := k.Get(c.key); ok || !errors.Is(err, platform.ErrSecretKey) {
			t.Errorf("get %q/%q: %v %v", c.service, c.key, ok, err)
		}
		if err := k.Set(c.key, model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
			t.Errorf("set %q/%q: %v", c.service, c.key, err)
		}
		if err := k.Remove(c.key); !errors.Is(err, platform.ErrSecretKey) {
			t.Errorf("remove %q/%q: %v", c.service, c.key, err)
		}
	}
}

// A device announced with a context that has already ended is not announced: the context's error
// comes back, not a timeout ten seconds on.
func TestAnAnnouncementWithAnEndedContextEndsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (Neighbours{}).Advertise(ctx, "000000000001", 4242)
	if !errors.Is(err, context.Canceled) {
		var dnssd *DNSSDError
		if errors.As(err, &dnssd) {
			t.Skipf("mDNSResponder refused the registration: %d", dnssd.Code)
		}
		t.Fatalf("got %v", err)
	}
}
