// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Notifier = (*Notifier)(nil)

// SystemRemindersTests.theTriggerCountsFromTheAppsClock: the notification fires the time from the
// daemon's clock to the reminder.
func TestTheTriggerCountsFromTheDaemonsClock(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	if got := triggerSeconds(now.Add(5*time.Second), now); got != 5 {
		t.Fatalf("got %v", got)
	}
}

// SystemRemindersTests.aReminderAlreadyDueFiresInASecond.
func TestAReminderAlreadyDueFiresInASecond(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	if got := triggerSeconds(now.Add(-30*time.Second), now); got != 1 {
		t.Fatalf("got %v", got)
	}
}

// A test binary is no app bundle: there is no notification centre to ask, and no permission to
// ask for. The notifier says so, without asking the owner and without a crash (the system's
// centre throws when asked outside a bundle); a withdrawal has nothing to withdraw.
func TestOutsideAnAppBundleNothingIsShownAndNothingCrashes(t *testing.T) {
	if inAppBundle() {
		t.Skip("running inside an app bundle: the call would ask the owner for permission")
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
}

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

// The daemon is started through Contents/Helpers/outwrightd, a link to the daemon's own bundle in
// the app: the link leads to that bundle, which has an identifier, so the daemon starts itself
// again there (OwnBundle).
func TestTheDaemonStartedThroughItsLinkIsInItsOwnBundle(t *testing.T) {
	app := layout(t, daemonPlist)
	bundle, ok := executableBundle(filepath.Join(app, "Contents", "Helpers", "outwrightd"))
	if want := filepath.Join(app, "Contents", "Helpers", "Outwright Daemon.app"); !ok || bundle != want {
		t.Fatalf("got %q %v, want %q", bundle, ok, want)
	}
	if !bundleServed(bundle) {
		t.Fatal("a bundle with an identifier is not served")
	}
	if bundle, ok := executableBundle(filepath.Join(app, "Contents", "MacOS", "Outwright")); !ok || bundle != app {
		t.Fatalf("the app itself: got %q %v", bundle, ok)
	}
}

// A bare executable (the CLI in Contents/Helpers, a build in .build, a test binary) is in no app
// bundle, and a bundle without an identifier is none the notification centre serves: asked
// there, it throws.
func TestABareExecutableOrABundleWithoutAnIdentifierHasNoNotifications(t *testing.T) {
	app := layout(t, "")
	for _, exe := range []string{filepath.Join(app, "Contents", "Helpers", "outwright"),
		filepath.Join(app, "Contents", "Helpers", "missing"), "", "/usr/bin/true"} {
		if bundle, ok := executableBundle(exe); ok {
			t.Fatalf("%q: in bundle %q", exe, bundle)
		}
	}
	bundle, ok := executableBundle(filepath.Join(app, "Contents", "Helpers", "outwrightd"))
	if !ok {
		t.Fatal("the daemon's bundle is not found")
	}
	if bundleServed(bundle) {
		t.Fatal("a bundle without an identifier is served")
	}
}
