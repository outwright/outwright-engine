// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf && unix

package compose_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// mostAnswer is how long the engine may take to answer an action of the user's: 25 ms, on any mailbox,
// while the servers, the relay and the engine's own work are held. It is a small part of the 200 ms the
// owner may wait for a result on screen, so that the screens keep the rest.
const mostAnswer = 25 * time.Millisecond

// TestTheUsersActionsAnswerWithin25ms times each action the screens send, on the small generated
// mailbox, against the same held world as TestTheUsersActionsAnswerWhileTheWorldIsHeld, cold (the
// first call on this engine) and warm (the next), and fails one over 25 ms. make test-snappy runs
// it; it is not in make test.
func TestTheUsersActionsAnswerWithin25ms(t *testing.T) {
	w := heldWorldOn(t, compose.SmallPerfStore(t))
	var report strings.Builder
	fmt.Fprintf(&report, "\n%-30s %10s %10s", "action", "cold", "warm")
	var slow []string
	for _, a := range ownersActions() {
		var took [2]time.Duration
		for i := range took {
			start := time.Now()
			if err := a.do(wait.Context(t), w); err != nil {
				t.Errorf("%s: %v", a.name, err)
			}
			took[i] = time.Since(start)
		}
		fmt.Fprintf(&report, "\n%-30s %10s %10s", a.name, ms(took[0]), ms(took[1]))
		if took[0] > mostAnswer || took[1] > mostAnswer {
			slow = append(slow, a.name)
		}
	}
	t.Log(report.String())
	for _, name := range slow {
		t.Errorf("%s took over %s to answer with the world held", name, mostAnswer)
	}
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }
