// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package smtp

import (
	"testing"
)

func FuzzReadReply(f *testing.F) {
	for _, s := range trickyReplies {
		f.Add([]byte(s))
	}
	f.Fuzz(checkReplies)
}

func FuzzPathAddress(f *testing.F) {
	for _, s := range trickyPathAddresses {
		f.Add(s)
	}
	f.Fuzz(checkPathAddress)
}
