// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package calendar

import (
	"testing"
)

// An edit time read from any text never panics, and one read is written back as it was read.
func FuzzEditTime(f *testing.F) {
	check := editTimeRig(f, func(text string, end bool) { f.Add(text, end) })
	f.Fuzz(check)
}

// A rule read from any text never panics.
func FuzzRuleText(f *testing.F) {
	ruleTextSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkRuleText)
}

// A rule read from any rule_parts never panics, and one read writes an RRULE that reads back.
func FuzzRuleParts(f *testing.F) {
	rulePartsSeeds(f, func(parts string) { f.Add(parts) })
	f.Fuzz(checkRuleParts)
}

// A colour read from any text never panics, and one read is a colour.
func FuzzColor(f *testing.F) {
	colorSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkColor)
}
