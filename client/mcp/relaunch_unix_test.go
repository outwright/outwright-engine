// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package mcp

import (
	"bytes"
	"context"
	"github.com/outwright/outwright-engine/fakes/wait"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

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

// On unix the session is handed over through a socket named by an environment variable: only a
// socket is read, a read is cut off at its deadline and keeps a whole line it got, a line that is
// no handover is the client's own, and a try that is stopped or a child that never reads is given up.
func TestTheHandoverOnUnix(t *testing.T) {
	handshake := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"),
		Initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"), Carry: []byte("{")}
	deadlineIn := func(d time.Duration) *int {
		asked := new(int)
		was := handoverDeadline
		handoverDeadline = func() time.Time { *asked++; return time.Now().Add(d) }
		t.Cleanup(func() { handoverDeadline = was })
		return asked
	}

	if !t.Run("the started path is kept only for the running file", func(t *testing.T) {
		dir := t.TempDir()
		running, other, link := filepath.Join(dir, "outwright"), filepath.Join(dir, "other"), filepath.Join(dir, "link")
		for _, p := range []string{running, other} {
			if err := os.WriteFile(p, []byte(p), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(running, link); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]string{link: link, other: running, filepath.Join(dir, "gone"): running} {
			if got := sameFileOr(path, running); got != want {
				t.Errorf("%s gave %q, want %q", filepath.Base(path), got, want)
			}
		}
	}) {
		return
	}

	if !t.Run("a handover is read from a socket only, whole, though its writer stays", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "x")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		t.Setenv(handoverEnv, "fd:"+strconv.Itoa(int(f.Fd())))
		if r := takeResume(bytes.NewReader(nil)); r != nil {
			t.Fatal("a file that is no socket was read as a session")
		}
		r, w := handoverSocket(t)
		line, err := handshake.line()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Write(w, line); err != nil {
			t.Fatal(err)
		}
		t.Setenv(handoverEnv, "fd:"+strconv.Itoa(r))
		deadlineIn(time.Millisecond)
		if got := takeResume(bytes.NewReader(nil)); got == nil || !bytes.Equal(got.Init, handshake.Init) || !bytes.Equal(got.Carry, handshake.Carry) {
			t.Fatalf("took %+v, want the whole line written", got)
		}
	}) {
		return
	}

	if !t.Run("an empty handover is cut off at its deadline and does not hold the server", func(t *testing.T) {
		r, _ := handoverSocket(t)
		t.Setenv(handoverEnv, "fd:"+strconv.Itoa(r))
		asked := deadlineIn(0)
		var got *resume
		wait.Returns(t, "the read of an empty handover", func() { got = takeResume(bytes.NewReader(nil)) })
		if got != nil || *asked != 1 {
			t.Fatalf("took %+v after asking the deadline %d times, want nothing after once", got, *asked)
		}
	}) {
		return
	}

	if !t.Run("a line that is no handover is the client's own and is served", func(t *testing.T) {
		t.Setenv(handoverEnv, "stdin")
		got := takeResume(bytes.NewReader(append(bytes.Clone(handshake.Init), "more"...)))
		if got == nil || len(got.Init) != 0 || !bytes.Equal(got.Carry, handshake.Init) {
			t.Fatalf("took %+v, want the client's line given back as input", got)
		}
	}) {
		return
	}

	if !t.Run("a try that is stopped, and a child that never reads its handshake, are given up", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		wait.Returns(t, "a stopped try", func() { _, err = confirm(ctx, pr, time.Hour) })
		if err == nil {
			t.Fatal("a stopped try was taken")
		}
		sleep, lookErr := exec.LookPath("sleep")
		if lookErr != nil {
			t.Skip("no sleep here")
		}
		big := resume{Init: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"pad":"` + strings.Repeat("x", 1<<20) + `"}}}` + "\n"),
			Initialized: handshake.Initialized}
		wait.Returns(t, "a try of a child that never reads", func() { _, err = startChild(context.Background(), sleep, []string{"30"}, big, 0) })
		if err == nil {
			t.Fatal("a child that never read the handshake was taken")
		}
	}) {
		return
	}

	if !t.Run("a session on standard input ends promptly when stopped", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
		endsPromptly(t, inR)
	}) {
		return
	}
}
