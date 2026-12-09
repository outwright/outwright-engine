// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package vcard reads and writes vCard 3.0 and 4.0 (RFC 2426, RFC 6350), each card in its own
// version, reads and edits the fields the app shows while every other property stays as read,
// and checks a contact's photo before anything decodes it. Every input is hostile: sizes are
// capped, nothing is indexed unchecked, and nothing in a card is ever fetched. It shares the
// content-line syntax of package ical and knows nothing of the model. It is the port of the
// vCard parts of Sources/OutwrightDAV.
package vcard
