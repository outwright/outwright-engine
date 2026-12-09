// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// stopping is a daemon listening on its socket with the test's jobs, and a client of it.
func stopping(t *testing.T) (*testClient, *Server, <-chan error) {
	t.Helper()
	cfg := testConfig(t, blocking, asking)
	s, done := serving(t, cfg)
	waitForSocket(t, cfg.Home)
	return dialSocket(t, cfg.Home), s, done
}

// stops waits for the daemon to stop, which it must do cleanly (Listen answering nil, so the
// process exits 0 and launchd leaves it stopped).
func stops(t *testing.T, done <-chan error) {
	t.Helper()
	if err := wait.Recv(t, "the daemon to stop", done); err != nil {
		t.Errorf("the daemon stopped with %v", err)
	}
}

func stop(c *testClient, params map[string]string) protocol.Event {
	_, end := c.run(protocol.CommandRequest{Command: protocol.ControlStop, Params: params})
	return end
}

func TestStopWithNoJobStops(t *testing.T) {
	c, _, done := stopping(t)
	if end := stop(c, nil); end.Type != protocol.TypeResult {
		t.Fatalf("stop: %+v", end)
	}
	stops(t, done)
}

func TestStopRefusesWhileAJobRuns(t *testing.T) {
	c, s, _ := stopping(t)
	running := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	end := stop(c, nil)
	if end.Type != protocol.TypeError || end.Code != protocol.CodeJobsRunning {
		t.Fatalf("stop: %+v", end)
	}
	var p struct {
		Jobs []Snapshot `json:"jobs"`
	}
	if err := json.Unmarshal(end.Payload, &p); err != nil || len(p.Jobs) != 1 || p.Jobs[0].ID != running {
		t.Fatalf("the jobs named %s: %v", end.Payload, err)
	}
	// The refusal is decided and answered within the stop's prompt, so it has ended by now.
	if s.stopped() {
		t.Fatal("the daemon stopped")
	}
}

func TestStopRefusesWhileAJobWaitsOnTheOwner(t *testing.T) {
	c, _, _ := stopping(t)
	parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, parked) == StateWaiting })
	if end := stop(c, nil); end.Code != protocol.CodeJobsRunning {
		t.Fatalf("stop: %+v", end)
	}
}

func TestForceStopsAnyway(t *testing.T) {
	c, _, done := stopping(t)
	c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	if end := stop(c, map[string]string{"force": "true"}); end.Type != protocol.TypeResult {
		t.Fatalf("stop: %+v", end)
	}
	stops(t, done)
}

func TestWhenDoneAnswersAtOnceAndStopsAfterTheLastJob(t *testing.T) {
	c, s, done := stopping(t)
	parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, parked) == StateWaiting })
	// The stop answers while the job still waits: it never waits for the job to end.
	if end := stop(c, map[string]string{"when_done": "true"}); end.Type != protocol.TypeResult {
		t.Fatalf("stop: %+v", end)
	}
	if got := stateOf(t, c, parked); got != StateWaiting {
		t.Fatalf("the job is %q once the stop answered", got)
	}
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Code != protocol.CodeStopping {
		t.Fatalf("a new command while stopping: %+v", end)
	}
	// The stop and the refused command have both been handled by now.
	if s.stopped() {
		t.Fatal("stopped with a job waiting")
	}
	c.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": parked}})
	stops(t, done)
}

func TestStopTakesOneOfForceAndWhenDone(t *testing.T) {
	c, _, _ := stopping(t)
	if end := stop(c, map[string]string{"force": "true", "when_done": "true"}); end.Code != protocol.CodeInvalidInput {
		t.Fatalf("stop: %+v", end)
	}
}
