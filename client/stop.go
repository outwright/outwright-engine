// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// ErrJobsRunning is a daemon that won't stop while its jobs run or wait on the owner
// (JobsRunningError names them).
var ErrJobsRunning = errors.New("client: the daemon has jobs running")

// JobsRunningError is daemon.stop refused for the jobs it names.
type JobsRunningError struct{ Jobs []protocol.JobSnapshot }

func (e *JobsRunningError) Error() string {
	return fmt.Sprintf("%v: %d", ErrJobsRunning, len(e.Jobs))
}

func (e *JobsRunningError) Unwrap() error { return ErrJobsRunning }

// stopTime is how long a stop waits for the daemon to answer and then to go.
const stopTime = 10 * time.Second

// StopDaemon asks the daemon to stop: refused while jobs run (a JobsRunningError) unless force
// (stop now) or whenDone (stop once they end).
func (c *Client) StopDaemon(ctx context.Context, force, whenDone bool) error {
	params := map[string]string{}
	if force {
		params["force"] = "true"
	}
	if whenDone {
		params["when_done"] = "true"
	}
	end, err := c.Run(ctx, protocol.CommandRequest{Command: protocol.ControlStop, Params: params}, nil)
	if err != nil {
		return err
	}
	if end.Type != protocol.TypeError {
		return nil
	}
	if end.Code == protocol.CodeJobsRunning {
		var p struct {
			Jobs []protocol.JobSnapshot `json:"jobs"`
		}
		_ = json.Unmarshal(end.Payload, &p)
		return &JobsRunningError{Jobs: p.Jobs}
	}
	return &EventError{Code: end.Code, Msg: end.Msg, Use: end.Use, Param: end.Param}
}

// Stop stops the daemon of home, if one runs, and waits for it to go; one with jobs running is
// left running (ErrJobsRunning).
func Stop(home string) error { return StopWith(home, false, false) }

// StopWith stops the daemon of home through daemon.stop (force, whenDone as StopDaemon's) and,
// unless whenDone, waits for it to go. A daemon from before daemon.stop, or one that doesn't
// answer, is stopped by its signal.
func StopWith(home string, force, whenDone bool) error { return stopWithin(home, force, whenDone, 0) }

// stopWithin is StopWith with its waits limit long, or the usual ones when limit is zero.
func stopWithin(home string, force, whenDone bool, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within(limit, stopTime))
	defer cancel()
	c, err := Dial(ctx, home, NoStart(), JobControl())
	if err != nil {
		return signalStop(home, within(limit, startWait))
	}
	err = c.StopDaemon(ctx, force, whenDone)
	_ = c.Close()
	switch {
	case err == nil && whenDone:
		return nil
	case err == nil:
		return waitStopped(home, within(limit, stopTime))
	case fallsBackToSignal(err):
		return signalStop(home, within(limit, startWait))
	}
	return err
}

// fallsBackToSignal is a stop refusal that is no refusal: a daemon from before daemon.stop.
func fallsBackToSignal(err error) bool {
	var ee *EventError
	return errors.As(err, &ee) && ee.Code == protocol.CodeUnknownCommand
}
