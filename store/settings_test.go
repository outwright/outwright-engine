// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

func settingsAccount(t *testing.T, s *Store, email string) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), email, model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	if err := s.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

// The daemon's settings read their defaults until set, keep what is set across a reopen, and go
// back to the default when cleared.
func TestSettingsKeepWhatIsSetAndDefaultOtherwise(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	if on, err := s.Focused(ctx); err != nil || !on {
		t.Fatalf("Focused by default: %v %v", on, err)
	}
	if id, err := s.DefaultAccount(ctx); err != nil || id != "" {
		t.Fatalf("no default account: %q %v", id, err)
	}
	if text, err := s.DefaultSignature(ctx); err != nil || text != "" {
		t.Fatalf("no default signature: %q %v", text, err)
	}
	a := settingsAccount(t, s, "pat@example.org")
	if err := s.SetFocused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDefaultAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDefaultSignature(ctx, "Pat"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	again := open(t, path)
	if on, _ := again.Focused(ctx); on {
		t.Error("Focused off did not stay off")
	}
	if id, _ := again.DefaultAccount(ctx); id != a.ID {
		t.Errorf("default account %q", id)
	}
	if text, _ := again.DefaultSignature(ctx); text != "Pat" {
		t.Errorf("default signature %q", text)
	}
	if err := again.ClearSetting(ctx, SettingFocused); err != nil {
		t.Fatal(err)
	}
	if on, _ := again.Focused(ctx); !on {
		t.Error("a cleared Focused is not back on")
	}
}

// A default account that was removed is no default.
func TestARemovedDefaultAccountIsNone(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	a := settingsAccount(t, s, "pat@example.org")
	if err := s.SetDefaultAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if id, err := s.DefaultAccount(ctx); err != nil || id != "" {
		t.Fatalf("a removed account is the default: %q %v", id, err)
	}
	if err := s.SetDefaultAccount(ctx, "no-such"); !errors.Is(err, ErrNoSuchAccount) {
		t.Fatalf("an unknown account became the default: %v", err)
	}
}

// Notifications are off for an account until switched on, per account, and go with the account.
func TestNotificationsArePerAccountAndGoWithIt(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	a, b := settingsAccount(t, s, "pat@example.org"), settingsAccount(t, s, "bo@example.org")
	if on, err := s.Notifies(ctx, a.ID); err != nil || on {
		t.Fatalf("on by default: %v %v", on, err)
	}
	if err := s.SetNotifies(ctx, a.ID, true); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.Notifies(ctx, a.ID); !on {
		t.Error("switched on did not stay on")
	}
	if on, _ := s.Notifies(ctx, b.ID); on {
		t.Error("another account's switch moved")
	}
	if err := s.SetNotifies(ctx, "no-such", true); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("an unknown account's switch: %v", err)
	}
	if err := s.RemoveAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.AccountSetting(ctx, a.ID, SettingNotifications); err != nil || ok {
		t.Errorf("a removed account's switch stays: %v %v", ok, err)
	}
}

// Do Not Disturb is off until set, keeps its end to the second, and is off again when cleared or
// when what is kept is not a time.
func TestDoNotDisturbKeepsItsEnd(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	if until, err := s.DoNotDisturb(ctx); err != nil || !until.IsZero() {
		t.Fatalf("off by default: %v %v", until, err)
	}
	end := time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
	if err := s.SetDoNotDisturb(ctx, end); err != nil {
		t.Fatal(err)
	}
	if until, err := s.DoNotDisturb(ctx); err != nil || !until.Equal(end) {
		t.Fatalf("kept %v %v, want %v", until, err, end)
	}
	if err := s.SetDoNotDisturb(ctx, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if until, err := s.DoNotDisturb(ctx); err != nil || !until.IsZero() {
		t.Fatalf("cleared: %v %v", until, err)
	}
	if err := s.SetSetting(ctx, SettingDoNotDisturb, `"soon"`); err != nil {
		t.Fatal(err)
	}
	if until, err := s.DoNotDisturb(ctx); err != nil || !until.IsZero() {
		t.Fatalf("not a time: %v %v", until, err)
	}
}
