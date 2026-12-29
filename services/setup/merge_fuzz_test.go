// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package setup

import (
	"testing"
)

func FuzzMergeAccounts(f *testing.F) {
	mergeSeeds(f, func(local, remote []byte) { f.Add(local, remote) })
	part := newDevice(f).accountsPart()
	f.Fuzz(func(t *testing.T, local, remote []byte) { checkMerge(t, part, "accounts", local, remote) })
}

func FuzzMergeSubscriptions(f *testing.F) {
	mergeSeeds(f, func(local, remote []byte) { f.Add(local, remote) })
	part := subscriptionsPart(newDevice(f))
	f.Fuzz(func(t *testing.T, local, remote []byte) { checkMerge(t, part, "calendars", local, remote) })
}
