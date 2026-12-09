// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"testing"
)

func FuzzMarkdown(f *testing.F) {
	for _, s := range trickyMarkdownHTML() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { Markdown(s); MarkdownText(s) })
}
