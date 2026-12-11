// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package diagnostics

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Whatever the running work holds, its lines never fail the process and stay one per piece.
func FuzzRunningLines(f *testing.F) {
	f.Add("a1", "fetch_ahead", "", "connection", int64(7), 0, 100, 0, int64(1200))
	f.Add("", "", "folders", "", int64(-1), -5, -1, 1<<30, int64(-1))
	f.Fuzz(func(t *testing.T, account, kind, area, waiting string, folder int64, done, total, rate int, seconds int64) {
		work := []RunningWork{{Account: model.AccountID(account), Kind: kind, Area: area, Waiting: waiting, Folder: folder,
			Done: done, Total: total, PerMinute: rate, For: time.Duration(seconds) * time.Second}}
		if lines := runningLines(work, map[model.AccountID]int{"a1": 1}); len(lines) != 1 {
			t.Fatalf("%d lines for one piece", len(lines))
		}
	})
}
