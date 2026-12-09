// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package client

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A CLI reached through a link (a Homebrew link onto the PATH, a hand-made ln -s) starts the
// daemon beside the program the link points at, not beside the link.
func TestALinkedClientFindsTheDaemonBesideItsTarget(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "Outwright.app", "Contents", "Helpers")
	touch(t, filepath.Join(app, "outwright"))
	touch(t, filepath.Join(app, "outwrightd"))
	link := filepath.Join(dir, "bin", "outwright")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(app, "outwright"), link); err != nil {
		t.Fatal(err)
	}
	got, err := daemonFor(link, "darwin", filepath.Join(dir, "none"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(app, "outwrightd"))
	if got != want {
		t.Fatalf("daemon %q, want %q", got, want)
	}
}

// A copied CLI with no daemon beside it (the mcpb's server/outwright) falls back to the
// installed app's daemon on macOS.
func TestACopiedClientFallsBackToTheInstalledDaemon(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "server", "outwright")
	touch(t, self)
	installed := filepath.Join(dir, "Applications", "outwrightd")
	touch(t, installed)
	got, err := daemonFor(self, "darwin", installed)
	if err != nil {
		t.Fatal(err)
	}
	if got != installed {
		t.Fatalf("daemon %q, want %q", got, installed)
	}
}

// With no daemon anywhere, Dial fails with ErrNoDaemon instead of running a missing program.
func TestNoDaemonAnywhereIsAnError(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "outwright")
	touch(t, self)
	for _, goos := range []string{"darwin", "linux"} {
		if _, err := daemonFor(self, goos, filepath.Join(dir, "missing")); !errors.Is(err, ErrNoDaemon) {
			t.Fatalf("%s: %v", goos, err)
		}
	}
}

// A copied CLI resolves to the Mac app's helper folder when the app is installed there.
func TestDaemonForFallsBackToTheAppsHelper(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "server", "outwright")
	touch(t, self)
	apps := filepath.Join(dir, "Applications")
	helper := filepath.Join(apps, "Outwright.app", "Contents", "Helpers", "outwrightd")
	touch(t, helper)
	got, err := daemonFor(self, "darwin", installedDaemonIn(apps))
	if err != nil {
		t.Fatal(err)
	}
	if got != helper {
		t.Fatalf("daemon %q, want %q", got, helper)
	}
}
