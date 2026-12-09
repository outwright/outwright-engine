// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

package transport

import "errors"

// lockHome has no implementation here yet: the daemon on Windows comes with its own design.
func lockHome(string) (func(), error) {
	return nil, errors.New("transport: the daemon does not run on this system yet")
}
