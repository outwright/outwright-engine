// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package writing writes the owner's mail: new messages, replies, reply all, forwards and drafts
// written again, with the quoted original, the subject prefix, the recipients, the account's
// signature, attachments within the limit and a Message-ID of the sending account's domain. Every
// client and every agent writes the same message through it. It is the port of what decides the
// message written in Sources/OutwrightUI/Compose (ComposeModel and its extensions,
// QuotedOriginal, QuoteCleaner, QuoteAttributes, RecipientParser and RichText), not of the views.
//
// The original is data from anyone: its HTML is cleaned before it is quoted, and everything read
// of it is bounded.
package writing
