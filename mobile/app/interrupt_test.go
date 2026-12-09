// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"math"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// iOS ending the background refresh interrupts the account under way: RefreshAccount returns at
// once, not at its deadline, so the one-shot engine closes before the app is suspended (#247).
func TestInterruptEndsTheRefreshUnderWay(t *testing.T) {
	srv := imapserver.Start(t, imapserver.Options{})
	h := home(t)
	a, key := composetest.SeedHome(t, h, srv, srv, imapserver.User)
	// The refresh's sign-in is held until the test ends: the refresh is under way, and only the
	// interrupt ends it.
	signingIn, held := make(chan struct{}, 1), make(chan struct{})
	t.Cleanup(func() { close(held) })
	srv.OnLogin(func() {
		select {
		case signingIn <- struct{}{}:
		default:
		}
		<-held
	})
	keys := &memSecrets{}
	if err := (secrets{keys}).Set(key, model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	s := EmptyServices()
	s.Secrets = keys
	e, err := Open(h, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	done := make(chan struct{})
	go func() {
		_, _ = e.RefreshAccount(string(a.ID), time.Now().Add(time.Hour).UnixMilli())
		close(done)
	}()
	wait.Recv(t, "the refresh's sign-in", signingIn)
	e.Interrupt()
	wait.Recv(t, "the refresh to end after the interrupt", done)
}

// A grace too long to count in time.Duration is the longest one, never a negative one that would
// end the work at once.
func TestAnOverlongGraceIsNoNegativeOne(t *testing.T) {
	for _, millis := range []int64{math.MaxInt64, math.MaxInt64 / 1000, -5} {
		if d := graceOf(millis); d < 0 {
			t.Fatalf("graceOf(%d) = %v", millis, d)
		}
	}
	if d := graceOf(1500); d != 1500*time.Millisecond {
		t.Fatalf("graceOf(1500) = %v", d)
	}
}
