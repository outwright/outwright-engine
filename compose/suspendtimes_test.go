// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"testing"
	"time"
)

// A suspension's time is split from its deadline: the work gets until a reserve before it
// (cancelGrace, at most half the time), never more than backgroundWork, so the files go within
// seconds whatever iOS gives, and what was cancelled until the deadline itself; a deadline already
// reached still keeps closeFloor, and none is suspendTime.
func TestSuspendTimesSplitTheDeadline(t *testing.T) {
	begun := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name        string
		deadline    time.Time
		work, final time.Time
	}{
		{"ample", begun.Add(25 * time.Second), begun.Add(backgroundWork), begun.Add(25 * time.Second)},
		{"little", begun.Add(4 * time.Second), begun.Add(4*time.Second - cancelGrace), begun.Add(4 * time.Second)},
		{"short", begun.Add(time.Second), begun.Add(time.Second / 2), begun.Add(time.Second)},
		{"reached", begun.Add(-time.Second), begun.Add(-time.Second), begun.Add(closeFloor)},
		{"none", time.Time{}, begun.Add(backgroundWork), begun.Add(suspendTime)},
	} {
		ctx := context.Background()
		if !c.deadline.IsZero() {
			var cancel func()
			ctx, cancel = context.WithDeadline(ctx, c.deadline)
			defer cancel()
		}
		work, final, done := suspendTimes(ctx, begun)
		w, _ := work.Deadline()
		f, _ := final.Deadline()
		done()
		if !w.Equal(c.work) || !f.Equal(c.final) {
			t.Errorf("%s: work until %v, final until %v; want %v, %v", c.name, w, f, c.work, c.final)
		}
	}
}
