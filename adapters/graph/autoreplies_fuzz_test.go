// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package graph

import "testing"

func FuzzReadAutomaticReplies(f *testing.F) {
	f.Add([]byte(`{"status":"scheduled","externalAudience":"all","internalReplyMessage":"<p>x</p>",` +
		`"scheduledStartDateTime":{"dateTime":"2026-12-20T08:00:00.0000000","timeZone":"UTC"}}`))
	f.Add([]byte(`{"scheduledEndDateTime":{"dateTime":"nonsense","timeZone":"../../etc"}}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = parseAutomaticReplies(raw)
	})
}
