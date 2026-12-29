// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package client

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/outwright/outwright-engine/protocol"
)

// pidPause is the pause between two looks for the pid of a daemon that holds the lock; a test
// sets it to write the pid on the first look, so it comes while Stop waits for it.
var pidPause = func() { time.Sleep(20 * time.Millisecond) }

// waitStopped waits for the daemon of home to let go of its lock, for at most d.
func waitStopped(home string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		f, err := os.Open(protocol.LockPath(home))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		}
		_ = f.Close()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("client: the daemon did not stop")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startCommand is the daemon for home, run in a session of its own.
func startCommand(daemon, home string) *exec.Cmd {
	cmd := exec.Command(daemon)
	cmd.Env = append(os.Environ(), "OUTWRIGHT_HOME="+home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// started are the daemons this process started that have not ended, each by the start that
// made it its (a pid the system reuses is another start).
var started = struct {
	sync.Mutex
	pids map[int]uint64
	last uint64
}{pids: map[int]uint64{}}

// track makes pid a child this process has started, until forget: forget lets go of that start
// only, never a later one of a reused pid.
func track(pid int) (forget func()) {
	started.Lock()
	started.last++
	gen := started.last
	started.pids[pid] = gen
	started.Unlock()
	return func() {
		started.Lock()
		if started.pids[pid] == gen {
			delete(started.pids, pid)
		}
		started.Unlock()
	}
}

// Children are the daemons this process started that have not ended: a process that becomes
// another program (exec) hands them on, for the new one to reap.
func Children() []int {
	started.Lock()
	defer started.Unlock()
	out := make([]int, 0, len(started.pids))
	for pid := range started.pids {
		out = append(out, pid)
	}
	slices.Sort(out)
	return out
}

// start runs the daemon for home in a session of its own, so it outlives this client.
func start(daemon, home string) error {
	cmd := startCommand(daemon, home)
	if err := cmd.Start(); err != nil {
		return err
	}
	forget := track(cmd.Process.Pid)
	// A daemon that finds another already serving exits at once; reap it either way.
	go func() {
		_ = cmd.Wait()
		forget()
	}()
	return nil
}

// signalStop stops the daemon of home by its signal, if one runs, and waits for it to go: for a
// daemon from before daemon.stop, or one that doesn't answer. The pid in the lock file is
// believed only while a daemon holds the lock: after a crash or a restart it may name any other
// process. It waits at most d for the pid and again for the daemon to go.
func signalStop(home string, d time.Duration) error {
	f, err := os.Open(protocol.LockPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err == nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return nil // nobody holds it: no daemon runs
	} else if !errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	// A daemon writes its pid just after taking the lock: wait for it.
	pid := 0
	deadline := time.Now().Add(d)
	for {
		b, err := os.ReadFile(protocol.LockPath(home))
		if err != nil {
			return err
		}
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
			pid = n
			break
		}
		if time.Now().After(deadline) {
			return errors.New("client: a daemon holds the lock but has not said its pid")
		}
		pidPause()
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	deadline = time.Now().Add(d)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("client: the daemon (pid %d) did not stop", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// Adopt makes daemons a process before an exec started this process's own: they are children
// as those start starts, reaped when they end and handed on again by Children.
func Adopt(pids []int) {
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		started.Lock()
		_, known := started.pids[pid]
		started.Unlock()
		if known {
			continue
		}
		forget := track(pid)
		go func() {
			var ws unix.WaitStatus
			for {
				if _, err := unix.Wait4(pid, &ws, 0, nil); !errors.Is(err, unix.EINTR) {
					break
				}
			}
			forget()
		}()
	}
}
