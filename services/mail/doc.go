// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package mail keeps an account's mail in the store in step with its IMAP server, and replays
// the owner's queued changes (the outbox among them) to its servers. It is the port of the mail
// parts of Sources/OutwrightSync: AccountSyncer and its extensions, RowBuilder, SyncError,
// ErrorCode and ActionRunner.
package mail
