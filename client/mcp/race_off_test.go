// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !race

package mcp

// raceDetector is whether the tests run under -race, which makes the largest syncs too slow.
const raceDetector = false
