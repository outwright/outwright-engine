// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

package mcp

// handClock leaves the switcher as it is: the stand-in runs only where a real exec is tested.
func handClock(*switcher) {}
