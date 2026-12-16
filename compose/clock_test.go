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

// An engine given its own clock (Options.Now, an e2e build's offset) plans the reminders on it:
// one already past on that clock is not handed over, one still ahead of it is.
func TestTheReminderPlanFollowsTheEnginesClock(t *testing.T) {
	ctx := context.Background()
	real := time.Now()
	ahead := 2 * time.Hour
	home, _ := remindersHome(t, real, ahead)
	notifier := &fake.Notifier{}
	services := fake.Services()
	services.Notify = notifier
	o := compose.Options{Plan: "open", Platform: services, Now: func() time.Time { return time.Now().Add(ahead) }}
	e, err := compose.OpenOnce(ctx, o, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("sync.reminders_again: %+v %v", end, err)
	}
	// The reminders are handed over beside the command's answer.
	if err := e.SettleReminders(ctx); err != nil {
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
}

// A reminder asked for just before the app goes to the background is handed over before the
// engine suspends (#178), though the system is slow to take each one.
func TestRemindersAskedForAreHandedOverBeforeTheSuspend(t *testing.T) {
	ctx := context.Background()
	home, _ := remindersHome(t, time.Now(), 0)
	entered, held := make(chan struct{}, 4), make(chan struct{})
	notifier := &fake.Notifier{Before: func(op, _ string) {
		if op == "schedule" {
			entered <- struct{}{}
			<-held
		}
	}}
	services := fake.Services()
	services.Notify = notifier
	e, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: services}, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	// Opened before the engine closes, should the test end first.
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(held) }) })
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("sync.reminders_again: %+v %v", end, err)
	}
	// The system holds the first reminder while the suspension begins; what the suspension has
	// handed over is counted the moment it returns.
	wait.Recv(t, "the first reminder handed over", entered)
	type suspended struct {
		err    error
		handed int
	}
	returned := make(chan suspended, 1)
	go func() {
		err := e.Suspend(wait.Context(t))
		returned <- suspended{err, len(notifier.Pending())}
	}()
	wait.Until(t, "the suspension to wait for the reminders", func() bool { return e.RemindersSettling() == 1 })
	release.Do(func() { close(held) })
	got := wait.Recv(t, "the suspension", returned)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.handed != 2 {
		t.Fatalf("%d reminders handed over before the suspend, want 2", got.handed)
	}
}

// A background pass on a one-shot engine ends at its deadline, though the reminders it waits for
// are not all handed over by then: the system takes each slowly (#178).
func TestABackgroundPassEndsAtItsDeadlineThoughTheRemindersWait(t *testing.T) {
	ctx := context.Background()
	home, account := remindersHome(t, time.Now(), 0)
	entered, held := make(chan struct{}, 4), make(chan struct{})
	notifier := &fake.Notifier{Before: func(op, _ string) {
		if op == "schedule" {
			entered <- struct{}{}
			<-held
		}
	}}
	services := fake.Services()
	services.Notify = notifier
	e, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: services}, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	t.Cleanup(func() { close(held) })
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("sync.reminders_again: %+v %v", end, err)
	}
	// The system holds the reminders for good; the pass's deadline is reached already.
	wait.Recv(t, "a reminder handed over", entered)
	wait.Returns(t, "the pass, past its deadline", func() { _, _ = e.RefreshAccount(ctx, account, time.Now()) })
}

// A one-shot engine's close lets the home go though the system holds a reminder being handed over
// for good: an app's background work must let go of its files before iOS suspends it (#301).
func TestACloseLetsTheHomeGoThoughTheRemindersWait(t *testing.T) {
	ctx := context.Background()
	home, _ := remindersHome(t, time.Now(), 0)
	entered, held := make(chan struct{}, 4), make(chan struct{})
	notifier := &fake.Notifier{Before: func(op, _ string) {
		if op == "schedule" {
			entered <- struct{}{}
			<-held
		}
	}}
	services := fake.Services()
	services.Notify = notifier
	// The close's grace ends when the test says: once the reminder is held.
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
	e, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: services, CloseGrace: grace}, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(held) })
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("sync.reminders_again: %+v %v", end, err)
	}
	wait.Recv(t, "a reminder handed over", entered)
	owner.Close()
	close(graceOver)
	wait.Returns(t, "the close, the system holding a reminder", e.Close)
	again, err := compose.OpenOnce(ctx, compose.Options{Plan: "open", Platform: fake.Services()}, home)
	if err != nil {
		t.Fatalf("the home after the close: %v", err)
	}
	again.Close()
}

// A background pass asked of a running engine is refused at once, whatever reminders are being
// handed over meanwhile (#178).
func TestABackgroundPassOnARunningEngineIsRefusedAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	home, account := remindersHome(t, time.Now(), 0)
	held := make(chan struct{})
	notifier := &fake.Notifier{Before: func(op, _ string) {
		if op == "schedule" {
			<-held
		}
	}}
	services := fake.Services()
	services.Notify = notifier
	e, err := compose.Start(ctx, compose.Options{Plan: "open", Platform: services}, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	t.Cleanup(func() { close(held) })
	owner, err := client.Over(ctx, e.OwnerPipe(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if end, err := owner.Run(ctx, protocol.CommandRequest{Command: "sync.reminders_again"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("sync.reminders_again: %+v %v", end, err)
	}
	// Its deadline is far past the test's wait: refused at once, or the wait runs out.
	wait.Returns(t, "the refusal", func() { _, err = e.RefreshAccount(ctx, account, time.Now().Add(time.Hour)) })
	if !errors.Is(err, mail.ErrRunning) {
		t.Fatalf("a pass on a running engine: %v", err)
	}
}
