// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"strings"
	"testing"
)

// The upkeep names a held body's files kept without a name by what the body gives, by section:
// an RFC 2231 name too; a part its sender did not name gives none.
func TestNamesFromBodyGivesTheSendersNamesBySection(t *testing.T) {
	raw := strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Programme", "MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "See the file.",
		"--b1", "Content-Type: application/pdf", "Content-Disposition: attachment; filename*=utf-8''%C3%85rsprogram.pdf", "",
		"%PDF-1.4",
		"--b1", "Content-Type: application/octet-stream", "", "bytes",
		"--b1--", "",
	}, "\r\n")
	got := namesFromBody([]byte(raw))
	if len(got) != 1 || got["2"] != "Årsprogram.pdf" {
		t.Errorf("names %v", got)
	}
	if got := namesFromBody([]byte{0xff}); len(got) != 0 {
		t.Errorf("names of no message %v", got)
	}
}
