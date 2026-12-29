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

// FuzzAuthReply reads an AUTH's reply from arbitrary bytes.
func FuzzAuthReply(f *testing.F) {
	for _, s := range trickyAuthReplies {
		f.Add([]byte(s))
	}
	f.Fuzz(checkAuthReply)
}

// FuzzRecipientReply reads an RCPT's reply from arbitrary bytes.
func FuzzRecipientReply(f *testing.F) {
	for _, s := range trickyRecipientReplies {
		f.Add([]byte(s))
	}
	f.Fuzz(checkRecipientReply)
}
