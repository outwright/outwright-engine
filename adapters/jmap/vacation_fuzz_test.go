// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package jmap

import "testing"

func FuzzReadVacation(f *testing.F) {
	f.Add([]byte(`{"list":[{"id":"singleton","isEnabled":true,"fromDate":"2026-12-20T08:00:00Z","toDate":null,"textBody":"x","htmlBody":null}]}`))
	f.Add([]byte(`{"list":[{"id":"singleton","fromDate":"not a date","textBody":7}]}`))
	f.Add([]byte(`{"list":[]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = readVacation(raw)
	})
}
