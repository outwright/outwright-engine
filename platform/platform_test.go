// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"errors"
	"strings"
	"testing"
)

type fixedLocale string

func (l fixedLocale) Locale() string { return string(l) }

type fixedDevice string

func (d fixedDevice) Name() string { return string(d) }

// TestThePlatformSeams is what the services hand the engine: only web addresses open, the locale
// is the one given or the environment's, and a device always has a name that is not the loopback's.
func TestThePlatformSeams(t *testing.T) {
	if !t.Run("only web addresses are opened", func(t *testing.T) {
		for _, ok := range []string{"https://login.example.org/authorize?x=1", "http://127.0.0.1:4711/", "http://localhost/", "http://[::1]:80/"} {
			if err := CheckWebAddress(ok); err != nil {
				t.Errorf("%s: %v", ok, err)
			}
		}
		for _, refused := range []string{
			"http://example.org/", "file:///etc/passwd", "javascript:alert(1)", "outwright://x", "https:///nohost",
			"https://user:pw@example.org/", "", "ftp://example.org/", "x-apple.systempreferences:", "%zz",
		} {
			if err := CheckWebAddress(refused); !errors.Is(err, ErrNotWebAddress) {
				t.Errorf("%q opened: %v", refused, err)
			}
		}
	}) {
		return
	}

	if !t.Run("the locale is the composition's, else the environment's as a BCP 47 tag", func(t *testing.T) {
		if got := (Services{Locale: fixedLocale("sv-SE")}).LocaleService().Locale(); got != "sv-SE" {
			t.Fatalf("given sv-SE, got %q", got)
		}
		if _, ok := (Services{}).LocaleService().(EnvLocale); !ok {
			t.Fatal("with none given, not the environment's locale")
		}
		// LC_ALL before LC_MESSAGES before LANG; encoding and modifier left off; C, POSIX or nothing is none.
		for _, c := range []struct{ all, messages, lang, want string }{
			{"", "", "sv_SE.UTF-8", "sv-SE"},
			{"en_GB.UTF-8", "", "sv_SE.UTF-8", "en-GB"},
			{"", "de_AT@euro", "sv_SE.UTF-8", "de-AT"},
			{"", "", "en", "en"},
			{"C", "", "sv_SE.UTF-8", ""},
			{"", "", "POSIX", ""},
			{"", "", "", ""},
		} {
			t.Setenv("LC_ALL", c.all)
			t.Setenv("LC_MESSAGES", c.messages)
			t.Setenv("LANG", c.lang)
			if got := (EnvLocale{}).Locale(); got != c.want {
				t.Errorf("%+v: %q", c, got)
			}
		}
	}) {
		return
	}

	t.Run("a device is named by the system, else by its host name, and never localhost or empty", func(t *testing.T) {
		if got := (Services{Device: fixedDevice(" iPad ")}).DeviceName(); got != "iPad" {
			t.Fatalf("given iPad, got %q", got)
		}
		for _, s := range []Services{{}, {Device: fixedDevice("  ")}} {
			if got := s.DeviceName(); got == "" || strings.HasSuffix(got, ".local") {
				t.Fatalf("with none given, got %q", got)
			}
		}
		for _, host := range []string{"localhost", "LOCALHOST", "localhost.localdomain", "localhost.local", " localhost "} {
			if got := nameFor("", host, nil); got == "" || strings.Contains(strings.ToLower(got), "localhost") {
				t.Errorf("host %q: named %q", host, got)
			}
		}
		for _, failed := range []struct {
			host string
			err  error
		}{{"", nil}, {"mac", errors.New("no host name")}, {"  ", nil}, {".local", nil}} {
			if got := nameFor("", failed.host, failed.err); got == "" || strings.TrimSpace(got) != got {
				t.Errorf("host %q, %v: named %q", failed.host, failed.err, got)
			}
		}
		if got := nameFor("", "Studio.local", nil); got != "Studio" {
			t.Errorf("a real host name loses its local domain: %q", got)
		}
		if got := nameFor("iPad", "localhost", nil); got != "iPad" {
			t.Errorf("the system's name wins: %q", got)
		}
	})
}
