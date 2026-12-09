// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package mcp

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/outwright/outwright-engine/fakes/wait"
)

func TestTheStartedPathIsKeptOnlyForTheRunningFile(t *testing.T) {
	dir := t.TempDir()
	running := filepath.Join(dir, "outwright")
	other := filepath.Join(dir, "other")
	link := filepath.Join(dir, "link")
	for _, p := range []string{running, other} {
		if err := os.WriteFile(p, []byte(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(running, link); err != nil {
		t.Fatal(err)
	}
	if got := sameFileOr(link, running); got != link {
		t.Fatalf("a symlink to the running file gave %q, want it kept", got)
	}
	if got := sameFileOr(other, running); got != running {
		t.Fatalf("a path to another file gave %q, want the running file", got)
	}
	if got := sameFileOr(filepath.Join(dir, "gone"), running); got != running {
		t.Fatalf("a missing path gave %q, want the running file", got)
	}
}

func TestAHandoverNamingAnotherFdIsIgnored(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t.Setenv(handoverEnv, "fd:"+strconv.Itoa(int(f.Fd())))
	if r := takeResume(bytes.NewReader(nil)); r != nil {
		t.Fatal("a file that is no pipe was read as a session")
	}
}

// handoverSocket is a fresh socket pair: the end takeResume is given (it closes it) and the
// writer's end, closed by the test.
func handoverSocket(t *testing.T) (int, int) {
	t.Helper()
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(p[1]) })
	return p[0], p[1]
}

func TestAHandoverThatStaysEmptyDoesNotHoldTheServer(t *testing.T) {
	r, _ := handoverSocket(t)
	t.Setenv(handoverEnv, "fd:"+strconv.Itoa(r))
	// The read is cut off at its deadline, given here as one already past.
	deadline := handoverDeadline
	asked := 0
	handoverDeadline = func() time.Time { asked++; return time.Now() }
	t.Cleanup(func() { handoverDeadline = deadline })
	var got *resume
	wait.Returns(t, "the read of an empty handover", func() { got = takeResume(bytes.NewReader(nil)) })
	if got != nil {
		t.Fatal("an empty handover was read as a session")
	}
	if asked != 1 {
		t.Fatalf("the read took its deadline %d times, want once", asked)
	}
}

// The handover's read is given handoverWait.
func TestTheHandoverIsGivenItsWait(t *testing.T) {
	before := time.Now()
	at := handoverDeadline()
	after := time.Now()
	if at.Before(before.Add(handoverWait)) || at.After(after.Add(handoverWait)) {
		t.Fatalf("the handover's deadline is %v after the read, want %v", at.Sub(before), handoverWait)
	}
}

func TestAWholeHandoverIsTakenThoughItsWriterStays(t *testing.T) {
	r, w := handoverSocket(t)
	want := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"), Carry: []byte("{")}
	line, err := want.line()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(w, line); err != nil {
		t.Fatal(err)
	}
	t.Setenv(handoverEnv, "fd:"+strconv.Itoa(r))
	got := takeResume(bytes.NewReader(nil))
	if got == nil || !bytes.Equal(got.Init, want.Init) || !bytes.Equal(got.Carry, want.Carry) {
		t.Fatalf("took %+v, want the whole line written", got)
	}
}

func TestALineThatIsNoHandoverIsServed(t *testing.T) {
	line := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
	t.Setenv(handoverEnv, "stdin")
	got := takeResume(bytes.NewReader(append(bytes.Clone(line), "more"...)))
	if got == nil || len(got.Init) != 0 || !bytes.Equal(got.Carry, line) {
		t.Fatalf("took %+v, want the client's line given back as input", got)
	}
}

func TestATryStoppedIsGivenUpAtOnce(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Its own wait is an hour: only the stop ends it before the test's wait runs out.
	wait.Returns(t, "a stopped try", func() { _, err = confirm(ctx, r, time.Hour) })
	if err == nil {
		t.Fatal("a stopped try was taken")
	}
}

func TestAChildThatNeverReadsItsHandshakeIsGivenUp(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep here")
	}
	// A handshake larger than a pipe holds, to a child that never reads it.
	hs := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"pad":"` +
		strings.Repeat("x", 1<<20) + `"}}}` + "\n"),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")}
	// The try's wait is given as already over: the write it cannot finish is given up.
	wait.Returns(t, "a try of a child that never reads", func() {
		_, err = startChild(context.Background(), sleep, []string{"30"}, hs, 0)
	})
	if err == nil {
		t.Fatal("a child that never read the handshake was taken")
	}
}

func TestASessionOnStandardInputEndsPromptlyWhenStopped(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inW.Close(); _ = inR.Close() }()
	endsPromptly(t, inR)
}
