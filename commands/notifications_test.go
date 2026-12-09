// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/commands"
)

// The app asks whether the daemon's notices are allowed, as the system says now; an agent is
// never offered the question.
func TestNotificationsStatusSaysWhatTheSystemSays(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		spec := commands.NotificationsStatus(func() bool { return allowed })
		if !spec.NotForAgents {
			t.Fatal("offered to agents")
		}
		got, err := spec.Run(context.Background(), commands.Request{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if p, ok := got.Payload.(commands.NotificationsPayload); !ok || p.Allowed != allowed {
			t.Fatalf("allowed %v answered %+v", allowed, got.Payload)
		}
	}
	got, err := commands.NotificationsStatus(nil).Run(context.Background(), commands.Request{}, nil)
	if p, ok := got.Payload.(commands.NotificationsPayload); err != nil || !ok || p.Allowed {
		t.Fatalf("a daemon that shows none answered %+v, %v", got.Payload, err)
	}
}
