// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sieve

import (
	"strings"
	"testing"
)

const (
	testBegin  = "# Outwright blocked senders: begin (managed by Outwright, do not edit)"
	testEnd    = "# Outwright blocked senders: end"
	replyBegin = "# Outwright automatic replies: begin (managed by Outwright, do not edit)"
	replyEnd   = "# Outwright automatic replies: end"
)

// ownerScript is a script of the owner's own, with a vacation reply of theirs.
const ownerScript = "# The owner's own rules\r\n" +
	"require [\"fileinto\",\"vacation\"];\r\n" +
	"\r\n" +
	"if header :contains \"subject\" \"report\" { fileinto \"Reports\"; }\r\n" +
	"vacation :days 7 text:\r\nI am away.\r\n.\r\n;\r\n"

// ownerVacationRule is the owner's own reply in ownerScript.
const ownerVacationRule = "vacation :days 7 text:"

// outside is script with every Outwright block region taken out, as the test reads them: from a
// begin marker to the end of the end marker's line.
func outside(t *testing.T, script string) string {
	t.Helper()
	var b strings.Builder
	for {
		i := strings.Index(script, testBegin)
		if i < 0 {
			b.WriteString(script)
			return b.String()
		}
		j := strings.Index(script[i:], testEnd)
		if j < 0 {
			t.Fatalf("a begin marker with no end in %q", script)
		}
		b.WriteString(script[:i])
		script = strings.TrimPrefix(script[i+j+len(testEnd):], "\n")
	}
}
