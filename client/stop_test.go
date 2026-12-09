// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package client

import (
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// A daemon from before daemon.stop answers unknown_command: it is stopped by its signal.
func TestStopFallsBackToTheSignalForAnOldDaemon(t *testing.T) {
	if !fallsBackToSignal(&EventError{Code: protocol.CodeUnknownCommand}) {
		t.Error("unknown_command doesn't fall back")
	}
	if fallsBackToSignal(&JobsRunningError{}) {
		t.Error("jobs running falls back to the signal")
	}
}
