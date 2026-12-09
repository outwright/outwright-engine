// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Secrets = (*Secrets)(nil)

func TestASetSecretReadsBack(t *testing.T) {
	s := &Secrets{}
	if err := s.Set("password/a1", model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("password/a1", model.NewSecret("hunter3")); err != nil {
		t.Fatal(err)
	}
	v, ok, err := s.Get("password/a1")
	if err != nil || !ok || v.Reveal() != "hunter3" {
		t.Fatalf("got %v %v", ok, err)
	}
}

func TestARemovedSecretIsGone(t *testing.T) {
	s := &Secrets{}
	_ = s.Set("password/a1", model.NewSecret("hunter2"))
	if err := s.Remove("password/a1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("password/a1"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
	if err := s.Remove("password/a1"); err != nil {
		t.Fatalf("removing an absent secret: %v", err)
	}
}

func TestAnAbsentSecretIsNotAnError(t *testing.T) {
	if _, ok, err := (&Secrets{}).Get("password/nobody"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

func TestAnEmptyKeyIsRefused(t *testing.T) {
	s := &Secrets{}
	if err := s.Set("", model.NewSecret("x")); err == nil {
		t.Fatal("an empty key was kept")
	}
}

func TestAFakeSecretFailsAsScripted(t *testing.T) {
	s := &Secrets{Err: platform.ErrSecretKey}
	if _, _, err := s.Get("k"); err == nil {
		t.Fatal("no error")
	}
	if err := s.Set("k", model.NewSecret("x")); err == nil {
		t.Fatal("no error")
	}
}

var _ platform.Notifier = (*Notifier)(nil)

func TestAScheduledReminderIsPendingUntilWithdrawn(t *testing.T) {
	n := &Notifier{}
	at := time.Unix(2_000_000_000, 0)
	if err := n.Schedule("outwright.event.1.1", at, "Lunch", "12:00", nil); err != nil {
		t.Fatal(err)
	}
	// A second schedule under the same id takes the first one's place.
	if err := n.Schedule("outwright.event.1.1", at.Add(time.Minute), "Lunch", "12:01", nil); err != nil {
		t.Fatal(err)
	}
	p := n.Pending()
	if len(p) != 1 || !p["outwright.event.1.1"].At.Equal(at.Add(time.Minute)) || p["outwright.event.1.1"].Body != "12:01" {
		t.Fatalf("pending %+v", p)
	}
	if err := n.Withdraw("outwright.event.1.1"); err != nil {
		t.Fatal(err)
	}
	if err := n.Withdraw("outwright.event.9.9"); err != nil {
		t.Fatalf("withdrawing what is not pending: %v", err)
	}
	if len(n.Pending()) != 0 || len(n.Calls()) != 4 {
		t.Fatalf("pending %+v calls %+v", n.Pending(), n.Calls())
	}
}

func TestAFakeNotifierFailsAsScripted(t *testing.T) {
	n := &Notifier{Err: platform.ErrSecretKey}
	if err := n.Schedule("x", time.Now(), "t", "b", nil); err == nil || len(n.Pending()) != 0 {
		t.Fatalf("got %v, pending %v", err, n.Pending())
	}
}

func TestAFakeNotifierRunsItsHookBeforeEachCall(t *testing.T) {
	var seen []string
	n := &Notifier{Before: func(op, id string) { seen = append(seen, op+":"+id) }}
	_ = n.Schedule("a", time.Now(), "t", "b", nil)
	_ = n.Withdraw("a")
	if len(seen) != 2 || seen[0] != "schedule:a" || seen[1] != "withdraw:a" {
		t.Fatalf("seen %v", seen)
	}
}

var _ platform.SecretsForgetter = (*Secrets)(nil)

func TestTheFakeRemovesAllItsSecrets(t *testing.T) {
	s := &Secrets{}
	for _, k := range []string{"password/a1", "refresh/a2"} {
		if err := s.Set(k, model.NewSecret("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveAll(); err != nil {
		t.Fatal(err)
	}
	if keys := s.Keys(); len(keys) != 0 {
		t.Fatalf("left: %v", keys)
	}
}
