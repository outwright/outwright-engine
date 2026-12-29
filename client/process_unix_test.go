// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package client

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// Stopping and keeping track of daemons through their lock and their pids, with small helper
// processes in place of daemons.
func TestStoppingAProcessByItsLock(t *testing.T) {
	sleeper := func(t *testing.T) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	script := func(t *testing.T) string {
		t.Helper()
		daemon := t.TempDir() + "/daemon"
		if err := os.WriteFile(daemon, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return daemon
	}
	if !t.Run("a lock left by a crashed daemon, its pid since another process's, names no one to stop", func(t *testing.T) {
		home := testHome(t)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		other := sleeper(t)
		if err := os.WriteFile(protocol.LockPath(home), []byte(strconv.Itoa(other.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := stopWithin(home, false, false, wait.Limit); err != nil {
			t.Fatal(err)
		}
		if err := other.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("Stop signalled a process no daemon lock named: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a stop waits for the pid of a daemon that has taken the lock and not yet written it", func(t *testing.T) {
		home := testHome(t)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(protocol.LockPath(home), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		daemon := exec.Command("sleep", "30")
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { _ = daemon.Wait(); close(exited) }()
		t.Cleanup(func() { _ = daemon.Process.Kill() })
		// The pid is written once Stop has looked and found none: it comes while Stop waits for it.
		looked := false
		pause := pidPause
		pidPause = func() {
			if !looked {
				looked = true
				_, _ = f.WriteAt([]byte(strconv.Itoa(daemon.Process.Pid)), 0)
			}
		}
		t.Cleanup(func() { pidPause = pause })
		// The file is closed only once the goroutine that unlocks it is done with it.
		unlocked := make(chan struct{})
		defer func() { _ = daemon.Process.Kill(); wait.Recv(t, "the lock to be given up", unlocked) }()
		go func() {
			defer close(unlocked)
			<-exited
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) // the lock dies with the process
		}()
		if err := stopWithin(home, false, false, wait.Limit); err != nil {
			t.Fatal(err)
		}
		if !looked {
			t.Fatal("Stop never looked for a pid it had to wait for")
		}
		wait.Recv(t, "the daemon that holds the lock to end after Stop", exited)
	}) {
		return
	}
	if !t.Run("a started daemon and an adopted one are children until they end, and a reused pid is not let go early", func(t *testing.T) {
		dir := t.TempDir()
		daemon := script(t)
		before := Children()
		if err := start(daemon, dir); err != nil {
			t.Fatal(err)
		}
		var pid int
		for _, p := range Children() {
			if !slices.Contains(before, p) {
				pid = p
			}
		}
		if pid == 0 {
			t.Fatal("the daemon started is not among the children")
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		wait.Until(t, "a daemon that ended to be a child no more", func() bool { return !slices.Contains(Children(), pid) })

		// A daemon a process before an exec started, so a child no Wait of this one's reaps.
		cmd := exec.Command(daemon)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		adopted := cmd.Process.Pid
		Adopt([]int{adopted})
		if !slices.Contains(Children(), adopted) {
			t.Fatal("an adopted daemon is not handed on at the next move")
		}
		if err := syscall.Kill(adopted, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		wait.Until(t, "an adopted daemon that ended to be a child no more", func() bool { return !slices.Contains(Children(), adopted) })
		var ws unix.WaitStatus
		if _, err := unix.Wait4(adopted, &ws, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
			t.Fatalf("the ended daemon was not reaped: %v", err)
		}

		const reused = 1 << 30 // no real process
		first := track(reused)
		second := track(reused) // the system gave the pid to a later daemon
		first()
		if !slices.Contains(Children(), reused) {
			t.Fatal("the end of an earlier start let go of the later daemon with its pid")
		}
		second()
		if slices.Contains(Children(), reused) {
			t.Fatal("a daemon that ended is still a child")
		}
	}) {
		return
	}
	t.Run("a daemon from before daemon.stop answers unknown_command and is stopped by its signal", func(t *testing.T) {
		if !fallsBackToSignal(&EventError{Code: protocol.CodeUnknownCommand}) {
			t.Error("unknown_command doesn't fall back")
		}
		if fallsBackToSignal(&JobsRunningError{}) {
			t.Error("jobs running falls back to the signal")
		}
	})
}
