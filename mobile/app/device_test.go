// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import "testing"

type phoneName string

func (p phoneName) Name() string { return string(p) }

// The phone's own name for itself is the name a setup carries, not the Go host name ("localhost").
func TestThePhonesNameReachesTheEngine(t *testing.T) {
	s := &Services{Device: phoneName("iPhone")}
	if got := s.platform().DeviceName(); got != "iPhone" {
		t.Errorf("got %q", got)
	}
}
