// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"context"

	"github.com/outwright/outwright-engine/protocol"
)

// NotificationsPayload is notifications.status's payload.
type NotificationsPayload struct {
	Allowed bool `json:"allowed"`
}

// NotificationsStatus is whether the owner allows the daemon's own notices (new mail and
// reminders, where the daemon shows them), as allowed asks the system each time: the app reads it
// after it had the daemon's bundle ask. With allowed nil the daemon shows none: not allowed.
func NotificationsStatus(allowed func() bool) Spec {
	return Spec{
		Command: protocol.Command{
			Name: "notifications.status", Title: "Notifications allowed", Group: "Daemon",
			Summary: "Whether you allow Outwright's notifications on this computer.",
			Class:   protocol.ClassRead, Read: true, NotForAgents: true,
		},
		Run: func(context.Context, Request, Sink) (Result, error) {
			on := allowed != nil && allowed()
			answer := "Notifications are not allowed."
			if on {
				answer = "Notifications are allowed."
			}
			return Result{Payload: NotificationsPayload{Allowed: on}, Answer: answer}, nil
		},
	}
}
