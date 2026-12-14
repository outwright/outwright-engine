// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
)

// A folder change Graph keeps putting off (a throttle, maintenance, a timeout) is never given up:
// it waits and goes once Graph takes it (#274).
func TestAGraphFolderChangeGraphKeepsPuttingOffIsNeverGivenUp(t *testing.T) {
	t.Parallel()
	for _, status := range []int{503, 429, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			g := newGraphMail(t)
			now := fixedNow
			s := g.clocked(&now)
			made := g.makeFolder("Receipts", nil)
			for run := range 4 * maxAttempts {
				for range lasting(status) {
					g.graph.FailNextWith(graphserver.Failure{Status: status})
				}
				_ = s.RunActions(ctx())
				if len(g.pending()) != 1 {
					t.Fatalf("run %d, %v on: given up", run, now.Sub(fixedNow))
				}
				now = now.Add(2 * time.Minute)
			}
			if _, err := g.store.Folder(ctx(), made.ID); err != nil {
				t.Fatalf("the folder went: %v", err)
			}
			must(t, s.RunActions(ctx()))
			if got := g.graphFolderNames(); !slices.Contains(got, "Receipts") {
				t.Fatalf("Graph has %q", got)
			}
			g.noneQueued()
		})
	}
}

// A folder change Graph keeps failing (another 5xx, which may be lasting) counts once an hour and
// is given up after maxAttempts such counts.
func TestAGraphFolderChangeGraphKeepsFailingIsGivenUpAfterHourlyTries(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.makeFolder("Receipts", nil)
	for run := range 6 * (maxAttempts - 1) {
		g.graph.FailNextWith(graphserver.Failure{Status: 500})
		_ = s.RunActions(ctx())
		if len(g.pending()) != 1 {
			t.Fatalf("run %d, %v on: given up early", run, now.Sub(fixedNow))
		}
		now = now.Add(10 * time.Minute)
	}
	g.graph.FailNextWith(graphserver.Failure{Status: 500})
	if err := s.RunActions(ctx()); !errors.Is(err, &SyncError{Kind: KindFolderChangeRefused}) {
		t.Fatalf("never given up: %v", err)
	}
	g.noneQueued()
}

// A folder change Graph keeps refusing otherwise (403: maybe the sign-in's, not for good) is still
// given up after its tries, a minute apart.
func TestAGraphFolderChangeGraphKeepsRefusingIsGivenUpAfterItsTries(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	now := fixedNow
	s := g.clocked(&now)
	g.makeFolder("Receipts", nil)
	for try := 1; try < maxAttempts; try++ {
		g.graph.FailNextWith(graphserver.Failure{Status: 403})
		_ = s.RunActions(ctx())
		if len(g.pending()) != 1 {
			t.Fatalf("try %d: given up early", try)
		}
		now = now.Add(2 * time.Minute)
	}
	g.graph.FailNextWith(graphserver.Failure{Status: 403})
	if err := s.RunActions(ctx()); !errors.Is(err, &SyncError{Kind: KindFolderChangeRefused}) {
		t.Fatalf("the last try: %v", err)
	}
	g.noneQueued()
}
