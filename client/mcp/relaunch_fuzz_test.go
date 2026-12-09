// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mcp

import (
	"testing"
)

func FuzzDecodeResume(f *testing.F) {
	decodeResumeSeeds(f, func(v []byte) { f.Add(v) })
	f.Fuzz(checkDecodeResume)
}

func FuzzClassify(f *testing.F) {
	classifySeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkClassify)
}
