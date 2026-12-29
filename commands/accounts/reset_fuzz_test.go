// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package accounts_test

import "testing"

func FuzzResetAccountID(f *testing.F) {
	fx := newChangeFixture(f)
	a := fx.added()
	resetIDSeeds(func(id string) { f.Add(id) })
	f.Add(a.ID)
	f.Fuzz(func(t *testing.T, id string) { checkResetID(t, fx, a.ID, id) })
}
