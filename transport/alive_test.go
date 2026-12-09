// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// gated is a command that says nothing until it takes a value from release (or release closes),
// then answers: a read, or a change (a job).
func gated(name string, read bool, release <-chan struct{}) commands.Spec {
	class := protocol.ClassChange
	if read {
		class = protocol.ClassRead
	}
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Gated", Group: "Test", Class: class, Read: read},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return commands.Result{Answer: "done"}, nil
		},
	}
}

// handTicker is one keepAlive's ticker, fired by hand; stopped closes when keepAlive stops it.
type handTicker struct {
	ch      chan time.Time
	stopped chan struct{}
}

// handTicks are the alive tickers a server started, in order, each fired by the test.
type handTicks struct {
	mu   sync.Mutex
	made []handTicker
}

// tickByHand has s's keepAlive tick only when the test fires it.
func tickByHand(s *Server) *handTicks {
	k := &handTicks{}
	s.aliveTicks = func(time.Duration) (<-chan time.Time, func()) {
		h := handTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
		k.mu.Lock()
		k.made = append(k.made, h)
		k.mu.Unlock()
		var once sync.Once
		return h.ch, func() { once.Do(func() { close(h.stopped) }) }
	}
	return k
}

func (k *handTicks) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.made)
}

// nth is the i-th ticker started, once it is.
func (k *handTicks) nth(t *testing.T, i int) handTicker {
	t.Helper()
	wait.Until(t, "a command's alive ticker", func() bool { return k.count() > i })
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.made[i]
}

// fire ticks the i-th ticker once, and fails the test when its keepAlive never takes the tick.
func (k *handTicks) fire(t *testing.T, i int) {
	t.Helper()
	h := k.nth(t, i)
	select {
	case h.ch <- time.Now():
	case <-wait.Timeout():
		t.Fatalf("the wait ran out after %v: ticker %d's tick was never taken", wait.Limit, i)
	}
}

// isClosed is whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func countAlive(evs []protocol.Event) int {
	n := 0
	for _, e := range evs {
		if e.Type == protocol.TypeAlive {
			n++
		}
	}
	return n
}

// #240: a command still running says so on its session every AliveEvery, however quiet its work,
// so a client tells an engine at work from one that stopped; nothing of it comes once it ended.
func TestARunningCommandSaysItIsAlive(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, gated("test.quiet", true, release))
	k := tickByHand(s)
	c := dial(t, s)
	p := c.start(protocol.CommandRequest{Command: "test.quiet"})
	for range 3 {
		k.fire(t, 0)
	}
	wait.Until(t, "three alive events", func() bool { return countAlive(c.sessionEvents(p.session)) == 3 })
	close(release)
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("end %+v", end)
	}
	if evs := c.sessionEvents(p.session); countAlive(evs) != 3 {
		t.Fatalf("%d alive events in %+v", countAlive(evs), evs)
	}
}

// #240: a job (a change command, run through the job table) says it is alive as a read does.
func TestARunningJobSaysItIsAlive(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, gated("test.slowjob", false, release))
	k := tickByHand(s)
	c := dial(t, s)
	p := c.start(protocol.CommandRequest{Command: "test.slowjob"})
	for range 3 {
		k.fire(t, 0)
	}
	wait.Until(t, "three alive events", func() bool { return countAlive(c.sessionEvents(p.session)) == 3 })
	close(release)
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("end %+v", end)
	}
}

// #240: an alive tick racing a command's end never comes after its terminal event, for a read or
// a job.
func TestNoAliveComesAfterTheEnd(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, gated("test.briefread", true, release), gated("test.briefjob", false, release))
	k := tickByHand(s)
	c := dial(t, s)
	var sessions []acp.SessionId
	for i := range 60 {
		name := "test.briefread"
		if i%2 == 1 {
			name = "test.briefjob"
		}
		p := c.start(protocol.CommandRequest{Command: name})
		h := k.nth(t, i)
		// The tick and the command's end race.
		go func() {
			select {
			case h.ch <- time.Now():
			case <-h.stopped:
			}
		}()
		select {
		case release <- struct{}{}:
		case <-wait.Timeout():
			t.Fatalf("the wait ran out after %v: command %d never ran", wait.Limit, i)
		}
		p.end()
		wait.Until(t, "the command's alive ticker to stop", func() bool { return isClosed(h.stopped) })
		sessions = append(sessions, p.session)
	}
	// What a stopped ticker's keepAlive sent is queued on the connection before this answer.
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("about: %+v", end)
	}
	for _, s := range sessions {
		evs := c.sessionEvents(s)
		if len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
			t.Fatalf("an event after the end: %+v", evs)
		}
	}
}

// #240: a held engine (suspended) is not at work on a command that waits for its release, so its
// client hears nothing of it until then.
func TestAHeldCommandIsNotAlive(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, gated("test.quiet", true, release))
	k := tickByHand(s)
	c := dial(t, s)
	s.Hold()
	p := c.start(protocol.CommandRequest{Command: "test.quiet"})
	wait.Until(t, "the command to wait for the release", func() bool { return s.WaitingRelease() == 1 })
	if n := k.count(); n > 0 {
		t.Fatalf("%d alive tickers while held", n)
	}
	s.Release()
	k.fire(t, 0)
	wait.Until(t, "an alive event once released", func() bool { return countAlive(c.sessionEvents(p.session)) > 0 })
	close(release)
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("after release: %+v", end)
	}
}

// #240: two prompts on one session each keep their own alive events: the first one's end leaves
// the second one alive.
func TestOverlappingPromptsOnOneSessionKeepTheirOwnAlive(t *testing.T) {
	releaseShort, releaseLong := make(chan struct{}), make(chan struct{})
	s := newTestServer(t, gated("test.short", true, releaseShort), gated("test.long", true, releaseLong))
	k := tickByHand(s)
	c := dial(t, s)
	sess, err := c.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	prompt := func(name string) chan error {
		done := make(chan error, 1)
		b, _ := json.Marshal(protocol.CommandRequest{Command: name})
		go func() {
			_, err := c.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}})
			done <- err
		}()
		return done
	}
	short := prompt("test.short")
	k.fire(t, 0)
	wait.Until(t, "the short one alive", func() bool { return countAlive(c.sessionEvents(sess.SessionId)) > 0 })
	long := prompt("test.long")
	k.nth(t, 1)
	close(releaseShort)
	if err := wait.Recv(t, "the short prompt's end", short); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		k.fire(t, 1)
	}
	close(releaseLong)
	if err := wait.Recv(t, "the long prompt's end", long); err != nil {
		t.Fatal(err)
	}
	evs := c.sessionEvents(sess.SessionId)
	first := -1
	for i, e := range evs {
		if protocol.Terminal(e) {
			first = i
			break
		}
	}
	if first < 0 || countAlive(evs[first:]) < 5 {
		t.Fatalf("the long one went quiet once the short one ended: %+v", evs)
	}
}
