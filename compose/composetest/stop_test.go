// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package composetest_test

// The client stopping a daemon with jobs running (client.StopWith, the stale daemon's
// replacement), against a daemon served in this process with a job that blocks.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/transport"
)

// shortHome is a home whose socket path fits the system's limit.
func shortHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ows")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "h")
}

// blockingJob runs until it is cancelled.
var blockingJob = commands.Spec{
	Command: protocol.Command{Name: "test.block", Title: "Block", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
		<-ctx.Done()
		return commands.Result{}, ctx.Err()
	},
}

// inProcess serves a daemon of version on home in this process, with a job that blocks; the
// channel it answers is closed once Listen has returned.
func inProcess(t *testing.T, home, version string) <-chan struct{} {
	t.Helper()
	reg := commands.NewRegistry()
	reg.Add(commands.About(version, "open", home))
	reg.Add(blockingJob)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = transport.Serve(ctx, transport.Config{Home: home, Version: version, Plan: "open", Registry: reg})
	}()
	t.Cleanup(func() {
		cancel()
		wait.Recv(t, "the in-process daemon to stop", done)
	})
	wait.Until(t, "the in-process daemon to answer", func() bool {
		c, err := client.Dial(ctx, home, client.NoStart(), client.JobControl())
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	return done
}

// stillServes fails the test unless the daemon on home takes a new connection and answers a
// command on it: one told to stop closes its socket as it is told.
func stillServes(t *testing.T, home string) {
	t.Helper()
	c, err := client.Dial(context.Background(), home, client.NoStart(), client.JobControl())
	if err != nil {
		t.Fatalf("the daemon stopped: %v", err)
	}
	defer c.Close()
	if end, err := c.Run(wait.Context(t), protocol.CommandRequest{Command: "about"}, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("the daemon stopped answering: %+v %v", end, err)
	}
}

// busy starts the blocking job on a client of home that stays connected.
func busy(t *testing.T, home string) {
	t.Helper()
	c, err := client.Dial(context.Background(), home, client.NoStart(), client.JobControl())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	go func() { _, _ = c.Run(context.Background(), protocol.CommandRequest{Command: "test.block"}, nil) }()
	wait.Until(t, "the job to run", func() bool {
		jobs, err := c.Jobs(context.Background())
		return err == nil && len(jobs) == 1
	})
}

// A daemon with a job running is not stopped by the client without its force, nor replaced by a
// newer one: the job is named, and the daemon keeps serving.
func TestAJobKeepsADaemonFromStopping(t *testing.T) {
	if !t.Run("stopping refuses while a job runs and names it, and stops at the force", func(t *testing.T) {
		home := shortHome(t)
		done := inProcess(t, home, "0.3.0")
		busy(t, home)
		err := client.StopWith(home, false, false)
		var running *client.JobsRunningError
		if !errors.Is(err, client.ErrJobsRunning) || !errors.As(err, &running) || len(running.Jobs) != 1 || running.Jobs[0].Command != "test.block" {
			t.Fatalf("stop: %v", err)
		}
		stillServes(t, home)
		if err := client.StopWith(home, true, false); err != nil {
			t.Fatalf("force: %v", err)
		}
		wait.Recv(t, "the daemon to stop at the force", done)
	}) {
		return
	}
	t.Run("a stale daemon with a job is not replaced by the newer one", func(t *testing.T) {
		home := shortHome(t)
		done := inProcess(t, home, "0.2.0")
		busy(t, home)
		_, err := client.Dial(context.Background(), home, client.WithVersion("0.3.0"), client.WithDaemon("/nonexistent/outwrightd"))
		if !errors.Is(err, client.ErrJobsRunning) {
			t.Fatalf("dial: %v", err)
		}
		stillServes(t, home)
		select {
		case <-done:
			t.Fatal("the stale daemon was stopped with its job")
		default:
		}
	})
}
