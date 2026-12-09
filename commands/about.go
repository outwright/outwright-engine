// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"context"

	"github.com/outwright/outwright-engine/protocol"
)

// AboutPayload is what the about command answers.
type AboutPayload struct {
	Version string `json:"version"`
	Plan    string `json:"plan"`
	Home    string `json:"home"`
}

// About is the about command: which daemon this is, its plan and where it keeps its data.
func About(version, plan, home string) Spec {
	return Spec{
		Command: protocol.Command{
			Name: "about", Title: "About", Group: "Daemon",
			Summary: "Which Outwright this is: its version, its plan and where it keeps its data.",
			Class:   protocol.ClassRead, Read: true,
			Trusted: []string{"version", "plan", "home"},
		},
		Run: func(context.Context, Request, Sink) (Result, error) {
			return Result{
				Payload: AboutPayload{Version: version, Plan: plan, Home: home},
				Answer:  "Outwright " + version + ", the " + plan + " plan.",
			}, nil
		},
	}
}
