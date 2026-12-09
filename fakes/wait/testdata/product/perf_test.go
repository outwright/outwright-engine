// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package product

import "time"

func pause() { time.Sleep(time.Millisecond) }
