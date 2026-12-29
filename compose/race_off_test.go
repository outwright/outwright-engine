// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !race

package compose

// raceDetector is whether the tests run under -race, which makes the check of every read's plan
// take a quarter of an hour.
const raceDetector = false
