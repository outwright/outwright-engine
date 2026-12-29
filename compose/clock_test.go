// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// remindersHome is an engine's home whose store holds an account's two events with a reminder ten
// minutes ahead: "Past on the engine's clock" half an hour from real, "Ahead on both" ahead later.
func remindersHome(t *testing.T, real time.Time, ahead time.Duration) (string, model.AccountID) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := model.NewAccount(model.NewAccountID(), "jk@example.org",
		model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "tls"}, model.Endpoint{Host: "127.0.0.1", Port: 2, Security: "tls"})
	a.CalDAV = "https://127.0.0.1:3/"
	if err := st.SaveAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceCalendars(ctx, a.ID, []store.CalendarListing{{Href: "/cal/work/", Name: "Work"}}); err != nil {
		t.Fatal(err)
	}
	cals, err := st.Calendars(ctx, a.ID)
	if err != nil || len(cals) != 1 {
		t.Fatalf("calendars %v %v", cals, err)
	}
	window := calendar.Window(real, time.UTC)
	ten := 10
	for _, e := range []struct {
		title string
		start time.Time
	}{{"Past on the engine's clock", real.Add(30 * time.Minute)}, {"Ahead on both", real.Add(ahead + 30*time.Minute)}} {
		d := model.EventDetails{Title: e.title, Start: model.UTCTime(e.start), End: model.UTCTime(e.start.Add(time.Hour)), Reminder: &ten}
		if _, err := st.UpsertRemoteEvent(ctx, store.RemoteEvent{Calendar: cals[0].ID, Href: "/cal/work/" + e.title + ".ics",
			ETag: "1", Series: model.EventSeries{UID: e.title + "@example.org", Base: &d}}, window); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	return home, a.ID
}

// reminderGate holds the notifier's next schedule calls until released, and tells when one is held.
type reminderGate struct {
	mu      sync.Mutex
	ch      chan struct{}
	entered chan struct{}
}

func newReminderGate() *reminderGate { return &reminderGate{entered: make(chan struct{}, 8)} }

// arm makes the next schedule calls wait; the returned release lets them (and later ones) go.
func (g *reminderGate) arm() (release func()) {
	g.mu.Lock()
	ch := make(chan struct{})
	g.ch = ch
	g.mu.Unlock()
	return sync.OnceFunc(func() {
		g.mu.Lock()
		if g.ch == ch {
			g.ch = nil
		}
		g.mu.Unlock()
		close(ch)
	})
}

func (g *reminderGate) before(op, _ string) {
	if op != "schedule" {
		return
	}
	g.mu.Lock()
	ch := g.ch
	g.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-ch
}

func scheduled(n *fake.Notifier) int {
	count := 0
	for _, c := range n.Calls() {
		if c.Op == "schedule" {
			count++
		}
	}
	return count
}

// An engine that plans reminders: on its own clock, handed over before a suspension and never
// holding a pass, a close or a refusal back for a system slow to take them (#178, #301).
func TestTheClockDrivesTheReminders(t *testing.T) {
	ctx := context.Background()
	real := time.Now()
	home, account := remindersHome(t, real, 2*time.Hour)
	var offset atomic.Int64
	offset.Store(int64(2 * time.Hour))
	gate := newReminderGate()
	notifier := &fake.Notifier{Before: gate.before}
	services := fake.Services()
	services.Notify = notifier
	graceOver := make(chan struct{})
	grace := func(ctx context.Context) (context.Context, context.CancelFunc) {
		bounded, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-graceOver:
				cancel()
			case <-bounded.Done():
			}
		}()
		return bounded, cancel
	}
	e, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: services, CloseGrace: grace,
		Now: func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }}, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	again := func(t *testing.T) {
		t.Helper()
		if end, err := owner.Run(wait.Context(t), protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("sync.reminders_again: %+v %v", end, err)
		}
	}

	if !t.Run("the plan follows the engine's clock: a reminder past on it is not handed over, one ahead of it is", func(t *testing.T) {
		again(t)
		if err := e.SettleReminders(wait.Context(t)); err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, r := range notifier.Pending() {
			titles = append(titles, r.Title)
		}
		slices.Sort(titles)
		if !slices.Equal(titles, []string{"Ahead on both"}) {
			t.Fatalf("handed %v, want only the one ahead of the engine's clock", titles)
		}
		offset.Store(0)
	}) {
		return
	}

	if !t.Run("a reminder asked for just before the app goes to the background is handed over before the suspension returns", func(t *testing.T) {
		before := scheduled(notifier)
		release := gate.arm()
		t.Cleanup(release)
		again(t)
		wait.Recv(t, "the first reminder handed over", gate.entered)
		type suspended struct {
			err    error
			handed int
		}
		returned := make(chan suspended, 1)
		go func() {
			err := e.Suspend(wait.Context(t))
			returned <- suspended{err, scheduled(notifier) - before}
		}()
		wait.Until(t, "the suspension to wait for the reminders", func() bool { return e.RemindersSettling() == 1 })
		release()
		got := wait.Recv(t, "the suspension", returned)
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.handed != 2 || len(notifier.Pending()) != 2 {
			t.Fatalf("%d reminders handed over before the suspend, want both", got.handed)
		}
		if err := e.Resume(wait.Context(t)); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}

	if !t.Run("a background pass ends at its deadline though the reminders it waits for are not all handed over", func(t *testing.T) {
		release := gate.arm()
		t.Cleanup(release)
		again(t)
		wait.Recv(t, "a reminder handed over", gate.entered)
		wait.Returns(t, "the pass, past its deadline", func() { _, _ = e.RefreshAccount(ctx, account, time.Now()) })
		release()
	}) {
		return
	}

	if !t.Run("a pass asked of a running engine is refused at once, whatever reminders are being handed over", func(t *testing.T) {
		running, err := compose.Start(ctx, compose.Options{Plan: "open", Platform: services}, mustRemindersHome(t, real))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(running.Close)
		release := gate.arm()
		t.Cleanup(release)
		c, err := client.Over(ctx, running.OwnerPipe(ctx))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if end, err := c.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("sync.reminders_again: %+v %v", end, err)
		}
		// Its deadline is far past the test's wait: refused at once, or the wait runs out.
		wait.Returns(t, "the refusal", func() { _, err = running.RefreshAccount(ctx, account, time.Now().Add(time.Hour)) })
		if !errors.Is(err, mail.ErrRunning) {
			t.Fatalf("a pass on a running engine: %v", err)
		}
		release()
	}) {
		return
	}

	t.Run("a close lets the home go though the system holds a reminder being handed over", func(t *testing.T) {
		release := gate.arm()
		t.Cleanup(release)
		again(t)
		wait.Recv(t, "a reminder handed over", gate.entered)
		_ = owner.Close()
		close(graceOver)
		wait.Returns(t, "the close, the system holding a reminder", e.Close)
		next, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: fake.Services()}, home)
		if err != nil {
			t.Fatalf("the home after the close: %v", err)
		}
		next.Close()
		release()
	})
}

// mustRemindersHome is a second home of two events, its account's id not needed.
func mustRemindersHome(t *testing.T, real time.Time) string {
	t.Helper()
	home, _ := remindersHome(t, real, 0)
	return home
}
