// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package oauth

import (
	"testing"
)

// FuzzTokenAnswer: any answer from a token endpoint, any status, is tokens or a typed error.
func FuzzTokenAnswer(f *testing.F) {
	check := tokenAnswerRig(f, func(body []byte, status int) { f.Add(body, status) })
	f.Fuzz(check)
}
