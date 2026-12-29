// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Notifier = (*Notifier)(nil)

// layout makes the Mac app's helpers as the release lays them out in a temporary Outwright.app:
// the daemon in a bundle of its own in Contents/Helpers, the outwrightd link to it beside the CLI.
func layout(t *testing.T, plist string) (app string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app = filepath.Join(root, "Outwright.app")
	helpers := filepath.Join(app, "Contents", "Helpers")
	daemon := filepath.Join(helpers, "Outwright Daemon.app", "Contents")
	for _, dir := range []string{filepath.Join(daemon, "MacOS"), filepath.Join(app, "Contents", "MacOS")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(daemon, "MacOS", "outwrightd"), filepath.Join(helpers, "outwright"),
		filepath.Join(app, "Contents", "MacOS", "Outwright")} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if plist != "" {
		if err := os.WriteFile(filepath.Join(daemon, "Info.plist"), []byte(plist), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("Outwright Daemon.app/Contents/MacOS/outwrightd", filepath.Join(helpers, "outwrightd")); err != nil {
		t.Fatal(err)
	}
	return app
}

const daemonPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>org.example.outwright.daemon</string>
<key>CFBundleExecutable</key><string>outwrightd</string>
<key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>`

var _ platform.Locale = Locale{}

var _ platform.Announcer = (*Notifier)(nil)

var _ platform.Neighbours = Neighbours{}

// TestTheMacNotificationsAndNeighbours is what the Mac shows and finds: reminders and the clicks on
// them, the app bundle the daemon lives in, alerts, the browser, the locale, what the Mac gives the
// daemon, and Bonjour neighbours.
func TestTheMacNotificationsAndNeighbours(t *testing.T) {
	if !t.Run("a reminder fires from the daemon's clock, quietly under Do Not Disturb, and a test binary has no notification centre", func(t *testing.T) {
		now := time.Unix(2_000_000_000, 0)
		if got := triggerSeconds(now.Add(5*time.Second), now); got != 5 {
			t.Fatalf("the trigger counts from the app's clock: %v", got)
		}
		if got := triggerSeconds(now.Add(-30*time.Second), now); got != 1 {
			t.Fatalf("a reminder already due fires in a second: %v", got)
		}
		end := now.Add(time.Hour)
		quiet := func(at time.Time) bool { return at.Before(end) }
		if !quietAt(quiet, now, now.Add(30*time.Minute)) {
			t.Fatal("a reminder within Do Not Disturb is not quiet")
		}
		if quietAt(quiet, now, now.Add(2*time.Hour)) {
			t.Fatal("a reminder after Do Not Disturb's end is quiet")
		}
		if quietAt(nil, now, now) {
			t.Fatal("without Do Not Disturb a reminder is quiet")
		}
		if !asking([]string{"outwrightd", AskNotifications}) {
			t.Fatal("the ask argument does not ask")
		}
		for _, args := range [][]string{{"outwrightd"}, {"outwrightd", "--version"}, {"outwrightd", AskNotifications, "x"}} {
			if asking(args) {
				t.Fatalf("%v asks", args)
			}
		}
		if inAppBundle() {
			return // inside an app bundle the call would ask the owner for permission
		}
		n := NewNotifier()
		for range 2 {
			err := n.Schedule("outwright.event.1.1", time.Now().Add(time.Hour), "Lunch", "12:00–13:00", nil)
			if !errors.Is(err, platform.ErrNoNotifications) {
				t.Fatalf("got %v", err)
			}
		}
		if err := n.Withdraw("outwright.event.1.1"); err != nil {
			t.Fatalf("withdraw: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a click opens the app on what the notice names, and a notice naming no account opens nothing", func(t *testing.T) {
		for _, c := range []struct {
			info map[string]string
			host string
			want map[string]string
		}{
			{map[string]string{"account": "a1", "message": "m7"}, "message", map[string]string{"account": "a1", "message": "m7"}},
			{map[string]string{"account": "a1"}, "message", map[string]string{"account": "a1"}},
			{map[string]string{"account": "a1", "calendar": "c2", "event": "e3", "occurrence": "o4", "start": "1"}, "event",
				map[string]string{"account": "a1", "calendar": "c2", "event": "e3", "occurrence": "o4"}},
		} {
			link, ok := clickURL(c.info)
			if !ok {
				t.Fatalf("%v opens nothing", c.info)
			}
			u, err := url.Parse(link)
			if err != nil || u.Scheme != "outwright" || u.Host != c.host {
				t.Fatalf("%v opens %q", c.info, link)
			}
			q := u.Query()
			if len(q) != len(c.want) {
				t.Fatalf("%v opens %q", c.info, link)
			}
			for k, v := range c.want {
				if q.Get(k) != v {
					t.Fatalf("%v opens %q", c.info, link)
				}
			}
		}
		for _, info := range []map[string]string{nil, {}, {"message": "m1"}, {"account": ""}} {
			if link, ok := clickURL(info); ok {
				t.Fatalf("%v opens %q", info, link)
			}
		}
	}) {
		return
	}

	if !t.Run("the daemon's bundle is found through the link in the app, and a bare executable or an unnamed bundle is none the notification centre serves", func(t *testing.T) {
		app := layout(t, daemonPlist)
		daemon := filepath.Join(app, "Contents", "Helpers", "outwrightd")
		bundle, ok := executableBundle(daemon)
		if want := filepath.Join(app, "Contents", "Helpers", "Outwright Daemon.app"); !ok || bundle != want {
			t.Fatalf("got %q %v, want %q", bundle, ok, want)
		}
		if !bundleServed(bundle) {
			t.Fatal("a bundle with an identifier is not served")
		}
		if bundle, ok := executableBundle(filepath.Join(app, "Contents", "MacOS", "Outwright")); !ok || bundle != app {
			t.Fatalf("the app itself: got %q %v", bundle, ok)
		}
		if got, ok := appOf("/Applications/Outwright.app/Contents/Helpers/Outwright Daemon.app"); !ok || got != "/Applications/Outwright.app" {
			t.Fatalf("got %q %v", got, ok)
		}
		for _, other := range []string{"/Applications/Outwright Daemon.app", "/tmp/x/Helpers/D.app", ""} {
			if got, ok := appOf(other); ok {
				t.Fatalf("%q belongs to %q", other, got)
			}
		}

		bare := layout(t, "")
		for _, exe := range []string{filepath.Join(bare, "Contents", "Helpers", "outwright"),
			filepath.Join(bare, "Contents", "Helpers", "missing"), "", "/usr/bin/true"} {
			if bundle, ok := executableBundle(exe); ok {
				t.Fatalf("%q: in bundle %q", exe, bundle)
			}
		}
		bundle, ok = executableBundle(filepath.Join(bare, "Contents", "Helpers", "outwrightd"))
		if !ok {
			t.Fatal("the daemon's bundle is not found")
		}
		if bundleServed(bundle) {
			t.Fatal("a bundle without an identifier is served")
		}
	}) {
		return
	}

	if !t.Run("the Mac's alerts, browser, locale and services, and a key the keychain cannot hold, are as the daemon needs", func(t *testing.T) {
		m := alertMessage("Send this message?", []string{"from: me@example.org", "to: you@example.org"})
		for _, want := range []string{"Send this message?", "from: me@example.org", "to: you@example.org"} {
			if !strings.Contains(m, want) {
				t.Fatalf("%q lacks %q", m, want)
			}
		}
		// A C string ends at NUL: what follows would vanish from the alert unseen.
		m = alertMessage("Send\x00 this?", []string{"to: a@example.org\x00, b@example.org"})
		if strings.ContainsRune(m, 0) || !strings.Contains(m, "b@example.org") {
			t.Fatalf("got %q", m)
		}

		// Opening a real page would show it on the owner's screen: only the refusals are tried.
		var b platform.Browser = NewBrowser()
		for _, refused := range []string{"file:///etc/passwd", "javascript:alert(1)", "http://example.org/", "outwright://x"} {
			if err := b.Open(context.Background(), refused); !errors.Is(err, platform.ErrNotWebAddress) {
				t.Errorf("%q: %v", refused, err)
			}
		}
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		if err := b.Open(ended, "https://login.example.org/"); !errors.Is(err, context.Canceled) {
			t.Errorf("an ended context: %v", err)
		}

		if got := (Locale{}).Locale(); !regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})*$`).MatchString(got) {
			t.Errorf("locale %q", got)
		}
		for _, team := range []string{"", "ABCDE12345"} {
			p := Services(team)
			if p.Alert == nil || p.Peers == nil || p.Secrets == nil || p.Notify == nil || p.Browser == nil ||
				p.Neighbours == nil || p.Locale == nil || p.Backups == nil {
				t.Errorf("team %q: a service is missing: %+v", team, p)
			}
		}

		// The daemon's home is kept out of Time Machine, and so is all it holds; a folder that
		// is not there is an error, never taken as kept out.
		home := t.TempDir()
		if out, err := excluded(home); err != nil || out {
			t.Fatalf("a new folder kept out of backups: %v %v", out, err)
		}
		if err := (Backups{}).Exclude(home); err != nil {
			t.Fatalf("exclude: %v", err)
		}
		if out, err := excluded(home); err != nil || !out {
			t.Errorf("the home is still backed up: %v %v", out, err)
		}
		if err := (Backups{}).Exclude(home); err != nil {
			t.Errorf("excluding again: %v", err)
		}
		if err := (Backups{}).Exclude(filepath.Join(home, "gone")); err == nil {
			t.Error("a missing folder excluded")
		}

		// Refused on every call before the keychain is asked: a read, a write and a removal alike.
		for _, c := range []struct{ service, key string }{
			{"app.outwright.daemon.test", ""},
			{"app.outwright.daemon.test", "a\x00b"},
			{"", "imap/a1"},
			{"app\x00outwright", "imap/a1"},
		} {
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
	}) {
		return
	}

	t.Run("one advertisement is found by a browse for its name and told to a browse for another, and bad ones are refused", func(t *testing.T) {
		for _, c := range []struct {
			name string
			port int
		}{{"", 1}, {"x", 0}, {"x", 70000}, {string(make([]byte, 64)), 1}} {
			if err := (Neighbours{}).Advertise(context.Background(), c.name, c.port); err == nil {
				t.Errorf("advertised %q on %d", c.name, c.port)
			}
		}
		gone, endNow := context.WithCancel(context.Background())
		endNow()
		if err := (Neighbours{}).Advertise(gone, "000000000001", 4242); !errors.Is(err, context.Canceled) {
			var dnssd *DNSSDError
			if errors.As(err, &dnssd) {
				t.Skipf("mDNSResponder refused the registration: %d", dnssd.Code)
			}
			t.Fatalf("a context that already ended announced the device: %v", err)
		}

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		port := ln.Addr().(*net.TCPAddr).Port
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		name := hex.EncodeToString(b)

		ctx := wait.Context(t)
		if err := (Neighbours{}).Advertise(ctx, name, port); err != nil {
			t.Fatal(err)
		}
		elsewhere, cancel := context.WithCancel(ctx)
		defer cancel()
		var mu sync.Mutex
		decided := map[string]bool{}
		other, err := browse(elsewhere, "000000000000", func(n string, taken bool) {
			mu.Lock()
			defer mu.Unlock()
			decided[n] = taken
		})
		if err != nil {
			t.Fatal(err)
		}
		found, err := (Neighbours{}).Browse(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		n := wait.Recv(t, "the browse to find the advertised device", found)
		if n.Name != name || n.Port != port || n.Host == "" {
			t.Fatalf("found %+v", n)
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(n.Host, strconv.Itoa(n.Port)), wait.Limit)
		if err != nil {
			t.Fatalf("connecting to %s: %v", n.Host, err)
		}
		conn.Close()
		var taken bool
		wait.Until(t, "the other browse to be told of the device advertised under another name", func() bool {
			mu.Lock()
			defer mu.Unlock()
			var told bool
			taken, told = decided[name]
			return told
		})
		if taken {
			t.Fatalf("the browse for 000000000000 took %s", name)
		}
		cancel()
		wait.Returns(t, "the other browse's channel to close once its context ended", func() {
			for n := range other {
				t.Errorf("found %+v", n)
			}
		})
	})
}
