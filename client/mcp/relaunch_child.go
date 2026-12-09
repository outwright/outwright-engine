// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// startChild starts exe with args as a new server beside this process and hands it the
// client's handshake as the first line of its input (never in its environment or arguments),
// giving it back once it took the session: its first line is the tools' change. A stop of ctx,
// a start that fails or a server that does not take the handshake within wait is an error, the
// child stopped and reaped.
func startChild(ctx context.Context, exe string, args []string, handshake resume, wait time.Duration) (*successor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	line, err := resume{Init: handshake.Init, Initialized: handshake.Initialized}.line()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = withHandover(os.Environ(), "stdin")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &successor{in: in, wait: func() { _ = cmd.Wait() }, kill: func() { _ = cmd.Process.Kill() }}
	stop := func() {
		_ = in.Close()
		child.kill()
		child.wait()
	}
	// A child that never reads its input must not hold the try: the write is given up with
	// the wait, the child stopped.
	if err := writeWithin(ctx, in, line, wait); err != nil {
		stop()
		return nil, err
	}
	took, err := confirm(ctx, out, wait)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		stop()
		return nil, err
	}
	child.out = took
	return child, nil
}

// writeWithin writes b to w, giving up when wait passes or ctx stops; the caller then closes w
// (and stops its reader), which ends the write.
func writeWithin(ctx context.Context, w io.Writer, b []byte, wait time.Duration) error {
	done := make(chan error, 1)
	go func() {
		_, err := w.Write(b)
		done <- err
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return errors.New("mcp: the new server did not read the handshake in time")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// endChild lets a child end by closing its input, stops it when it has not soon after, and
// reaps it either way.
func endChild(s *successor) {
	_ = s.in.Close()
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := s.out.Read(buf); err != nil {
				break
			}
		}
		s.wait()
		close(done)
	}()
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		s.kill()
		<-done
	}
}

// childSwitcher moves the session to exe running beside this process, where there is no exec.
func childSwitcher(exe string) *switcher {
	args := []string{}
	if len(os.Args) > 1 {
		args = append(args, os.Args[1:]...)
	}
	return &switcher{interval: 2 * time.Second, settle: time.Second, retry: 5 * time.Second, retryCap: 5 * time.Minute, tries: 6,
		now: time.Now,
		prepare: func(ctx context.Context, hs resume) (any, error) {
			return startChild(ctx, exe, args, hs, handshakeWait)
		},
		commit: func(ctx context.Context, ready any, _ resume) (*successor, error) {
			child, ok := ready.(*successor)
			if !ok {
				return nil, errors.New("mcp: nothing prepared")
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return child, nil
		},
		abort: func(ready any) {
			if child, ok := ready.(*successor); ok {
				endChild(child)
			}
		},
		say: sayToStderr,
	}
}

// sayToStderr writes a line for the owner to the error output, which the agent's client keeps in
// its log of the server; the protocol is on the standard output alone.
func sayToStderr(line string) { _, _ = fmt.Fprintln(os.Stderr, line) }
