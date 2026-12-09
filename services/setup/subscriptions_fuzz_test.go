// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package setup

import (
	"testing"
)

func FuzzSubscriptionsPart(f *testing.F) {
	subscriptionsPartSeeds(f, func(content []byte) { f.Add(content) })
	f.Fuzz(checkSubscriptionsPart)
}
