// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package imap is the engine's IMAP client (RFC 3501, with IMAP4rev1's extensions the app uses:
// NAMESPACE, special-use, MOVE, UIDPLUS, CONDSTORE, QRESYNC, IDLE, XOAUTH2). It is
// the port of Sources/OutwrightIMAP. Every server answer is hostile: every size is bounded.
package imap
