// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package jmap

import (
	"testing"
)

func FuzzIdentities(f *testing.F) {
	identitiesSeeds(f, func(body string) { f.Add(body) })
	f.Fuzz(checkIdentities)
}
