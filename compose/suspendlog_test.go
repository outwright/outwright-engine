// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/activity"
)

// logRecords is every record of the home's log, as the JSON objects it writes.
func logRecords(t *testing.T, home string) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join(home, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var records []map[string]any
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for lines.Scan() {
		var r map[string]any
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
			t.Fatalf("a log line that is no JSON: %v", err)
		}
		records = append(records, r)
	}
	return records
}

// suspendRecords are the log's records of a suspension: the one as it began and the one it ended
// with (nil when missing).
func suspendRecords(t *testing.T, home string) (began, ended map[string]any) {
	t.Helper()
	for _, r := range logRecords(t, home) {
		if r["msg"] != "suspend" {
			continue
		}
		if r["stage"] == "begin" {
			began = r
		} else if _, ok := r["ms"]; ok {
			ended = r
		}
	}
	return began, ended
}

// A suspension logs as it begins, before any waiting, with the time it was given: an app iOS kills
// while it suspends writes nothing after, so the log shows a suspension that never ended, and how
// long it had. Its closing line carries each stage's time.
func TestASuspensionLogsItsBeginningAndItsStages(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	ctx, cancel := context.WithDeadline(context.Background(), wait.Deadline())
	defer cancel()
	if err := r.engine.Suspend(ctx); err != nil {
		t.Fatal(err)
	}
	began, ended := suspendRecords(t, r.home)
	if began == nil {
		t.Fatal("no record of the suspension's beginning")
	}
	given, ok := began["given_ms"].(float64)
	if !ok || given <= 0 || given > float64(wait.Limit/time.Millisecond) {
		t.Errorf("the beginning's given_ms %v, want the time to the deadline", began["given_ms"])
	}
	if ended == nil {
		t.Fatal("no record of the suspension's end")
	}
	for _, stage := range []string{"commands_ms", "sync_ms", "reminders_ms", "behind_ms", "stores_ms"} {
		if _, ok := ended[stage].(float64); !ok {
			t.Errorf("the end's %s is %v, want a number", stage, ended[stage])
		}
	}
}

// A suspension with no deadline logs that it had none.
func TestASuspensionWithNoDeadlineLogsNone(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	if err := r.engine.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	began, _ := suspendRecords(t, r.home)
	if began == nil {
		t.Fatal("no record of the suspension's beginning")
	}
	if _, ok := began["given_ms"]; ok || began["given"] != "none" {
		t.Errorf("the beginning %v, want given none and no given_ms", began)
	}
}

// When sync's pause still waits at the work's deadline, the suspension's closing line names what of
// sync still ran: the account and the kind of work, as the coordinator's board has them.
func TestASuspensionNamesTheSyncStillRunning(t *testing.T) {
	var pieces compose.Pieces
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Extra = func(_ *commands.Registry, p compose.Pieces) { pieces = p }
	})
	release, holding := make(chan struct{}), make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	// A piece of sync that outlives its cancel until released, on the coordinator's run and board.
	begun := pieces.Mail.Later(context.Background(), func(context.Context) {
		piece := pieces.Mail.Board().Start(r.account.ID, activity.KindSync, 0)
		close(holding)
		<-release
		piece.End("released", 0, 0)
	})
	if !begun {
		t.Fatal("the held sync was not begun")
	}
	wait.Recv(t, "the held sync to start", holding)
	// Its deadline reached already: the pause's work time is over at once, the sync still held.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	wait.Returns(t, "the suspension, past its deadline", func() { _ = r.engine.Suspend(ctx) })
	close(release)
	released = true
	_, ended := suspendRecords(t, r.home)
	if ended == nil {
		t.Fatal("no record of the suspension's end")
	}
	if _, ok := ended["sync_ms"].(float64); !ok {
		t.Errorf("the end's sync_ms is %v, want a number", ended["sync_ms"])
	}
	running, _ := ended["sync_running"].([]any)
	named := false
	for _, w := range running {
		if m, ok := w.(map[string]any); ok && m["account"] == string(r.account.ID) && m["kind"] == string(activity.KindSync) {
			named = true
		}
	}
	if !named {
		t.Errorf("the end's sync_running %v, want account %s's sync", ended["sync_running"], r.account.ID)
	}
}

// The beginning is written before the suspension waits on anything: read while sync still holds it
// up, so an app iOS kills mid-suspension leaves a beginning with no end.
func TestASuspensionLogsItsBeginningBeforeItWaits(t *testing.T) {
	var pieces compose.Pieces
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Extra = func(_ *commands.Registry, p compose.Pieces) { pieces = p }
	})
	release, holding := make(chan struct{}), make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	if !pieces.Mail.Later(context.Background(), func(context.Context) {
		piece := pieces.Mail.Board().Start(r.account.ID, activity.KindSync, 0)
		close(holding)
		<-release
		piece.End("released", 0, 0)
	}) {
		t.Fatal("the held sync was not begun")
	}
	wait.Recv(t, "the held sync to start", holding)
	ctx, cancel := context.WithDeadline(context.Background(), wait.Deadline())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.engine.Suspend(ctx)
	}()
	wait.Until(t, "the suspension's beginning in the log", func() bool {
		began, _ := suspendRecords(t, r.home)
		return began != nil
	})
	select {
	case <-done:
		t.Fatal("the suspension ended before the held sync let it")
	default:
	}
	if _, ended := suspendRecords(t, r.home); ended != nil {
		t.Fatal("the suspension's end was logged while sync still held it")
	}
	close(release)
	released = true
	wait.Recv(t, "the suspension to end", done)
}
