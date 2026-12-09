// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package accounts_test

import (
	"testing"
)

// Whatever a secret store holds under the key, reading it never fails the process.
func FuzzReadSecret(f *testing.F) {
	readSecretSeeds(f, func(held string) { f.Add(held) })
	f.Fuzz(checkReadSecret)
}
