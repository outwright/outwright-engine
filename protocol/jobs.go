// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import "time"

// JobState is where a job stands. A waiting job is parked on the owner.
type JobState string

// The job states.
const (
	JobRunning   JobState = "running"
	JobWaiting   JobState = "waiting"
	JobDone      JobState = "done"
	JobFailed    JobState = "failed"
	JobDeclined  JobState = "declined"
	JobCancelled JobState = "cancelled"
)

// JobSnapshot is a job as daemon.jobs and daemon.cancel answer it.
type JobSnapshot struct {
	ID          string     `json:"id"`
	Command     string     `json:"command"`
	State       JobState   `json:"state"`
	Interactive bool       `json:"interactive"`
	Started     time.Time  `json:"started"`
	Ended       *time.Time `json:"ended,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}
