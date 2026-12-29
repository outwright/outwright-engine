// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"errors"
	"strings"
)

// Limits bound every message read, because every message is hostile.
type Limits struct {
	MessageBytes int
	HeaderBytes  int
	Depth        int
	Parts        int
	// TextBytes is the most bytes of plain text read, after its transfer encoding is undone;
	// zero reads it all.
	TextBytes int
	// CalendarPartBytes is the largest text/calendar part read as the message's calendar; a
	// larger one is only an attachment.
	CalendarPartBytes int
	// DashLines is the most lines starting with "--" indexed for a message's boundary candidates,
	// and Candidates the most boundary candidates all its multiparts look at; a message past
	// either has too many parts. Zero is the defaults.
	DashLines  int
	Candidates int
}

// DefaultLimits are the limits a message is read with unless a caller says otherwise.
func DefaultLimits() Limits {
	return Limits{MessageBytes: 64 << 20, HeaderBytes: 1 << 20, Depth: 32, Parts: 1000, CalendarPartBytes: 512 << 10}
}

// Why a message could not be read or written. No error carries message text.
var (
	ErrTooLarge     = errors.New("mime: the message is too large")
	ErrTooDeep      = errors.New("mime: the message is nested too deep")
	ErrTooManyParts = errors.New("mime: the message has too many parts")
	ErrNotAMessage  = errors.New("mime: not a message")
)

// countWork is a cost test's count of the steps reading takes, by loop; nil, and so nothing,
// outside one.
var countWork func(loop string, n int)

func counted(loop string, n int) {
	if countWork != nil {
		countWork(loop, n)
	}
}

// appendCounted is append(dst, src...), its bytes copied counted toward loop.
func appendCounted(loop string, dst, src []byte) []byte {
	counted(loop, len(src))
	return append(dst, src...)
}

// writeCounted writes r to b, the scalar written counted toward loop.
func writeCounted(loop string, b *strings.Builder, r rune) {
	counted(loop, 1)
	b.WriteRune(r)
}
