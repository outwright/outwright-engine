// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package mail is the mail commands: searching and reading mail (read), marking, moving and
// archiving it (change), and deleting it (delete). Ids on the wire are opaque text (model's
// Wire), a thread's the letter t and its first message's number. Only the fields that are ours
// (ids, dates, codes, outcomes, kinds) are listed in a command's Trusted; a client that hands an
// answer to a model frames every other string as data.
package mail
