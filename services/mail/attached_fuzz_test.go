// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"
)

// Any bytes, under any name and type, read as an attached message or refused; never a panic.
func FuzzAttachedMessage(f *testing.F) {
	attachedMessageSeeds(f, func(name string, kind string, data []byte) { f.Add(name, kind, data) })
	f.Fuzz(checkAttachedMessage)
}
