// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package setup

import (
	"encoding/hex"
	"testing"
)

// The reference implementation's Argon2id vector (phc-winner-argon2, test.c): t=2, 64 MiB, p=1. It
// derives with real memory, so it runs with the perf tag and not in the unit run.
func TestArgon2idMatchesTheReference(t *testing.T) {
	got, err := Argon2id([]byte("password"), []byte("somesalt"), Argon2Parameters{2, 1, 16}, 32)
	if err != nil {
		t.Fatal(err)
	}
	if want := "09316115d5cf24ed5a15a31a3ba326e5cf32edc24702987c02b6566f61913cf7"; hex.EncodeToString(got) != want {
		t.Errorf("got %x, want %s", got, want)
	}
}
