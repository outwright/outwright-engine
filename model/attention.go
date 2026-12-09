// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "time"

// AttentionItem is something about an account its owner should see wherever they are (a send
// refused, mail that cannot be fetched): what it is, by an id stable per source and kind
// ("send.failed", "mail.failed"; each source names its own), and the codes and facts a client words
// it from. It carries no text of anyone's: a client says it in the owner's language.
type AttentionItem struct {
	ID string
	// Code is the failure's code, where the item is one ("smtp.rejected.550").
	Code string
	// Retryable is a failure worth another try without the owner doing anything.
	Retryable bool
	// At is when the item's moment is, where it has one (a certificate's expiry).
	At time.Time
	// Address is the account's sender address the item is about, as the account names it; empty:
	// the account's own address, or the account as a whole.
	Address string
}
