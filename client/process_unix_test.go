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

func TestStopLeavesAProcessNamedByAStaleLockAlone(t *testing.T) {
	home := testHome(t)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// A crashed daemon's lock file, its pid since taken by another process of the same user.
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	if err := os.WriteFile(protocol.LockPath(home), []byte(strconv.Itoa(other.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stop(home); err != nil {
		t.Fatal(err)
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("Stop signalled a process no daemon lock named: %v", err)
	}
}

func TestStopWaitsForTheLockHoldersPid(t *testing.T) {
	home := testHome(t)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// A daemon that has taken the lock and not yet written its pid.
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
	defer func() { _ = daemon.Process.Kill(); <-unlocked }()
	go func() {
		defer close(unlocked)
		<-exited
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) // the lock dies with the process
	}()
	if err := Stop(home); err != nil {
		t.Fatal(err)
	}
	if !looked {
		t.Fatal("Stop never looked for a pid it had to wait for")
	}
	wait.Recv(t, "the daemon that holds the lock to end after Stop", exited)
}

func TestAStartedDaemonIsAChildUntilItEnds(t *testing.T) {
	dir := t.TempDir()
	daemon := dir + "/daemon"
	if err := os.WriteFile(daemon, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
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
}

func TestAnAdoptedDaemonIsAChildUntilItEnds(t *testing.T) {
	dir := t.TempDir()
	daemon := dir + "/daemon"
	if err := os.WriteFile(daemon, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A daemon a process before an exec started, so a child no Wait of this one's reaps.
	cmd := exec.Command(daemon)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	Adopt([]int{pid})
	if !slices.Contains(Children(), pid) {
		t.Fatal("an adopted daemon is not handed on at the next move")
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "an adopted daemon that ended to be a child no more", func() bool { return !slices.Contains(Children(), pid) })
	var ws unix.WaitStatus
	if _, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
		t.Fatalf("the ended daemon was not reaped: %v", err)
	}
}

func TestAReusedPidIsNotLetGoByTheEarlierStart(t *testing.T) {
	const pid = 1 << 30 // no real process
	first := track(pid)
	second := track(pid) // the system gave the pid to a later daemon
	first()
	if !slices.Contains(Children(), pid) {
		t.Fatal("the end of an earlier start let go of the later daemon with its pid")
	}
	second()
	if slices.Contains(Children(), pid) {
		t.Fatal("a daemon that ended is still a child")
	}
}
