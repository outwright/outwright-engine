// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package relay speaks to Outwright's push relay over HTTPS (its devices and subscriptions, and a
// push method's own routes as the device), and opens the Web Push bodies a mail server encrypts to
// the phone (RFC 8291, RFC 8188). What a relay or a body says is hostile: answers are capped and
// every reader is fuzzed.
package relay
