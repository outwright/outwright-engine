// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !darwin

package main

import (
	"fmt"
	"os"
)

// The daemon needs a system's own keychain, alerts and login item, which only the Mac has so far:
// elsewhere it says so and does not start.
func main() {
	fmt.Fprintln(os.Stderr, "outwrightd: not yet supported on this system; Outwright's daemon runs on macOS for now")
	os.Exit(1)
}
