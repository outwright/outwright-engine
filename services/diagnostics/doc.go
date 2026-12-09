// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package diagnostics is the daemon's diagnostics journal and its export, ports of the app's
// DiagnosticsJournal and the export side of its diagnostics report. The journal keeps each sync
// and send of an account by its code, in the store, the last week and never more than a cap; the
// export is a report of codes, counts and times, which names an account only by its number, its
// fingerprint and its provider. Neither ever holds text from a server or a message: no address,
// subject, body or host.
package diagnostics
