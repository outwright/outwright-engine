// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

package client

import (
	"errors"
	"time"
)

var errNotHere = errors.New("client: the daemon does not run on this system yet")

func start(string, string) error { return errNotHere }

// Children are the daemons this process started that have not ended; none on this system.
func Children() []int { return nil }

// Adopt makes daemons a process before an exec started this process's own; no exec here.
func Adopt([]int) {}

// signalStop stops the daemon of home; not on this system yet.
func signalStop(string, time.Duration) error { return errNotHere }

func waitStopped(string, time.Duration) error { return errNotHere }
