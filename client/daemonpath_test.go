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

// Finding the daemon a client starts: beside the program a link points at, the installed one for
// a copied client, the app's helper folder, and an error when there is none.
func TestFindingTheDaemon(t *testing.T) {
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
	copied := filepath.Join(dir, "server", "outwright")
	touch(t, copied)
	installed := filepath.Join(dir, "Applications", "outwrightd")
	touch(t, installed)
	alone := filepath.Join(dir, "alone", "outwright")
	touch(t, alone)
	apps := filepath.Join(dir, "Apps")
	helper := filepath.Join(apps, "Outwright.app", "Contents", "Helpers", "outwrightd")
	touch(t, helper)

	if !t.Run("a client reached through a link finds the daemon beside the program the link points at", func(t *testing.T) {
		got, err := daemonFor(link, "darwin", filepath.Join(dir, "none"))
		if err != nil {
			t.Fatal(err)
		}
		want, _ := filepath.EvalSymlinks(filepath.Join(app, "outwrightd"))
		if got != want {
			t.Fatalf("daemon %q, want %q", got, want)
		}
	}) {
		return
	}
	if !t.Run("a copied client with no daemon beside it falls back to the installed one", func(t *testing.T) {
		got, err := daemonFor(copied, "darwin", installed)
		if err != nil || got != installed {
			t.Fatalf("daemon %q, want %q (%v)", got, installed, err)
		}
	}) {
		return
	}
	if !t.Run("with no daemon anywhere the dial fails with ErrNoDaemon", func(t *testing.T) {
		for _, goos := range []string{"darwin", "linux"} {
			if _, err := daemonFor(alone, goos, filepath.Join(dir, "missing")); !errors.Is(err, ErrNoDaemon) {
				t.Fatalf("%s: %v", goos, err)
			}
		}
	}) {
		return
	}
	if !t.Run("a copied client resolves to the app's helper folder when the app is installed there", func(t *testing.T) {
		got, err := daemonFor(copied, "darwin", installedDaemonIn(apps))
		if err != nil || got != helper {
			t.Fatalf("daemon %q, want %q (%v)", got, helper, err)
		}
	}) {
		return
	}
}
