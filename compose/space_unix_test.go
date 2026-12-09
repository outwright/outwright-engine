// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose

import (
	"math"
	"testing"
)

// The room free on the home's disk is read, and a count of blocks past what an int64 holds is
// held at its largest, never wrapped round to a small or negative room.
func TestFreeSpaceOfTheHome(t *testing.T) {
	free, err := freeSpace(t.TempDir())
	if err != nil || free <= 0 {
		t.Fatalf("free %d, %v", free, err)
	}
	if got := bytesOf(math.MaxUint64/2, 4096); got != math.MaxInt64 {
		t.Fatalf("a huge disk is %d bytes", got)
	}
	if got := bytesOf(10, 0); got != 0 {
		t.Fatalf("blocks of no size are %d bytes", got)
	}
}
