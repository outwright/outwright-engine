// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sample

import "time"

func since(start time.Time) bool {
	elapsed := time.Since(start)
	_ = elapsed
	return time.Since(start) > time.Second
}
