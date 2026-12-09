// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package graph

import (
	"testing"
)

// FuzzSubscriptionAnswer reads Graph's subscription answers and listing pages from arbitrary bytes:
// any failure is malformed.
func FuzzSubscriptionAnswer(f *testing.F) {
	subscriptionAnswerSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkSubscriptionAnswer)
}
