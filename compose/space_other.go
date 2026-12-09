// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix && !windows

package compose

import "errors"

// freeSpace is not known on this system: the upkeep never waits for room.
func freeSpace(string) (int64, error) {
	return 0, errors.New("compose: free space not known here")
}
