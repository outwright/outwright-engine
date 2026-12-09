// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// Report is what the owner tells the server of a message moved into or out of Junk, so its
// filter learns: the IMAP keywords `$Junk`, `$NotJunk` and `$Phishing` (IANA's IMAP and JMAP
// Keywords registry), Graph's reportMessage.
type Report string

// The reports.
const (
	ReportJunk     Report = "junk"
	ReportPhishing Report = "phishing"
	ReportNotJunk  Report = "notJunk"
)

// Valid is whether r is one of the reports.
func (r Report) Valid() bool {
	return r == ReportJunk || r == ReportPhishing || r == ReportNotJunk
}
